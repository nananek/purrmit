package console

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"github.com/nananek/purrmit/internal/approval"
	"github.com/nananek/purrmit/internal/config"
)

type fakeController struct {
	mu         sync.Mutex
	pending    []approval.Entry
	running    []approval.Entry
	decisions  []decisionCall
	interrupts []interruptCall
	decideErr  error
	intErr     error
}

type decisionCall struct {
	id   string
	d    approval.Decision
	text string
}

type interruptCall struct {
	id  string
	sig approval.Signal
}

func (f *fakeController) Pending() []approval.Entry {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]approval.Entry(nil), f.pending...)
}
func (f *fakeController) Running() []approval.Entry {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]approval.Entry(nil), f.running...)
}
func (f *fakeController) Decide(id string, d approval.Decision, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.decideErr != nil {
		return f.decideErr
	}
	f.decisions = append(f.decisions, decisionCall{id: id, d: d, text: text})
	for i, e := range f.pending {
		if e.ID == id {
			f.pending = append(f.pending[:i], f.pending[i+1:]...)
			break
		}
	}
	return nil
}
func (f *fakeController) Interrupt(id string, sig approval.Signal) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.intErr != nil {
		return f.intErr
	}
	f.interrupts = append(f.interrupts, interruptCall{id: id, sig: sig})
	return nil
}

func fixedNow() time.Time {
	return time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
}

func testEntry(id string) approval.Entry {
	now := fixedNow()
	return approval.Entry{
		ID:          id,
		Explanation: id + " の説明",
		TargetName:  "local",
		Target:      config.Target{Type: "local"},
		Cwd:         "/tmp/work",
		Command:     "echo " + id,
		TimeoutSec:  300,
		Peer: approval.PeerInfo{
			NodeName:       "muse.example.ts.net",
			Tags:           []string{"tag:muse-agent"},
			IP:             "100.64.0.2",
			KeyFingerprint: "SHA256:abcdef",
			KeyComment:     "muse-key",
		},
		ReceivedAt: now,
		ExpiresAt:  now.Add(600 * time.Second),
	}
}

func sshEntry(id string) approval.Entry {
	e := testEntry(id)
	e.TargetName = "prod"
	e.Target = config.Target{Type: "ssh", Destination: "deploy@prod.example", Port: 2222, Cwd: "/srv/app"}
	e.Cwd = "/srv/app"
	e.Command = "cd -- '/srv/app' && echo " + id
	e.ReceivedAt = fixedNow()
	e.ExpiresAt = fixedNow().Add(600 * time.Second)
	e.StartedAt = fixedNow()
	return e
}

func screenRow(s *Screen, y int) string { return s.Row(y) }

func screenText(s *Screen) string { return s.String() }

func TestSanitizeAndWidth(t *testing.T) {
	in := "a\x1b[31mb\rc\x00d\tZ\u202eE\ufeffF\n二行目" + string([]byte{0xff})
	out := Sanitize(in)
	for _, r := range out {
		if r == '\n' {
			continue
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			t.Fatalf("sanitized output still contains control %U: %q", r, out)
		}
	}
	for _, want := range []string{`\x1b`, `\r`, `\x00`, `\u202e`, `\ufeff`, `\xff`, "\n", "    Z"} {
		if !strings.Contains(out, want) {
			t.Fatalf("sanitized output %q missing %q", out, want)
		}
	}
	if strings.Contains(out, "\x1b") {
		t.Fatal("raw ESC leaked")
	}
	if got := RuneWidth('漢'); got != 2 {
		t.Fatalf("RuneWidth(漢) = %d", got)
	}
	if got := RuneWidth('a'); got != 1 {
		t.Fatalf("RuneWidth(a) = %d", got)
	}
	if got := RuneWidth('\u0301'); got != 0 {
		t.Fatalf("RuneWidth(combining) = %d", got)
	}
	if got := RuneWidth('😀'); got != 2 {
		t.Fatalf("RuneWidth(emoji) = %d", got)
	}
	if got := StringWidth("a漢b"); got != 4 {
		t.Fatalf("StringWidth = %d", got)
	}
	if got := TruncateToWidth("abcdef", 4); StringWidth(got) > 4 || !strings.HasSuffix(got, "…") {
		t.Fatalf("TruncateToWidth = %q", got)
	}
}

func maxLongCommand() string {
	base := "echo " + strings.Repeat("あ漢", 5000)
	suffix := "\x1b[31m" + "\u202eEND_MARKER"
	pad := 32768 - len(base) - len(suffix)
	if pad < 0 {
		panic("base too long")
	}
	return base + "\x1b[31m" + strings.Repeat("z", pad) + "\u202eEND_MARKER"
}

func TestLayoutNumberedAndLongText(t *testing.T) {
	rows := LayoutNumbered("ab\n"+strings.Repeat("漢", 25), 10)
	if len(rows) < 4 {
		t.Fatalf("rows = %d", len(rows))
	}
	if rows[0].LineNo != 1 || rows[0].Text != "ab" || rows[0].Continue {
		t.Fatalf("row0 = %+v", rows[0])
	}
	for _, r := range rows[1:] {
		if StringWidth(r.Text) > 10 {
			t.Fatalf("row exceeds width: %+v", r)
		}
		if r.LineNo != 2 {
			t.Fatalf("row line number = %d", r.LineNo)
		}
	}
	if rows[1].Continue {
		t.Fatalf("first row of logical line should not be a continuation: %+v", rows[1])
	}
	if !rows[2].Continue {
		t.Fatalf("second wrapped row should be continuation: %+v", rows[2])
	}

	long := maxLongCommand()
	if len(long) != 32768 {
		t.Fatalf("long command length = %d, want 32768", len(long))
	}
	formatted := formatNumberedRows(long, 78)
	if len(formatted) < 100 {
		t.Fatalf("expected many rows, got %d", len(formatted))
	}
	var stripped strings.Builder
	for _, row := range formatted {
		text := row.text()
		if StringWidth(text) > 78 {
			t.Fatalf("formatted row exceeds width (%d): %q", StringWidth(text), text)
		}
		if strings.ContainsAny(text, "\x1b\r\x00") {
			t.Fatalf("raw control in row: %q", text)
		}
		if len(text) < numberedPrefixWidth {
			t.Fatalf("short formatted row: %q", text)
		}
		stripped.WriteString(text[numberedPrefixWidth:])
		// The line number is plain and the body is bold.
		if len(row.segments) != 2 || row.segments[0].attr != AttrNormal || row.segments[1].attr != AttrBold {
			t.Fatalf("numbered row segments = %+v, want plain number and bold body", row.segments)
		}
	}
	if stripped.String() != Sanitize(long) {
		t.Fatal("wrapping lost or altered text content")
	}
}

func TestModelRenderListSelectionAndDetails(t *testing.T) {
	ctrl := &fakeController{pending: []approval.Entry{testEntry("p1"), testEntry("p2")}, running: []approval.Entry{sshEntry("r1")}}
	m := NewModel(ctrl, fixedNow)
	m.Refresh()
	s := m.Render(80, 24)
	if !strings.Contains(screenRow(s, 0), "[待ち (2)]") || !strings.Contains(screenRow(s, 0), "[実行中 (1)]") {
		t.Fatalf("header = %q", screenRow(s, 0))
	}
	if s.cells[0*s.W+1].Attr&AttrReverse == 0 {
		t.Fatal("active tab should be reverse")
	}
	if !strings.Contains(screenRow(s, 1), "p1") || !strings.Contains(screenRow(s, 1), "p1 の説明") {
		t.Fatalf("list row1 = %q", screenRow(s, 1))
	}
	if s.cells[1*s.W+0].Attr&AttrReverse == 0 || s.cells[1*s.W+79].Attr&AttrReverse == 0 {
		t.Fatal("selected row should be reverse across width")
	}
	if s.cells[2*s.W+0].Attr&AttrReverse != 0 {
		t.Fatal("unselected row should not be reverse")
	}
	text := screenText(s)
	for _, want := range []string{
		"依頼元: muse.example.ts.net", "タグ: tag:muse-agent", "接続元 IP: 100.64.0.2",
		"使用公開鍵: SHA256:abcdef", "muse-key", "このマシン（ゲートウェイ）", "cwd: /tmp/work",
		"説明（エージェントが書いた未検証のテキスト）", "p1 の説明", "実行されるコマンド全文", "echo p1",
		"1 | p1 の説明", "1 | echo p1",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("detail missing %q\n%s", want, text)
		}
	}
	if !strings.Contains(screenRow(s, 7), "詳細 1-") || !strings.Contains(screenRow(s, 7), "/ ") {
		t.Fatalf("detail header = %q", screenRow(s, 7))
	}

	m.HandleKey(Key{Kind: KeyDown})
	s = m.Render(80, 24)
	if m.selected[TabPending] != "p2" {
		t.Fatalf("selected = %q, want p2", m.selected[TabPending])
	}
	if s.cells[2*s.W+0].Attr&AttrReverse == 0 {
		t.Fatal("p2 row should now be selected/reverse")
	}

	m.HandleKey(Key{Kind: KeyTab})
	s = m.Render(80, 24)
	if m.active != TabRunning || screenRow(s, 0)[0:len("[実行中 (1)]")] == "" {
		t.Fatalf("did not switch to running tab: %q", screenRow(s, 0))
	}
	// The active tab marker is now on the running tab; check the row text.
	if !strings.Contains(screenRow(s, 1), "r1") {
		t.Fatalf("running list = %q", screenRow(s, 1))
	}
	text = screenText(s)
	for _, want := range []string{"SSH ターゲット prod", "deploy@prod.example", "port 2222", "cwd: /srv/app", "実行中", "cd -- '/srv/app' && echo r1"} {
		if !strings.Contains(text, want) {
			t.Fatalf("running detail missing %q\n%s", want, text)
		}
	}
}

func TestModelScrollsLongCommandToEnd(t *testing.T) {
	longCmd := maxLongCommand()
	e := testEntry("long")
	e.Command = longCmd
	e.Explanation = strings.Repeat("説明の行\n", 30)
	ctrl := &fakeController{pending: []approval.Entry{e}}
	m := NewModel(ctrl, fixedNow)
	m.Refresh()
	s := m.Render(80, 24)
	for y := 0; y < 24; y++ {
		if StringWidth(screenRow(s, y)) > 80 {
			t.Fatalf("row %d exceeds width: %d", y, StringWidth(screenRow(s, y)))
		}
	}
	if strings.ContainsAny(screenText(s), "\x1b\r\x00") {
		t.Fatalf("raw control leaked into screen")
	}
	rows := buildDetailRows(e, false, fixedNow(), 78, 1)
	l := layoutFor(80, 24)
	maxOff := len(rows) - l.contentH
	if maxOff <= 0 {
		t.Fatalf("expected scrolling, rows=%d contentH=%d", len(rows), l.contentH)
	}
	header := screenRow(s, l.detailTop)
	if !strings.Contains(header, fmt.Sprintf("/ %d 行", len(rows))) {
		t.Fatalf("header = %q, want total %d", header, len(rows))
	}
	pages := maxOff/l.contentH + 5
	for i := 0; i < pages; i++ {
		m.HandleKey(Key{Kind: KeyPgDn})
	}
	s = m.Render(80, 24)
	key := m.scrollKey(TabPending, "long")
	if m.scroll[key] != maxOff {
		t.Fatalf("scroll = %d, want max %d", m.scroll[key], maxOff)
	}
	header = screenRow(s, l.detailTop)
	if !strings.Contains(header, fmt.Sprintf("/ %d 行", len(rows))) || !strings.Contains(header, fmt.Sprintf("詳細 %d-%d", maxOff+1, len(rows))) {
		t.Fatalf("scrolled header = %q", header)
	}
	detailText := strings.Join(func() []string {
		var out []string
		for y := l.contentTop; y < l.statusY; y++ {
			out = append(out, screenRow(s, y))
		}
		return out
	}(), "\n")
	if !strings.Contains(detailText, "END_MARKER") {
		t.Fatalf("end marker not visible after scrolling:\n%s", detailText)
	}
	if strings.ContainsAny(screenText(s), "\x1b\r\x00") {
		t.Fatalf("raw control leaked after scroll")
	}
	// PgUp goes back.
	m.HandleKey(Key{Kind: KeyPgUp})
	if m.scroll[key] >= maxOff {
		t.Fatal("PgUp did not move scroll offset")
	}

	// Resize preserves selected item and clamps scroll.
	for i := 0; i < pages; i++ {
		m.HandleKey(Key{Kind: KeyPgDn})
	}
	s = m.Render(120, 30)
	if m.selected[TabPending] != "long" {
		t.Fatalf("selection lost on resize: %q", m.selected[TabPending])
	}
	for y := 0; y < 30; y++ {
		if StringWidth(screenRow(s, y)) > 120 {
			t.Fatalf("row %d exceeds resized width", y)
		}
	}
	newRows := buildDetailRows(e, false, fixedNow(), 118, 1)
	newL := layoutFor(120, 30)
	newMax := len(newRows) - newL.contentH
	if newMax < 0 {
		newMax = 0
	}
	if m.scroll[key] > newMax {
		t.Fatalf("scroll not clamped after resize: %d > %d", m.scroll[key], newMax)
	}
}

func TestLayoutLeavesBottomRowEmpty(t *testing.T) {
	for _, h := range []int{24, 30} {
		l := layoutFor(80, h)
		if l.helpY != h-2 {
			t.Fatalf("helpY = %d, want %d", l.helpY, h-2)
		}
		if l.statusY != h-3 {
			t.Fatalf("statusY = %d, want %d", l.statusY, h-3)
		}
		if l.contentH != l.statusY-l.contentTop {
			t.Fatalf("contentH = %d, want statusY-contentTop = %d", l.contentH, l.statusY-l.contentTop)
		}
	}
	ctrl := &fakeController{pending: []approval.Entry{testEntry("p1")}}
	m := NewModel(ctrl, fixedNow)
	m.Refresh()
	s := m.Render(80, 24)
	if !strings.Contains(screenRow(s, 22), "[y 認可]") {
		t.Fatalf("button row = %q", screenRow(s, 22))
	}
	if strings.TrimSpace(screenRow(s, 23)) != "" {
		t.Fatalf("bottom row should be blank: %q", screenRow(s, 23))
	}
	// The blank bottom row is not part of any button's hit area.
	ranges, _ := m.buttonRanges()
	x := (ranges[0][0] + ranges[0][1]) / 2
	clickAt(m, x, 23)
	if len(ctrl.decisions) != 0 {
		t.Fatalf("click on blank bottom row decided: %+v", ctrl.decisions)
	}
	clickAt(m, x, 22)
	if len(ctrl.decisions) != 1 {
		t.Fatalf("click on the button row decided %d times", len(ctrl.decisions))
	}
}

func TestModelShowsConnectionInfoAtTop(t *testing.T) {
	ctrl := &fakeController{pending: []approval.Entry{testEntry("p1")}}
	m := NewModel(ctrl, fixedNow)
	m.SetConnection(ConnectionInfo{
		ExecutionHost: "kts_sz@ayaka",
		SSHHostname:   "purrmit.tail2c8c7.ts.net",
		SSHUser:       "agent",
		SSHPort:       22,
		LocalCwd:      "/home/kts_sz/repos/purrmit",
		HomeDir:       "/home/kts_sz",
	})
	m.Refresh()
	s := m.Render(80, 24)
	if row := screenRow(s, 0); !strings.Contains(row, "running as: kts_sz@ayaka") || strings.Contains(row, "default cwd") {
		t.Fatalf("connection row 0 = %q", row)
	}
	if row := screenRow(s, 1); !strings.Contains(row, "default cwd: ~/repos/purrmit") {
		t.Fatalf("connection row 1 = %q", row)
	}
	if row := screenRow(s, 2); !strings.Contains(row, "command to connect: ssh -T -p 22 agent@purrmit.tail2c8c7.ts.net hello") {
		t.Fatalf("connection row 2 = %q", row)
	}
	if row := screenRow(s, 3); !strings.Contains(row, "[待ち (1)]") {
		t.Fatalf("tab row = %q", row)
	}
	if row := screenRow(s, 4); !strings.Contains(row, "p1") {
		t.Fatalf("list row = %q", row)
	}
	if lines := m.connectionLines(); len(lines) != 3 {
		t.Fatalf("connection info must be three lines, got %q", lines)
	}
	for y := 0; y < 24; y++ {
		if StringWidth(screenRow(s, y)) > 80 {
			t.Fatalf("row %d exceeds width", y)
		}
	}

	// $HOME itself is abbreviated to "~".
	m.SetConnection(ConnectionInfo{
		ExecutionHost: "kts_sz@ayaka",
		SSHHostname:   "purrmit.tail2c8c7.ts.net",
		SSHUser:       "agent",
		SSHPort:       22,
		LocalCwd:      "/home/kts_sz",
		HomeDir:       "/home/kts_sz",
	})
	m.Refresh()
	s = m.Render(80, 24)
	if row := screenRow(s, 1); !strings.Contains(row, "default cwd: ~") || strings.Contains(row, "/home/kts_sz") {
		t.Fatalf("home cwd row = %q", row)
	}
}

func TestModelSmallTerminalMessage(t *testing.T) {
	ctrl := &fakeController{pending: []approval.Entry{testEntry("p1")}}
	m := NewModel(ctrl, fixedNow)
	m.Refresh()
	for _, sz := range [][2]int{{60, 20}, {79, 24}, {80, 23}, {20, 5}} {
		s := m.Render(sz[0], sz[1])
		text := screenText(s)
		if !strings.Contains(text, "小さすぎ") && sz[0] < 70 {
			// At very small sizes the message itself is truncated, but the frame must not panic or exceed bounds.
			if len(text) == 0 {
				t.Fatalf("empty frame at %v", sz)
			}
			continue
		}
		if sz[0] >= 60 && !strings.Contains(text, "80x24") {
			t.Fatalf("missing size guidance at %v:\n%s", sz, text)
		}
		for y := 0; y < sz[1]; y++ {
			if StringWidth(screenRow(s, y)) > sz[0] {
				t.Fatalf("row exceeds width at %v", sz)
			}
		}
	}
}

func TestModelDecisionsInputAndConfirm(t *testing.T) {
	ctrl := &fakeController{pending: []approval.Entry{testEntry("p1"), testEntry("p2")}, running: []approval.Entry{sshEntry("r1")}}
	m := NewModel(ctrl, fixedNow)
	m.Refresh()

	// y allows selected pending.
	m.HandleKey(Key{Kind: KeyRune, Rune: 'y'})
	if len(ctrl.decisions) != 1 || ctrl.decisions[0] != (decisionCall{id: "p1", d: approval.DecisionAllow}) {
		t.Fatalf("decisions = %+v", ctrl.decisions)
	}
	if m.status != "認可しました" {
		t.Fatalf("status = %q", m.status)
	}
	m.Refresh()
	if m.selected[TabPending] != "p2" {
		t.Fatalf("selected after allow = %q", m.selected[TabPending])
	}

	// n denies selected pending.
	m.HandleKey(Key{Kind: KeyRune, Rune: 'n'})
	if len(ctrl.decisions) != 2 || ctrl.decisions[1] != (decisionCall{id: "p2", d: approval.DecisionDeny}) {
		t.Fatalf("decisions = %+v", ctrl.decisions)
	}
	ctrl.pending = append(ctrl.pending, testEntry("p3"), testEntry("p4"))
	m.Refresh()

	// r enters reason input, supports backspace, Enter denies with text.
	m.HandleKey(Key{Kind: KeyRune, Rune: 'r'})
	if m.mode != modeInputReason {
		t.Fatalf("mode = %v", m.mode)
	}
	for _, r := range "りゆう" {
		m.HandleKey(Key{Kind: KeyRune, Rune: r})
	}
	m.HandleKey(Key{Kind: KeyBackspace})
	m.HandleKey(Key{Kind: KeyRune, Rune: 'い'})
	s := m.Render(80, 24)
	if !strings.Contains(screenRow(s, 21), "拒否理由: りゆい") {
		t.Fatalf("input line = %q", screenRow(s, 21))
	}
	m.HandleKey(Key{Kind: KeyEnter})
	if len(ctrl.decisions) != 3 || ctrl.decisions[2] != (decisionCall{id: "p3", d: approval.DecisionDeny, text: "りゆい"}) {
		t.Fatalf("decisions = %+v", ctrl.decisions)
	}
	if m.mode != modeNormal {
		t.Fatalf("mode after enter = %v", m.mode)
	}

	// q requires non-blank text, then asks a question.
	m.HandleKey(Key{Kind: KeyRune, Rune: 'q'})
	m.HandleKey(Key{Kind: KeyEnter})
	if len(ctrl.decisions) != 3 {
		t.Fatal("blank question must not be sent")
	}
	s = m.Render(80, 24)
	if !strings.Contains(screenRow(s, 22), "質問文を入力してください") {
		t.Fatalf("blank question status not shown: %q", screenRow(s, 22))
	}
	for _, r := range "なぜ？" {
		m.HandleKey(Key{Kind: KeyRune, Rune: r})
	}
	m.HandleKey(Key{Kind: KeyEnter})
	if len(ctrl.decisions) != 4 || ctrl.decisions[3] != (decisionCall{id: "p4", d: approval.DecisionQuestion, text: "なぜ？"}) {
		t.Fatalf("decisions = %+v", ctrl.decisions)
	}

	// Esc cancels input without deciding.
	ctrl.pending = append(ctrl.pending, testEntry("p5"))
	m.Refresh()
	m.HandleKey(Key{Kind: KeyRune, Rune: 'r'})
	m.HandleKey(Key{Kind: KeyRune, Rune: 'x'})
	m.HandleKey(Key{Kind: KeyEsc})
	if m.mode != modeNormal || len(ctrl.decisions) != 4 {
		t.Fatalf("esc input: mode=%v decisions=%d", m.mode, len(ctrl.decisions))
	}

	// K on running requires confirmation and only then sends SIGKILL.
	m.HandleKey(Key{Kind: KeyTab})
	if m.active != TabRunning {
		t.Fatal("not on running tab")
	}
	m.HandleKey(Key{Kind: KeyRune, Rune: 'K'})
	if m.mode != modeConfirmKill || len(ctrl.interrupts) != 0 {
		t.Fatal("K must show confirmation first")
	}
	s = m.Render(80, 24)
	text := screenText(s)
	if !strings.Contains(text, "SIGKILL の確認") || !strings.Contains(text, "壊れる") {
		t.Fatalf("kill confirmation not shown:\n%s", text)
	}
	m.HandleKey(Key{Kind: KeyRune, Rune: 'n'})
	if m.mode != modeNormal || len(ctrl.interrupts) != 0 {
		t.Fatal("n must cancel kill confirmation")
	}
	m.HandleKey(Key{Kind: KeyRune, Rune: 'K'})
	m.HandleKey(Key{Kind: KeyRune, Rune: 'y'})
	if len(ctrl.interrupts) != 1 || ctrl.interrupts[0] != (interruptCall{id: "r1", sig: approval.SignalKILL}) {
		t.Fatalf("interrupts = %+v", ctrl.interrupts)
	}

	// Ctrl+C on running sends SIGINT.
	m.HandleKey(Key{Kind: KeyCtrlC})
	if len(ctrl.interrupts) != 2 || ctrl.interrupts[1] != (interruptCall{id: "r1", sig: approval.SignalINT}) {
		t.Fatalf("interrupts = %+v", ctrl.interrupts)
	}

	// Ctrl+C on pending tab does not interrupt.
	m.HandleKey(Key{Kind: KeyTab})
	before := len(ctrl.interrupts)
	m.HandleKey(Key{Kind: KeyCtrlC})
	if len(ctrl.interrupts) != before {
		t.Fatal("Ctrl+C on pending tab must not interrupt")
	}

	// Esc with work shows exit confirmation; n cancels; y quits.
	m.HandleKey(Key{Kind: KeyEsc})
	if m.Quit() || m.mode != modeConfirmExit {
		t.Fatalf("quit=%v mode=%v", m.Quit(), m.mode)
	}
	s = m.Render(80, 24)
	if !strings.Contains(screenText(s), "終了の確認") {
		t.Fatal("exit confirmation not shown")
	}
	m.HandleKey(Key{Kind: KeyRune, Rune: 'n'})
	if m.Quit() || m.mode != modeNormal {
		t.Fatal("n must cancel exit")
	}
	m.HandleKey(Key{Kind: KeyEsc})
	m.HandleKey(Key{Kind: KeyRune, Rune: 'y'})
	if !m.Quit() {
		t.Fatal("y on exit confirmation should quit")
	}

	// Empty state: Esc quits immediately.
	empty := NewModel(&fakeController{}, fixedNow)
	empty.Refresh()
	empty.HandleKey(Key{Kind: KeyEsc})
	if !empty.Quit() {
		t.Fatal("Esc with no work should quit immediately")
	}
}

func TestModelDoesNotRetargetDecisionAfterSelectionDisappears(t *testing.T) {
	t.Run("allow", func(t *testing.T) {
		ctrl := &fakeController{pending: []approval.Entry{testEntry("A"), testEntry("B")}}
		m := NewModel(ctrl, fixedNow)
		m.Refresh()
		if m.selected[TabPending] != "A" {
			t.Fatalf("selected = %q", m.selected[TabPending])
		}
		ctrl.mu.Lock()
		ctrl.pending = []approval.Entry{testEntry("B")}
		ctrl.mu.Unlock()
		m.HandleKey(Key{Kind: KeyRune, Rune: 'y'})
		if len(ctrl.decisions) != 0 {
			t.Fatalf("decision retargeted to another request: %+v", ctrl.decisions)
		}
		if !strings.Contains(m.status, "終了") {
			t.Fatalf("status = %q", m.status)
		}
	})

	t.Run("input", func(t *testing.T) {
		ctrl := &fakeController{pending: []approval.Entry{testEntry("A"), testEntry("B")}}
		m := NewModel(ctrl, fixedNow)
		m.Refresh()
		m.HandleKey(Key{Kind: KeyRune, Rune: 'r'})
		ctrl.mu.Lock()
		ctrl.pending = []approval.Entry{testEntry("B")}
		ctrl.mu.Unlock()
		m.HandleKey(Key{Kind: KeyRune, Rune: 'n'})
		m.HandleKey(Key{Kind: KeyEnter})
		if len(ctrl.decisions) != 0 {
			t.Fatalf("input decision retargeted to another request: %+v", ctrl.decisions)
		}
	})

	t.Run("interrupt", func(t *testing.T) {
		ctrl := &fakeController{running: []approval.Entry{sshEntry("R1"), sshEntry("R2")}}
		m := NewModel(ctrl, fixedNow)
		m.HandleKey(Key{Kind: KeyTab})
		ctrl.mu.Lock()
		ctrl.running = []approval.Entry{sshEntry("R2")}
		ctrl.mu.Unlock()
		m.HandleKey(Key{Kind: KeyCtrlC})
		if len(ctrl.interrupts) != 0 {
			t.Fatalf("interrupt retargeted to another request: %+v", ctrl.interrupts)
		}
	})
}

func TestModelHelpOverlayAndErrors(t *testing.T) {
	ctrl := &fakeController{pending: []approval.Entry{testEntry("p1")}}
	m := NewModel(ctrl, fixedNow)
	m.Refresh()
	m.HandleKey(Key{Kind: KeyRune, Rune: '?'})
	if m.mode != modeHelp {
		t.Fatalf("mode = %v", m.mode)
	}
	s := m.Render(80, 24)
	text := screenText(s)
	for _, want := range []string{"purrmit 操作", "PgUp/PgDn", "SIGKILL", "この操作の説明", "マウス", "ホイール", "ボタン"} {
		if !strings.Contains(text, want) {
			t.Fatalf("help missing %q:\n%s", want, text)
		}
	}
	m.HandleKey(Key{Kind: KeyRune, Rune: 'y'})
	if m.mode != modeNormal || len(ctrl.decisions) != 0 {
		t.Fatal("any key should close help without deciding")
	}

	ctrl.decideErr = errors.New("queue error")
	m.HandleKey(Key{Kind: KeyRune, Rune: 'y'})
	if !strings.Contains(m.status, "認可できませんでした") {
		t.Fatalf("status = %q", m.status)
	}
	ctrl.decideErr = nil
	ctrl.intErr = errors.New("not running")
	ctrl.running = append(ctrl.running, sshEntry("r1"))
	m.HandleKey(Key{Kind: KeyTab})
	m.HandleKey(Key{Kind: KeyCtrlC})
	if !strings.Contains(m.status, "SIGINT を送れませんでした") {
		t.Fatalf("status = %q", m.status)
	}

	// The bottom button line must fit in 80 columns in every mode.
	for _, mode := range []mode{modeNormal, modeInputReason, modeInputQuestion, modeConfirmKill, modeConfirmExit} {
		for _, tab := range []Tab{TabPending, TabRunning} {
			m.mode = mode
			m.active = tab
			m.status = ""
			if StringWidth(m.helpLineText()) > 78 {
				t.Fatalf("help line too wide for 80 columns (mode=%v tab=%v): %d (%q)", mode, tab, StringWidth(m.helpLineText()), m.helpLineText())
			}
		}
	}
}

func TestKeyParser(t *testing.T) {
	var p KeyParser
	keys := p.Feed([]byte("\x1b[A\x1b[B\x1b[5~\x1b[6~\t\x03"))
	want := []KeyKind{KeyUp, KeyDown, KeyPgUp, KeyPgDn, KeyTab, KeyCtrlC}
	if len(keys) != len(want) {
		t.Fatalf("keys = %+v", keys)
	}
	for i := range want {
		if keys[i].Kind != want[i] {
			t.Fatalf("key %d = %+v, want %v", i, keys[i], want[i])
		}
	}
	// UTF-8 rune split across chunks.
	if got := p.Feed([]byte{0xe3}); len(got) != 0 {
		t.Fatalf("incomplete rune should wait: %+v", got)
	}
	if got := p.Feed([]byte{0x81, 0x82}); len(got) != 1 || got[0].Kind != KeyRune || got[0].Rune != 'あ' {
		t.Fatalf("split rune = %+v", got)
	}
	// Lone ESC waits, then FlushEsc emits Esc.
	if got := p.Feed([]byte{0x1b}); len(got) != 0 || !p.PendingEsc() {
		t.Fatalf("lone ESC should wait: %+v", got)
	}
	if got := p.FlushEsc(); len(got) != 1 || got[0].Kind != KeyEsc {
		t.Fatalf("FlushEsc = %+v", got)
	}
	// ESC followed by printable emits Esc then rune.
	got := p.Feed([]byte("\x1bx"))
	if len(got) != 2 || got[0].Kind != KeyEsc || got[1].Kind != KeyRune || got[1].Rune != 'x' {
		t.Fatalf("ESC+x = %+v", got)
	}
	// SS3 arrows.
	got = p.Feed([]byte("\x1bOA\x1bOB"))
	if len(got) != 2 || got[0].Kind != KeyUp || got[1].Kind != KeyDown {
		t.Fatalf("SS3 arrows = %+v", got)
	}
}

func TestLeaveTerminalRestores(t *testing.T) {
	var buf bytes.Buffer
	restored := false
	leaveTerminal(&buf, func() { restored = true })
	if !restored {
		t.Fatal("terminal restore callback was not called")
	}
	if buf.String() != leaveScreenSeq {
		t.Fatalf("cleanup sequence = %q", buf.String())
	}
	if !strings.Contains(buf.String(), "\x1b[?1049l") || !strings.Contains(buf.String(), "\x1b[?25h") {
		t.Fatalf("cleanup sequence missing alternate screen/cursor restore: %q", buf.String())
	}
	if !strings.Contains(enterScreenSeq, "\x1b[?1000h") || !strings.Contains(enterScreenSeq, "\x1b[?1006h") {
		t.Fatalf("enter sequence does not enable mouse reporting: %q", enterScreenSeq)
	}
	if !strings.Contains(buf.String(), "\x1b[?1006l") || !strings.Contains(buf.String(), "\x1b[?1000l") {
		t.Fatalf("cleanup sequence does not disable mouse reporting: %q", buf.String())
	}
	if !strings.Contains(enterScreenSeq, "\x1b[?1003h") {
		t.Fatalf("enter sequence does not enable motion reporting: %q", enterScreenSeq)
	}
	if !strings.Contains(buf.String(), "\x1b[?1003l") {
		t.Fatalf("cleanup sequence does not disable motion reporting: %q", buf.String())
	}
	if strings.Index(buf.String(), "\x1b[?1003l") > strings.Index(buf.String(), "\x1b[?1049l") {
		t.Fatalf("motion reporting disabled after leaving the alternate screen: %q", buf.String())
	}
}

func TestNumberedBodyIsBoldAndNumberIsPlain(t *testing.T) {
	ctrl := &fakeController{pending: []approval.Entry{testEntry("p1")}}
	m := NewModel(ctrl, fixedNow)
	m.Refresh()
	s := m.Render(80, 24)
	// Find the explanation body row "    1 | p1 の説明" and check the
	// attributes cell by cell: the number and separator are plain, the
	// body text is bold.
	found := false
	for y := 0; y < s.H; y++ {
		row := screenRow(s, y)
		idx := strings.Index(row, "1 | p1")
		if idx < 0 {
			continue
		}
		found = true
		// Detail rows start at x=1; the prefix is 8 columns wide.
		if attr := s.cells[y*s.W+1+4].Attr; attr&AttrBold != 0 {
			t.Fatalf("line number cell is bold: attr=%v row=%q", attr, row)
		}
		if attr := s.cells[y*s.W+1+8].Attr; attr&AttrBold == 0 {
			t.Fatalf("body cell is not bold: attr=%v row=%q", attr, row)
		}
	}
	if !found {
		t.Fatalf("explanation row not found:\n%s", screenText(s))
	}
}

func TestDetailCwdValueIsBold(t *testing.T) {
	rows := buildDetailRows(testEntry("p1"), false, fixedNow(), 80, 1)
	var cwdRow *detailRow
	for i := range rows {
		if rows[i].text() == "cwd: /tmp/work" {
			cwdRow = &rows[i]
			break
		}
	}
	if cwdRow == nil {
		t.Fatalf("cwd row not found: %+v", rows)
	}
	if len(cwdRow.segments) != 2 {
		t.Fatalf("cwd row segments = %d, want 2: %+v", len(cwdRow.segments), cwdRow.segments)
	}
	if seg := cwdRow.segments[0]; seg.text != "cwd: " || seg.attr != AttrNormal {
		t.Fatalf("label segment = %+v, want text %q attr %v", seg, "cwd: ", AttrNormal)
	}
	if seg := cwdRow.segments[1]; seg.text != "/tmp/work" || seg.attr != AttrBold {
		t.Fatalf("value segment = %+v, want text %q attr %v", seg, "/tmp/work", AttrBold)
	}

	long := "/very/long/path/that/keeps/going/and/going/work"
	e := testEntry("p1")
	e.Cwd = long
	rows = buildDetailRows(e, false, fixedNow(), 30, 1)
	start := -1
	for i := range rows {
		if strings.HasPrefix(rows[i].text(), "cwd: ") {
			start = i
			break
		}
	}
	if start < 0 {
		t.Fatalf("cwd row not found: %+v", rows)
	}
	var joined strings.Builder
	continuations := 0
	for i := start; i < len(rows); i++ {
		row := rows[i]
		if i > start {
			if len(row.segments) != 2 || row.segments[0].text != strings.Repeat(" ", len("cwd: ")) || row.segments[0].attr != AttrNormal {
				break
			}
			continuations++
		}
		if len(row.segments) != 2 {
			t.Fatalf("cwd row segments = %d, want 2", len(row.segments))
		}
		if row.segments[0].attr != AttrNormal {
			t.Fatalf("cwd label attr = %v, want %v", row.segments[0].attr, AttrNormal)
		}
		if row.segments[1].attr != AttrBold {
			t.Fatalf("cwd value attr = %v, want %v", row.segments[1].attr, AttrBold)
		}
		joined.WriteString(row.segments[1].text)
	}
	if continuations == 0 {
		t.Fatal("long cwd did not wrap to a continuation row")
	}
	if joined.String() != long {
		t.Fatalf("bold cwd = %q, want %q", joined.String(), long)
	}
}

func TestFileCommandDetail(t *testing.T) {
	e := testEntry("f1")
	e.Kind = "edit"
	e.Command = "edit /tmp/work/app.conf"
	e.Path = "/tmp/work/app.conf"
	e.Patch = "@@ -1 +1 @@\n-key = old\n+key = new\n"
	e.ExpectedSHA256 = strings.Repeat("a", 64)
	rows := buildDetailRows(e, false, fixedNow(), 78, 1)
	var texts []string
	for _, row := range rows {
		texts = append(texts, row.text())
	}
	joined := strings.Join(texts, "\n")
	for _, want := range []string{
		"ファイルの編集 (edit):",
		"path: /tmp/work/app.conf",
		"現在の内容の SHA-256 (expected_sha256):",
		strings.Repeat("a", 64),
		"差分（patch）:",
		"-key = old",
		"+key = new",
		"一致しない場合は書き込みません",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("edit detail missing %q:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "実行されるコマンド全文") {
		t.Fatalf("edit detail must not show a shell command:\n%s", joined)
	}
	// Removed lines are red and added lines are green, sign included.
	for _, row := range rows {
		text := row.text()
		if strings.HasPrefix(text, "-") && row.segments[0].attr != AttrBold|AttrRed {
			t.Fatalf("removed line attr = %v, want bold red: %q", row.segments[0].attr, text)
		}
		if strings.HasPrefix(text, "+") && row.segments[0].attr != AttrBold|AttrGreen {
			t.Fatalf("added line attr = %v, want bold green: %q", row.segments[0].attr, text)
		}
	}

	e.Kind = "create"
	e.Mode = 0o600
	e.ExpectedSHA256 = ""
	joined = ""
	for _, row := range buildDetailRows(e, false, fixedNow(), 78, 1) {
		joined += row.text() + "\n"
	}
	for _, want := range []string{"ファイルの新規作成 (create):", "mode: 0600", "上書きしません"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("create detail missing %q:\n%s", want, joined)
		}
	}

	e.Kind = "fetch"
	e.Content = ""
	joined = ""
	for _, row := range buildDetailRows(e, false, fixedNow(), 78, 1) {
		joined += row.text() + "\n"
	}
	for _, want := range []string{"ファイルの読み取り (fetch):", "path: /tmp/work/app.conf", "エージェントへ送ります"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("fetch detail missing %q:\n%s", want, joined)
		}
	}
}

func TestPendingTabBlinkOnNewArrival(t *testing.T) {
	now := fixedNow()
	ctrl := &fakeController{}
	m := NewModel(ctrl, func() time.Time { return now })
	m.Refresh()

	// On the pending tab, an arrival is visible in place and does not blink.
	ctrl.mu.Lock()
	ctrl.pending = []approval.Entry{testEntry("p1")}
	ctrl.mu.Unlock()
	m.Refresh()
	if m.pendingNoticeLit(now) {
		t.Fatal("pending tab must not blink while it is open")
	}

	// Watch from the running tab: a new request starts the blink.
	m.HandleKey(Key{Kind: KeyTab})
	if m.active != TabRunning {
		t.Fatalf("active = %v, want running", m.active)
	}
	ctrl.mu.Lock()
	ctrl.pending = append(ctrl.pending, testEntry("p2"))
	ctrl.mu.Unlock()
	m.Refresh()
	if !m.pendingNoticeLit(now) {
		t.Fatal("new pending request did not start the blink")
	}
	l := layoutFor(80, 24)
	pendingRange, _ := m.tabRanges()
	s := m.Render(80, 24)
	if row := screenRow(s, l.tabY); !strings.Contains(row, "[待ち (2)]") {
		t.Fatalf("tab row = %q", row)
	}
	if attr := s.cells[l.tabY*s.W+pendingRange[0]].Attr; attr&AttrYellow == 0 {
		t.Fatalf("lit pending tab attr = %v, want attention color", attr)
	}

	// The attention color alternates off and on with the blink period.
	now = now.Add(pendingNoticeHalfPeriod)
	if m.pendingNoticeLit(now) {
		t.Fatal("pending tab stayed lit past half period")
	}
	s = m.Render(80, 24)
	if attr := s.cells[l.tabY*s.W+pendingRange[0]].Attr; attr&AttrYellow != 0 {
		t.Fatalf("unlit pending tab attr = %v, want no attention color", attr)
	}
	now = now.Add(pendingNoticeHalfPeriod)
	if !m.pendingNoticeLit(now) {
		t.Fatal("pending tab did not relight after full period")
	}

	// Opening the pending tab stops the blink, and stays stopped while open.
	m.HandleKey(Key{Kind: KeyTab})
	if m.active != TabPending || m.pendingNotice {
		t.Fatalf("opening pending tab: active=%v notice=%v", m.active, m.pendingNotice)
	}
	ctrl.mu.Lock()
	ctrl.pending = append(ctrl.pending, testEntry("p3"))
	ctrl.mu.Unlock()
	now = now.Add(time.Second)
	m.Refresh()
	s = m.Render(80, 24)
	pendingRange, _ = m.tabRanges()
	if attr := s.cells[l.tabY*s.W+pendingRange[0]].Attr; attr&AttrYellow != 0 {
		t.Fatalf("pending tab while open attr = %v, want no attention color", attr)
	}

	// Returning to running and receiving another request starts it again.
	m.HandleKey(Key{Kind: KeyTab})
	ctrl.mu.Lock()
	ctrl.pending = append(ctrl.pending, testEntry("p4"))
	ctrl.mu.Unlock()
	m.Refresh()
	s = m.Render(80, 24)
	pendingRange, _ = m.tabRanges()
	if attr := s.cells[l.tabY*s.W+pendingRange[0]].Attr; attr&AttrYellow == 0 {
		t.Fatalf("second arrival pending tab attr = %v, want attention color", attr)
	}

	// With reduced motion the color stays without blinking.
	m.SetReducedMotion(true)
	for _, d := range []time.Duration{0, pendingNoticeHalfPeriod, 2 * pendingNoticeHalfPeriod} {
		now = now.Add(d)
		s = m.Render(80, 24)
		if attr := s.cells[l.tabY*s.W+pendingRange[0]].Attr; attr&AttrYellow == 0 {
			t.Fatalf("reduced-motion pending tab attr at +%v = %v, want attention color", d, attr)
		}
	}
}

func TestCompletionStatusAutoClears(t *testing.T) {
	now := fixedNow()
	ctrl := &fakeController{pending: []approval.Entry{
		testEntry("p1"), testEntry("p2"), testEntry("p3"), testEntry("p4"),
	}}
	m := NewModel(ctrl, func() time.Time { return now })
	m.Refresh()

	m.HandleKey(Key{Kind: KeyRune, Rune: 'y'})
	if m.status != "認可しました" {
		t.Fatalf("status = %q", m.status)
	}
	now = now.Add(statusTimeout - time.Second)
	m.Refresh()
	if m.status != "認可しました" {
		t.Fatalf("completion status cleared too early: %q", m.status)
	}

	// A second approval restarts the countdown from its own time.
	m.HandleKey(Key{Kind: KeyRune, Rune: 'y'})
	if m.status != "認可しました" {
		t.Fatalf("status after second allow = %q", m.status)
	}
	now = now.Add(2 * time.Second)
	m.Refresh()
	if m.status != "認可しました" {
		t.Fatalf("completion status cleared from the first action: %q", m.status)
	}
	now = now.Add(statusTimeout - 2*time.Second)
	m.Refresh()
	if m.status != "" {
		t.Fatalf("completion status did not clear: %q", m.status)
	}

	// Deny and question results use the same timeout.
	m.HandleKey(Key{Kind: KeyRune, Rune: 'n'})
	if m.status != "拒否しました" {
		t.Fatalf("status after deny = %q", m.status)
	}
	now = now.Add(statusTimeout)
	m.Refresh()
	if m.status != "" {
		t.Fatalf("deny status did not clear: %q", m.status)
	}

	m.HandleKey(Key{Kind: KeyRune, Rune: 'q'})
	m.HandleKey(Key{Kind: KeyRune, Rune: '質'})
	m.HandleKey(Key{Kind: KeyEnter})
	if m.status != "質問を送りました" {
		t.Fatalf("status after question = %q", m.status)
	}
	now = now.Add(statusTimeout)
	m.Refresh()
	if m.status != "" {
		t.Fatalf("question status did not clear: %q", m.status)
	}

	// Errors stay visible until the next action replaces them.
	ctrl.pending = append(ctrl.pending, testEntry("p5"))
	m.Refresh()
	ctrl.decideErr = errors.New("queue error")
	m.HandleKey(Key{Kind: KeyRune, Rune: 'y'})
	if !strings.Contains(m.status, "認可できませんでした") {
		t.Fatalf("error status = %q", m.status)
	}
	now = now.Add(10 * time.Second)
	m.Refresh()
	if !strings.Contains(m.status, "認可できませんでした") {
		t.Fatalf("error status must not auto-clear: %q", m.status)
	}
}

func TestReducedMotionRequested(t *testing.T) {
	for _, v := range []string{"1", "true", "YES", "on"} {
		t.Setenv("PURRMIT_REDUCED_MOTION", v)
		if !reducedMotionRequested() {
			t.Fatalf("reducedMotionRequested() = false for %q", v)
		}
	}
	for _, v := range []string{"", "0", "false"} {
		t.Setenv("PURRMIT_REDUCED_MOTION", v)
		if reducedMotionRequested() {
			t.Fatalf("reducedMotionRequested() = true for %q", v)
		}
	}
}
