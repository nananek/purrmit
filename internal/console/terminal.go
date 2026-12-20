package console

import (
	"context"
	"errors"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"golang.org/x/term"
)

type KeyParser struct {
	buf []byte
}

func (p *KeyParser) Feed(chunk []byte) []Key {
	p.buf = append(p.buf, chunk...)
	return p.parse(false)
}

func (p *KeyParser) FlushEsc() []Key {
	return p.parse(true)
}

func (p *KeyParser) PendingEsc() bool {
	return len(p.buf) > 0 && p.buf[0] == 0x1b
}

func (p *KeyParser) parse(flush bool) []Key {
	var keys []Key
parseLoop:
	for len(p.buf) > 0 {
		b := p.buf[0]
		if b == 0x1b {
			if len(p.buf) == 1 {
				if !flush {
					break parseLoop
				}
				keys = append(keys, Key{Kind: KeyEsc})
				p.buf = p.buf[1:]
				continue
			}
			if p.buf[1] == '[' {
				// Legacy X10 mouse reporting: ESC [ M Cb Cx Cy, where each
				// following byte is the value plus 32. The coordinate bytes
				// can look like ordinary keys (for example 'y'), so this
				// must be consumed as one mouse event and never fall
				// through to rune handling.
				if len(p.buf) >= 3 && p.buf[2] == 'M' {
					if len(p.buf) < 6 {
						if !flush {
							break parseLoop
						}
						keys = append(keys, Key{Kind: KeyOther})
						p.buf = nil
						continue
					}
					cb, cx, cy := p.buf[3], p.buf[4], p.buf[5]
					p.buf = p.buf[6:]
					if cb < 32 || cx < 32 || cy < 32 {
						keys = append(keys, Key{Kind: KeyOther})
						continue
					}
					keys = append(keys, mouseKey(int(cb)-32, int(cx)-32, int(cy)-32, false))
					continue
				}
				final := -1
				for i := 2; i < len(p.buf); i++ {
					if p.buf[i] >= 0x40 && p.buf[i] <= 0x7e {
						final = i
						break
					}
				}
				if final < 0 {
					if flush || len(p.buf) > 32 {
						// Swallow the whole incomplete sequence. Dropping
						// only the ESC would let the remaining bytes be
						// read as ordinary keys.
						keys = append(keys, Key{Kind: KeyOther})
						p.buf = nil
						continue
					}
					break parseLoop
				}
				seq := string(p.buf[2 : final+1])
				p.buf = p.buf[final+1:]
				keys = append(keys, mapCSI(seq))
				continue
			}
			if p.buf[1] == 'O' {
				if len(p.buf) < 3 {
					if !flush {
						break parseLoop
					}
					keys = append(keys, Key{Kind: KeyEsc})
					p.buf = p.buf[1:]
					continue
				}
				final := p.buf[2]
				p.buf = p.buf[3:]
				keys = append(keys, mapCSI(string(final)))
				continue
			}
			keys = append(keys, Key{Kind: KeyEsc})
			p.buf = p.buf[1:]
			continue
		}
		switch b {
		case '\t':
			keys = append(keys, Key{Kind: KeyTab})
			p.buf = p.buf[1:]
		case '\r', '\n':
			keys = append(keys, Key{Kind: KeyEnter})
			p.buf = p.buf[1:]
		case 0x7f, 0x08:
			keys = append(keys, Key{Kind: KeyBackspace})
			p.buf = p.buf[1:]
		case 0x03:
			keys = append(keys, Key{Kind: KeyCtrlC})
			p.buf = p.buf[1:]
		default:
			if b < 0x20 {
				keys = append(keys, Key{Kind: KeyOther})
				p.buf = p.buf[1:]
				continue
			}
			if b < 0x80 {
				keys = append(keys, Key{Kind: KeyRune, Rune: rune(b)})
				p.buf = p.buf[1:]
				continue
			}
			if !utf8.FullRune(p.buf) {
				if !flush {
					break parseLoop
				}
				keys = append(keys, Key{Kind: KeyOther})
				p.buf = p.buf[1:]
				continue
			}
			r, size := utf8.DecodeRune(p.buf)
			if r == utf8.RuneError && size == 1 {
				keys = append(keys, Key{Kind: KeyOther})
				p.buf = p.buf[1:]
				continue
			}
			keys = append(keys, Key{Kind: KeyRune, Rune: r})
			p.buf = p.buf[size:]
		}
		continue
	}
	if len(p.buf) == 0 {
		p.buf = nil
	}
	return keys
}

// mouseKey decodes an xterm mouse button code. Coordinates are 1-based as
// reported by the terminal; the returned event uses 0-based cell positions.
// release is the SGR final 'm'; the legacy form has no final and reports
// release as button 3.
func mouseKey(code, x, y int, release bool) Key {
	if x < 1 || y < 1 {
		return Key{Kind: KeyOther}
	}
	// Only the button, modifier, drag and wheel bits are understood.
	// Extended buttons (128 and up, such as back/forward side buttons)
	// must not be mistaken for a left click by masking them away.
	if code&^(3|4|8|16|32|64) != 0 {
		return Key{Kind: KeyOther}
	}
	ev := MouseEvent{
		X:         x - 1,
		Y:         y - 1,
		Modifiers: code & (4 | 8 | 16),
	}
	button := func() MouseButton {
		switch code & 3 {
		case 0:
			return MouseLeft
		case 1:
			return MouseMiddle
		case 2:
			return MouseRight
		}
		return MouseNone
	}
	switch {
	case code&64 != 0:
		switch code & 3 {
		case 0:
			ev.Button = MouseWheelUp
		case 1:
			ev.Button = MouseWheelDown
		case 2:
			ev.Button = MouseWheelLeft
		case 3:
			ev.Button = MouseWheelRight
		}
	case release:
		// SGR reports a release with the final 'm' and the button that
		// was released. Button 3 does not name one.
		ev.Button = button()
		ev.Release = true
	case code&3 == 3 && code&32 != 0:
		// Any-event tracking reports motion without a held button as
		// button 3 plus the drag bit (32). It is a move, not the legacy
		// release, which has no drag bit.
		ev.Button = MouseNone
		ev.Motion = true
	case code&3 == 3:
		// Legacy reporting uses button 3 for release and does not say
		// which button was released.
		ev.Button = MouseNone
		ev.Release = true
	case code&32 != 0:
		ev.Button = button()
		ev.Drag = true
	default:
		ev.Button = button()
	}
	return Key{Kind: KeyMouse, Mouse: ev}
}

// parseSGRMouse parses the SGR (1006) mouse form: ESC [ < Cb ; Cx ; Cy M/m.
// The final 'M' is a press, motion or wheel and 'm' is a release.
func parseSGRMouse(seq string) (Key, bool) {
	if len(seq) < 2 || seq[0] != '<' {
		return Key{}, false
	}
	final := seq[len(seq)-1]
	if final != 'M' && final != 'm' {
		return Key{}, false
	}
	parts := strings.Split(seq[1:len(seq)-1], ";")
	if len(parts) != 3 {
		return Key{Kind: KeyOther}, true
	}
	nums := make([]int, 3)
	for i, part := range parts {
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 || n > 100000 {
			return Key{Kind: KeyOther}, true
		}
		nums[i] = n
	}
	return mouseKey(nums[0], nums[1], nums[2], final == 'm'), true
}

func mapCSI(seq string) Key {
	if seq == "" {
		return Key{Kind: KeyOther}
	}
	if key, ok := parseSGRMouse(seq); ok {
		return key
	}
	switch seq[len(seq)-1] {
	case 'A':
		return Key{Kind: KeyUp}
	case 'B':
		return Key{Kind: KeyDown}
	case '5':
		return Key{Kind: KeyPgUp}
	case '6':
		return Key{Kind: KeyPgDn}
	case '~':
		body := seq[:len(seq)-1]
		switch body {
		case "5", "05":
			return Key{Kind: KeyPgUp}
		case "6", "06":
			return Key{Kind: KeyPgDn}
		}
		return Key{Kind: KeyOther}
	}
	return Key{Kind: KeyOther}
}

const (
	// Alternate screen, normal mouse tracking (1000) plus any-event
	// tracking (1003) for hover, with SGR coordinates (1006), hidden
	// cursor. Mouse tracking is turned off again before leaving the
	// alternate screen so the shell never receives mouse reports as
	// input.
	enterScreenSeq = "\x1b[?1049h\x1b[?1000h\x1b[?1003h\x1b[?1006h\x1b[?25l\x1b[2J"
	leaveScreenSeq = "\x1b[0m\x1b[?1006l\x1b[?1003l\x1b[?1000l\x1b[?25h\x1b[?1049l\x1b[2J\x1b[H"
)

// leaveTerminal restores the screen and terminal mode unconditionally.
func leaveTerminal(out io.Writer, restore func()) {
	_, _ = io.WriteString(out, leaveScreenSeq)
	restore()
}

// reducedMotionRequested reports whether the console should avoid blinking.
// A terminal has no prefers-reduced-motion media query, so the user opts in
// with PURRMIT_REDUCED_MOTION=1; the pending tab then keeps its attention
// color instead of blinking.
func reducedMotionRequested() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("PURRMIT_REDUCED_MOTION"))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// Run runs the full-screen approval console until quit or ctx cancellation.
func Run(ctx context.Context, ctrl Controller) error {
	return RunWithConnection(ctx, ctrl, ConnectionInfo{})
}

// RunWithConnection runs the approval console and shows the SSH connection
// information at the top of the screen.
func RunWithConnection(ctx context.Context, ctrl Controller, info ConnectionInfo) error {
	inFd := int(os.Stdin.Fd())
	outFd := int(os.Stdout.Fd())
	if !term.IsTerminal(inFd) || !term.IsTerminal(outFd) {
		return errors.New("purrmit は端末で実行してください")
	}
	oldState, err := term.MakeRaw(inFd)
	if err != nil {
		return err
	}
	out := os.Stdout
	_, _ = out.WriteString(enterScreenSeq)

	restored := false
	restore := func() {
		if restored {
			return
		}
		restored = true
		leaveTerminal(out, func() {
			_ = term.Restore(inFd, oldState)
		})
	}
	defer restore()

	winCh := make(chan os.Signal, 1)
	signal.Notify(winCh, syscall.SIGWINCH)
	defer signal.Stop(winCh)

	size := func() (int, int) {
		w, h, err := term.GetSize(outFd)
		if err != nil || w <= 0 || h <= 0 {
			return 80, 24
		}
		return w, h
	}
	w, h := size()
	model := NewModel(ctrl, time.Now)
	model.SetReducedMotion(reducedMotionRequested())
	model.SetConnection(info)
	parser := &KeyParser{}
	bytesCh := make(chan []byte, 8)
	go func() {
		buf := make([]byte, 256)
		for {
			n, err := os.Stdin.Read(buf)
			if n > 0 {
				chunk := make([]byte, n)
				copy(chunk, buf[:n])
				select {
				case bytesCh <- chunk:
				case <-ctx.Done():
					return
				}
			}
			if err != nil {
				close(bytesCh)
				return
			}
		}
	}()

	escCh := make(chan struct{}, 1)
	var escTimer *time.Timer
	scheduleEsc := func() {
		if escTimer == nil {
			escTimer = time.AfterFunc(30*time.Millisecond, func() {
				select {
				case escCh <- struct{}{}:
				default:
				}
			})
		} else {
			escTimer.Reset(30 * time.Millisecond)
		}
	}
	stopEsc := func() {
		if escTimer != nil {
			escTimer.Stop()
		}
	}
	defer stopEsc()

	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	lastFrame := ""
	draw := func() error {
		model.Refresh()
		screen := model.Render(w, h)
		frame := screen.ANSI()
		if frame == lastFrame {
			return nil
		}
		lastFrame = frame
		_, err := out.WriteString(frame)
		return err
	}

	if err := draw(); err != nil {
		return err
	}

	handleKeys := func(keys []Key) error {
		for _, k := range keys {
			model.HandleKey(k)
			if model.Quit() {
				return nil
			}
		}
		return nil
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-winCh:
			w, h = size()
			lastFrame = ""
		case chunk, ok := <-bytesCh:
			if !ok {
				return nil
			}
			keys := parser.Feed(chunk)
			if parser.PendingEsc() {
				scheduleEsc()
			} else {
				stopEsc()
			}
			if err := handleKeys(keys); err != nil {
				return err
			}
			if model.Quit() {
				return nil
			}
			if err := draw(); err != nil {
				return err
			}
		case <-escCh:
			stopEsc()
			keys := parser.FlushEsc()
			if err := handleKeys(keys); err != nil {
				return err
			}
			if model.Quit() {
				return nil
			}
			if err := draw(); err != nil {
				return err
			}
		case <-ticker.C:
			if err := draw(); err != nil {
				return err
			}
		}
	}
}
