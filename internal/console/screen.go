package console

import (
	"fmt"
	"strings"
)

type Attr uint8

const (
	AttrNormal Attr = 0
	AttrBold   Attr = 1 << iota
	AttrReverse
	AttrGreen
	AttrRed
	AttrUnderline
	AttrYellow
)

type Cell struct {
	Text string
	Attr Attr
	Cont bool
}

type Screen struct {
	W, H  int
	cells []Cell
}

func NewScreen(w, h int) *Screen {
	if w < 1 {
		w = 1
	}
	if h < 1 {
		h = 1
	}
	return &Screen{W: w, H: h, cells: make([]Cell, w*h)}
}

func (s *Screen) Clear() {
	for i := range s.cells {
		s.cells[i] = Cell{}
	}
}

func (s *Screen) at(x, y int) *Cell {
	if x < 0 || y < 0 || x >= s.W || y >= s.H {
		return nil
	}
	return &s.cells[y*s.W+x]
}

// Put draws a single display line at (x,y) within maxWidth columns.
//
// The text is sanitized here as a last line of defence, even though
// callers sanitize untrusted text before wrapping it: command output and
// explanations are attacker-controlled, and an OSC, CSI, DCS or APC
// sequence in them must never reach the terminal as a control sequence
// (OSC 52 would write the clipboard, OSC 8 would forge a link, and so
// on). Sanitizing already-sanitized text is a no-op, because the visible
// escapes it produces contain no control characters.
func (s *Screen) Put(x, y int, text string, attr Attr, maxWidth int) int {
	if y < 0 || y >= s.H {
		return 0
	}
	text = strings.ReplaceAll(Sanitize(text), "\n", `\n`)
	used := 0
	lastCellX := -1
	for _, r := range text {
		rw := RuneWidth(r)
		if rw == 0 {
			if lastCellX >= 0 {
				if c := s.at(lastCellX, y); c != nil {
					c.Text += string(r)
				}
			}
			continue
		}
		if maxWidth >= 0 && used+rw > maxWidth {
			break
		}
		if x+used < 0 || x+used+rw > s.W {
			break
		}
		c := s.at(x+used, y)
		c.Text = string(r)
		c.Attr = attr
		c.Cont = false
		if rw == 2 {
			c2 := s.at(x+used+1, y)
			c2.Cont = true
			c2.Attr = attr
			c2.Text = ""
		}
		lastCellX = x + used
		used += rw
	}
	return used
}

func (s *Screen) Fill(x, y, w int, text string, attr Attr) {
	if y < 0 || y >= s.H || w < 1 {
		return
	}
	text = strings.ReplaceAll(Sanitize(text), "\n", `\n`)
	rw := StringWidth(text)
	if rw < 1 {
		rw = 1
	}
	for i := 0; i < w; i++ {
		cx := x + i
		if cx < 0 || cx >= s.W {
			continue
		}
		c := s.at(cx, y)
		c.Attr = attr
		if i%rw == 0 {
			c.Text = text
			c.Cont = false
		} else {
			c.Text = ""
			c.Cont = true
		}
	}
}

func (s *Screen) Row(y int) string {
	if y < 0 || y >= s.H {
		return ""
	}
	var b strings.Builder
	for x := 0; x < s.W; x++ {
		c := s.cells[y*s.W+x]
		if c.Cont {
			continue
		}
		if c.Text == "" {
			b.WriteByte(' ')
		} else {
			b.WriteString(c.Text)
		}
	}
	return b.String()
}

func (s *Screen) String() string {
	rows := make([]string, s.H)
	for y := 0; y < s.H; y++ {
		rows[y] = s.Row(y)
	}
	return strings.Join(rows, "\n")
}

// ANSI renders the complete frame using only internal ANSI sequences and
// sanitized cell text.
func (s *Screen) ANSI() string {
	var b strings.Builder
	b.WriteString("\x1b[H")
	for y := 0; y < s.H; y++ {
		fmt.Fprintf(&b, "\x1b[%d;1H", y+1)
		var cur Attr = 255
		for x := 0; x < s.W; x++ {
			c := s.cells[y*s.W+x]
			if c.Cont {
				continue
			}
			if c.Attr != cur {
				b.WriteString("\x1b[0m")
				if c.Attr&AttrBold != 0 {
					b.WriteString("\x1b[1m")
				}
				if c.Attr&AttrReverse != 0 {
					b.WriteString("\x1b[7m")
				}
				if c.Attr&AttrGreen != 0 {
					b.WriteString("\x1b[92m")
				}
				if c.Attr&AttrRed != 0 {
					b.WriteString("\x1b[91m")
				}
				if c.Attr&AttrYellow != 0 {
					b.WriteString("\x1b[33m")
				}
				if c.Attr&AttrUnderline != 0 {
					b.WriteString("\x1b[4m")
				}
				cur = c.Attr
			}
			if c.Text == "" {
				b.WriteByte(' ')
			} else {
				b.WriteString(c.Text)
			}
		}
		if cur != AttrNormal {
			b.WriteString("\x1b[0m")
		}
	}
	b.WriteString("\x1b[0m")
	return b.String()
}
