package console

import (
	"strings"
	"testing"
	"time"

	"github.com/nananek/purrmit/internal/approval"
	"github.com/nananek/purrmit/internal/executor"
)

func mousePressKey(x, y int) Key {
	return Key{Kind: KeyMouse, Mouse: MouseEvent{X: x, Y: y, Button: MouseLeft}}
}

func mouseReleaseKey(x, y int) Key {
	return Key{Kind: KeyMouse, Mouse: MouseEvent{X: x, Y: y, Button: MouseLeft, Release: true}}
}

func mouseMotionKey(x, y int) Key {
	return Key{Kind: KeyMouse, Mouse: MouseEvent{X: x, Y: y, Button: MouseNone, Motion: true}}
}

func clickAt(m *Model, x, y int) {
	m.HandleKey(mousePressKey(x, y))
	m.HandleKey(mouseReleaseKey(x, y))
}

func buttonCenter(t *testing.T, m *Model, action mouseAction) (int, int) {
	t.Helper()
	ranges, _ := m.buttonRanges()
	for i, b := range m.buttons() {
		if b.action == action {
			l := layoutForTop(m.width, m.height, m.topRows())
			return (ranges[i][0] + ranges[i][1]) / 2, l.helpY
		}
	}
	t.Fatalf("button %v not shown (mode=%v tab=%v)", action, m.mode, m.active)
	return 0, 0
}

func clickButton(t *testing.T, m *Model, action mouseAction) {
	t.Helper()
	x, y := buttonCenter(t, m, action)
	clickAt(m, x, y)
}

func TestKeyParserMouse(t *testing.T) {
	var p KeyParser
	keys := p.Feed([]byte("\x1b[<0;10;5M\x1b[<0;10;5m\x1b[<64;3;4M\x1b[<65;3;4M"))
	if len(keys) != 4 {
		t.Fatalf("keys = %+v", keys)
	}
	if keys[0].Kind != KeyMouse || keys[0].Mouse.Button != MouseLeft || keys[0].Mouse.Release || keys[0].Mouse.X != 9 || keys[0].Mouse.Y != 4 {
		t.Fatalf("press = %+v", keys[0])
	}
	if !keys[1].Mouse.Release {
		t.Fatalf("release = %+v", keys[1])
	}
	if keys[2].Mouse.Button != MouseWheelUp || keys[3].Mouse.Button != MouseWheelDown {
		t.Fatalf("wheel = %+v %+v", keys[2], keys[3])
	}

	// SGR report split across chunks.
	if got := p.Feed([]byte("\x1b[<0;1")); len(got) != 0 {
		t.Fatalf("partial mouse report should wait: %+v", got)
	}
	got := p.Feed([]byte("2;3M"))
	if len(got) != 1 || got[0].Mouse.X != 11 || got[0].Mouse.Y != 2 {
		t.Fatalf("split mouse report = %+v", got)
	}

	// Modifiers are reported so the model can ignore modified clicks.
	got = p.Feed([]byte("\x1b[<16;1;1M"))
	if len(got) != 1 || got[0].Mouse.Modifiers != 16 {
		t.Fatalf("modified mouse report = %+v", got)
	}

	// Legacy X10 report. The coordinate bytes are value+32 and can
	// look like keys: x=89 is 'y', which must not approve anything.
	got = p.Feed([]byte{0x1b, '[', 'M', 32, 32 + 89, 32 + 5})
	if len(got) != 1 || got[0].Kind != KeyMouse || got[0].Mouse.X != 88 || got[0].Mouse.Y != 4 {
		t.Fatalf("legacy mouse report = %+v", got)
	}
	// Legacy release is button 3 without the drag bit.
	got = p.Feed([]byte{0x1b, '[', 'M', 32 + 3, 32 + 1, 32 + 1})
	if len(got) != 1 || !got[0].Mouse.Release || got[0].Mouse.Motion {
		t.Fatalf("legacy release = %+v", got)
	}
	// Legacy motion is button 3 plus the drag bit, which is not a release.
	got = p.Feed([]byte{0x1b, '[', 'M', 32 + 35, 32 + 5, 32 + 7})
	if len(got) != 1 || !got[0].Mouse.Motion || got[0].Mouse.Release ||
		got[0].Mouse.Button != MouseNone || got[0].Mouse.X != 4 || got[0].Mouse.Y != 6 {
		t.Fatalf("legacy motion = %+v", got)
	}
	// SGR motion (button 3 + drag bit, final M) is a move, not a release.
	got = p.Feed([]byte("\x1b[<35;5;7M"))
	if len(got) != 1 || got[0].Kind != KeyMouse || !got[0].Mouse.Motion || got[0].Mouse.Release ||
		got[0].Mouse.Drag || got[0].Mouse.Button != MouseNone || got[0].Mouse.X != 4 || got[0].Mouse.Y != 6 {
		t.Fatalf("SGR motion = %+v", got)
	}
	// A drag with the left button held is still a drag, not a motion.
	got = p.Feed([]byte("\x1b[<32;5;7M"))
	if len(got) != 1 || !got[0].Mouse.Drag || got[0].Mouse.Motion || got[0].Mouse.Release ||
		got[0].Mouse.Button != MouseLeft {
		t.Fatalf("SGR drag = %+v", got)
	}

	// Extended side buttons (128 and up) are not left clicks.
	got = p.Feed([]byte("\x1b[<128;3;23M\x1b[<129;3;23M"))
	if len(got) != 2 || got[0].Kind != KeyOther || got[1].Kind != KeyOther {
		t.Fatalf("side buttons = %+v", got)
	}

	// An incomplete CSI sequence flushed by the ESC timer is swallowed
	// whole, not replayed as ordinary keys.
	if got := p.Feed([]byte("\x1b[<0;10")); len(got) != 0 {
		t.Fatalf("incomplete CSI should wait: %+v", got)
	}
	got = p.FlushEsc()
	if len(got) != 1 || got[0].Kind != KeyOther {
		t.Fatalf("flushed incomplete CSI = %+v", got)
	}
}

func TestModelMouseTabsAndList(t *testing.T) {
	ctrl := &fakeController{
		pending: []approval.Entry{testEntry("p1"), testEntry("p2"), testEntry("p3")},
		running: []approval.Entry{sshEntry("r1"), sshEntry("r2")},
	}
	m := NewModel(ctrl, fixedNow)
	m.Refresh()
	m.Render(80, 24)

	// Click the third list row (list starts at y=1 without connection info).
	clickAt(m, 5, 3)
	if m.selected[TabPending] != "p3" {
		t.Fatalf("selected after list click = %q", m.selected[TabPending])
	}
	// Clicking an empty row below the entries changes nothing.
	clickAt(m, 5, 5)
	if m.selected[TabPending] != "p3" {
		t.Fatalf("selected after empty row click = %q", m.selected[TabPending])
	}

	// Click the running tab, then a running row.
	_, runningRange := m.tabRanges()
	clickAt(m, runningRange[0]+1, 0)
	if m.active != TabRunning {
		t.Fatal("running tab click did not switch")
	}
	clickAt(m, 5, 2)
	if m.selected[TabRunning] != "r2" {
		t.Fatalf("selected running = %q", m.selected[TabRunning])
	}
	pendingRange, _ := m.tabRanges()
	clickAt(m, pendingRange[0]+1, 0)
	if m.active != TabPending || m.selected[TabPending] != "p3" {
		t.Fatalf("back on pending: tab=%v selected=%q", m.active, m.selected[TabPending])
	}

	// Right and middle clicks and modified clicks do nothing.
	m.HandleKey(Key{Kind: KeyMouse, Mouse: MouseEvent{X: 5, Y: 1, Button: MouseRight}})
	m.HandleKey(Key{Kind: KeyMouse, Mouse: MouseEvent{X: 5, Y: 1, Button: MouseMiddle}})
	m.HandleKey(Key{Kind: KeyMouse, Mouse: MouseEvent{X: 5, Y: 1, Button: MouseLeft, Modifiers: 4}})
	if m.selected[TabPending] != "p3" {
		t.Fatalf("non-left click changed selection to %q", m.selected[TabPending])
	}
}

func TestModelMouseWheel(t *testing.T) {
	ctrl := &fakeController{pending: []approval.Entry{testEntry("p1"), testEntry("p2"), testEntry("p3")}}
	ctrl.pending[0].Command = strings.Repeat("echo long\n", 40)
	m := NewModel(ctrl, fixedNow)
	m.Refresh()
	m.Render(80, 24)

	wheel := func(button MouseButton, x, y int) {
		m.HandleKey(Key{Kind: KeyMouse, Mouse: MouseEvent{X: x, Y: y, Button: button}})
	}
	// Over the list, the wheel moves the selection.
	wheel(MouseWheelDown, 5, 1)
	if m.selected[TabPending] != "p2" {
		t.Fatalf("wheel down over list selected %q", m.selected[TabPending])
	}
	wheel(MouseWheelUp, 5, 1)
	if m.selected[TabPending] != "p1" {
		t.Fatalf("wheel up over list selected %q", m.selected[TabPending])
	}
	// Over the detail, the wheel scrolls it.
	key := m.scrollKey(TabPending, "p1")
	wheel(MouseWheelDown, 40, 15)
	if m.scroll[key] != 3 {
		t.Fatalf("detail scroll after wheel = %d", m.scroll[key])
	}
	wheel(MouseWheelUp, 40, 15)
	if m.scroll[key] != 0 {
		t.Fatalf("detail scroll after wheel up = %d", m.scroll[key])
	}
}

func TestModelMouseButtons(t *testing.T) {
	ctrl := &fakeController{
		pending: []approval.Entry{testEntry("p1"), testEntry("p2"), testEntry("p3")},
		running: []approval.Entry{sshEntry("r1")},
	}
	m := NewModel(ctrl, fixedNow)
	m.Refresh()
	s := m.Render(80, 24)
	if !strings.Contains(screenRow(s, 22), "[y 認可]") {
		t.Fatalf("button line = %q", screenRow(s, 22))
	}

	// A release without a press does nothing.
	x, y := buttonCenter(t, m, mouseActionApprove)
	m.HandleKey(mouseReleaseKey(x, y))
	if len(ctrl.decisions) != 0 {
		t.Fatal("release without press decided")
	}
	// Pressing and releasing off the button does nothing.
	m.HandleKey(mousePressKey(x, y))
	m.HandleKey(mouseReleaseKey(x, y-2))
	if len(ctrl.decisions) != 0 {
		t.Fatal("drag off button decided")
	}
	// Pressing one button and releasing on another does nothing.
	nx, ny := buttonCenter(t, m, mouseActionDeny)
	m.HandleKey(mousePressKey(x, y))
	m.HandleKey(mouseReleaseKey(nx, ny))
	if len(ctrl.decisions) != 0 {
		t.Fatal("press/release on different buttons decided")
	}
	// A plain click approves the displayed request.
	clickButton(t, m, mouseActionApprove)
	if len(ctrl.decisions) != 1 || ctrl.decisions[0] != (decisionCall{id: "p1", d: approval.DecisionAllow}) {
		t.Fatalf("decisions = %+v", ctrl.decisions)
	}

	// Question button opens input, then Enter confirms it.
	clickButton(t, m, mouseActionQuestion)
	if m.mode != modeInputQuestion {
		t.Fatalf("mode = %v", m.mode)
	}
	for _, r := range "なぜ？" {
		m.HandleKey(Key{Kind: KeyRune, Rune: r})
	}
	clickButton(t, m, mouseActionInputConfirm)
	if len(ctrl.decisions) != 2 || ctrl.decisions[1] != (decisionCall{id: "p2", d: approval.DecisionQuestion, text: "なぜ？"}) {
		t.Fatalf("decisions = %+v", ctrl.decisions)
	}

	// Question button, then cancel with the Esc button.
	clickButton(t, m, mouseActionQuestion)
	if m.mode != modeInputQuestion {
		t.Fatalf("mode = %v", m.mode)
	}
	clickButton(t, m, mouseActionInputCancel)
	if m.mode != modeNormal || len(ctrl.decisions) != 2 {
		t.Fatalf("cancel: mode=%v decisions=%d", m.mode, len(ctrl.decisions))
	}

	// Deny button.
	clickButton(t, m, mouseActionDeny)
	if len(ctrl.decisions) != 3 || ctrl.decisions[2] != (decisionCall{id: "p3", d: approval.DecisionDeny}) {
		t.Fatalf("decisions = %+v", ctrl.decisions)
	}

	// Running tab: interrupt button, then kill with confirmation.
	_, runningRange := m.tabRanges()
	clickAt(m, runningRange[0]+1, 0)
	clickButton(t, m, mouseActionInterrupt)
	if len(ctrl.interrupts) != 1 || ctrl.interrupts[0] != (interruptCall{id: "r1", sig: approval.SignalINT}) {
		t.Fatalf("interrupts = %+v", ctrl.interrupts)
	}
	clickButton(t, m, mouseActionKill)
	if m.mode != modeConfirmKill || len(ctrl.interrupts) != 1 {
		t.Fatal("kill button must show confirmation first")
	}
	clickButton(t, m, mouseActionConfirmNo)
	if m.mode != modeNormal || len(ctrl.interrupts) != 1 {
		t.Fatal("confirm-no must cancel kill")
	}
	clickButton(t, m, mouseActionKill)
	clickButton(t, m, mouseActionConfirmYes)
	if len(ctrl.interrupts) != 2 || ctrl.interrupts[1] != (interruptCall{id: "r1", sig: approval.SignalKILL}) {
		t.Fatalf("interrupts = %+v", ctrl.interrupts)
	}

	// Exit button asks for confirmation while work remains.
	clickButton(t, m, mouseActionExit)
	if m.Quit() || m.mode != modeConfirmExit {
		t.Fatalf("quit=%v mode=%v", m.Quit(), m.mode)
	}
	clickButton(t, m, mouseActionConfirmYes)
	if !m.Quit() {
		t.Fatal("confirm-yes on exit should quit")
	}
}

func TestModelMouseDoesNotRetarget(t *testing.T) {
	ctrl := &fakeController{pending: []approval.Entry{testEntry("p1"), testEntry("p2")}}
	m := NewModel(ctrl, fixedNow)
	m.Refresh()
	m.Render(80, 24)

	// Press approve for p1, then p1 disappears before the release.
	// The click must be dropped, not applied to p2.
	x, y := buttonCenter(t, m, mouseActionApprove)
	m.HandleKey(mousePressKey(x, y))
	ctrl.mu.Lock()
	ctrl.pending = []approval.Entry{testEntry("p2")}
	ctrl.mu.Unlock()
	m.HandleKey(mouseReleaseKey(x, y))
	if len(ctrl.decisions) != 0 {
		t.Fatalf("click retargeted to another request: %+v", ctrl.decisions)
	}

	// A keyboard action between press and release cancels the click.
	ctrl.pending = []approval.Entry{testEntry("p2"), testEntry("p3")}
	m.Refresh()
	m.selected[TabPending] = "p2"
	m.HandleKey(mousePressKey(x, y))
	m.HandleKey(Key{Kind: KeyDown})
	m.HandleKey(mouseReleaseKey(x, y))
	if len(ctrl.decisions) != 0 {
		t.Fatalf("click after keyboard action decided: %+v", ctrl.decisions)
	}

	// A press whose release was never reported (released outside the
	// terminal) must not pair with a much later release.
	now := fixedNow()
	ctrl2 := &fakeController{pending: []approval.Entry{testEntry("p1")}}
	m2 := NewModel(ctrl2, func() time.Time { return now })
	m2.Refresh()
	m2.Render(80, 24)
	x2, y2 := buttonCenter(t, m2, mouseActionApprove)
	m2.HandleKey(mousePressKey(x2, y2))
	now = now.Add(mousePressTimeout + time.Second)
	m2.HandleKey(mouseReleaseKey(x2, y2))
	if len(ctrl2.decisions) != 0 {
		t.Fatalf("stale press decided: %+v", ctrl2.decisions)
	}
}

func TestModelMouseHelp(t *testing.T) {
	ctrl := &fakeController{pending: []approval.Entry{testEntry("p1")}}
	m := NewModel(ctrl, fixedNow)
	m.Refresh()
	m.Render(80, 24)
	clickButton(t, m, mouseActionHelp)
	if m.mode != modeHelp {
		t.Fatalf("mode = %v", m.mode)
	}
	// A click closes help; its release must not fall through to the
	// approve button underneath (the first button at the bottom).
	m.HandleKey(mousePressKey(3, 22))
	if m.mode != modeNormal {
		t.Fatalf("click did not close help: mode=%v", m.mode)
	}
	m.HandleKey(mouseReleaseKey(3, 22))
	if len(ctrl.decisions) != 0 {
		t.Fatal("help-closing click decided")
	}
	// The wheel does not close help.
	m.HandleKey(Key{Kind: KeyRune, Rune: '?'})
	m.HandleKey(Key{Kind: KeyMouse, Mouse: MouseEvent{X: 40, Y: 10, Button: MouseWheelDown}})
	if m.mode != modeHelp {
		t.Fatal("wheel closed help")
	}
}

func TestFormatOutputRowsSanitizes(t *testing.T) {
	events := []executor.OutputEvent{
		{Stream: executor.StreamStdout, Data: []byte("hello\nwor")},
		{Stream: executor.StreamStderr, Data: []byte("warn: \x1b]52;c;aGVsbG8=\x07\x1b]8;;https://example.invalid\x1b\\link\x1b]8;;\x1b\\\n")},
		{Stream: executor.StreamStdout, Data: []byte("ld\n\x1b[31mred\x1b[0m \x1bPz\x1b\\ \x1b_Gi=1\x1b\\ done")},
	}
	rows := formatOutputRows(events, 78)
	var texts []string
	for _, row := range rows {
		texts = append(texts, row.text())
		if len(row.segments) != 2 || row.segments[0].attr != AttrNormal || row.segments[1].attr != AttrBold {
			t.Fatalf("output row segments = %+v, want plain prefix and bold body", row.segments)
		}
	}
	joined := strings.Join(texts, "\n")
	for _, want := range []string{"out | hello", "out | wor", "err | warn:", `\x1b]52;c;`, `\x07`, `\x1b]8;;`, "out | ld", `\x1b[31mred`, `\x1bPz`, `\x1b_Gi=1`} {
		if !strings.Contains(joined, want) {
			t.Fatalf("output rows missing %q:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "\x1b") || strings.Contains(joined, "\x07") {
		t.Fatalf("raw control sequence in output rows:\n%q", joined)
	}

	if rows := formatOutputRows(nil, 78); len(rows) != 1 || !strings.Contains(rows[0].text(), "まだ出力はありません") {
		t.Fatalf("empty output rows = %v", rows)
	}
}

func TestScreenPutSanitizesOSC(t *testing.T) {
	s := NewScreen(80, 24)
	s.Put(0, 0, "a\x1b]52;c;aGVsbG8=\x07b\x1b[2Jc", AttrNormal, 80)
	ansi := s.ANSI()
	// The only ESC bytes allowed are the frame's own cursor/attribute
	// sequences; the OSC and CSI from the text must be visible escapes.
	if strings.Contains(ansi, "\x1b]52") || strings.Contains(ansi, "\x07") {
		t.Fatalf("OSC leaked into frame: %q", ansi)
	}
	if !strings.Contains(s.Row(0), `\x1b]52;c;aGVsbG8=\x07`) {
		t.Fatalf("row = %q", s.Row(0))
	}
}

func TestModelRunningOutputFollows(t *testing.T) {
	entry := sshEntry("r1")
	entry.Output = []executor.OutputEvent{
		{Stream: executor.StreamStdout, Data: []byte(strings.Repeat("line\n", 30) + "latest-1\n")},
	}
	ctrl := &fakeController{running: []approval.Entry{entry}}
	m := NewModel(ctrl, fixedNow)
	m.active = TabRunning
	m.Refresh()
	s := m.Render(80, 24)
	if !strings.Contains(screenText(s), "latest-1") {
		t.Fatalf("latest output not shown:\n%s", screenText(s))
	}
	if !strings.Contains(screenText(s), "出力に追従中") {
		t.Fatalf("follow indicator missing:\n%s", screenText(s))
	}

	// Scrolling up stops following; new output does not move the view.
	m.HandleKey(Key{Kind: KeyPgUp})
	ctrl.mu.Lock()
	ctrl.running[0].Output = append(ctrl.running[0].Output,
		executor.OutputEvent{Stream: executor.StreamStderr, Data: []byte("latest-2\n")})
	ctrl.mu.Unlock()
	s = m.Render(80, 24)
	if strings.Contains(screenText(s), "latest-2") {
		t.Fatalf("view followed output after scrolling up:\n%s", screenText(s))
	}

	// Scrolling back to the bottom resumes following.
	m.HandleKey(Key{Kind: KeyPgDn})
	m.HandleKey(Key{Kind: KeyPgDn})
	s = m.Render(80, 24)
	if !strings.Contains(screenText(s), "latest-2") {
		t.Fatalf("latest output not shown after returning to bottom:\n%s", screenText(s))
	}
}

func TestModelMouseHover(t *testing.T) {
	ctrl := &fakeController{
		pending: []approval.Entry{testEntry("p1"), testEntry("p2")},
		running: []approval.Entry{sshEntry("r1")},
	}
	m := NewModel(ctrl, fixedNow)
	m.Refresh()
	m.Render(80, 24)
	l := layoutFor(80, 24)

	// Hovering a button adds bold and underline, not reverse.
	x, y := buttonCenter(t, m, mouseActionApprove)
	ranges, _ := m.buttonRanges()
	approve := -1
	for i, b := range m.buttons() {
		if b.action == mouseActionApprove {
			approve = i
		}
	}
	if approve < 0 || y != l.helpY {
		t.Fatalf("approve button = %d at y=%d, want y=%d", approve, y, l.helpY)
	}
	m.HandleKey(mouseMotionKey(x, y))
	s := m.Render(80, 24)
	attr := s.cells[l.helpY*s.W+ranges[approve][0]].Attr
	if attr&AttrUnderline == 0 || attr&AttrBold == 0 {
		t.Fatalf("hovered button attr = %v, want bold and underline", attr)
	}
	if attr&AttrReverse != 0 {
		t.Fatalf("hover must not reverse the button: %v", attr)
	}
	if len(ctrl.decisions) != 0 || len(ctrl.interrupts) != 0 || m.mode != modeNormal ||
		m.selected[TabPending] != "p1" || m.mousePress != nil {
		t.Fatalf("hover changed state: decisions=%d interrupts=%d mode=%v selected=%q press=%v",
			len(ctrl.decisions), len(ctrl.interrupts), m.mode, m.selected[TabPending], m.mousePress)
	}

	// A modified motion is ignored and leaves the hover where it was.
	m.HandleKey(Key{Kind: KeyMouse, Mouse: MouseEvent{X: 5, Y: l.listTop, Button: MouseNone, Motion: true, Modifiers: 4}})
	s = m.Render(80, 24)
	if attr := s.cells[l.helpY*s.W+ranges[approve][0]].Attr; attr&AttrUnderline == 0 {
		t.Fatalf("modified motion cleared hover: %v", attr)
	}
	if attr := s.cells[l.listTop*s.W+1].Attr; attr&AttrUnderline != 0 {
		t.Fatalf("modified motion hovered a list row: %v", attr)
	}

	// Moving away clears the underline.
	m.HandleKey(mouseMotionKey(40, l.contentTop+1))
	s = m.Render(80, 24)
	if attr := s.cells[l.helpY*s.W+ranges[approve][0]].Attr; attr&AttrUnderline != 0 {
		t.Fatalf("button still underlined after moving away: %v", attr)
	}

	// Pressing the hovered button still reverses, and dragging off
	// cancels the click as before while moving the hover.
	m.HandleKey(mouseMotionKey(x, y))
	m.HandleKey(mousePressKey(x, y))
	s = m.Render(80, 24)
	if attr := s.cells[l.helpY*s.W+ranges[approve][0]].Attr; attr&AttrReverse == 0 {
		t.Fatalf("pressed button is not reverse: %v", attr)
	}
	m.HandleKey(Key{Kind: KeyMouse, Mouse: MouseEvent{X: 40, Y: l.contentTop + 1, Button: MouseLeft, Drag: true}})
	s = m.Render(80, 24)
	// The held button stays reverse, as before, but the hover underline
	// follows the pointer off it.
	if attr := s.cells[l.helpY*s.W+ranges[approve][0]].Attr; attr&AttrUnderline != 0 || attr&AttrReverse == 0 {
		t.Fatalf("drag hover attr = %v, want reverse without underline", attr)
	}
	m.HandleKey(mouseReleaseKey(40, l.contentTop+1))
	if len(ctrl.decisions) != 0 || m.mousePress != nil {
		t.Fatalf("drag off button decided: decisions=%+v press=%v", ctrl.decisions, m.mousePress)
	}

	// Hovering a tab underlines it without changing the active tab.
	pendingRange, runningRange := m.tabRanges()
	m.HandleKey(mouseMotionKey(runningRange[0]+1, l.tabY))
	s = m.Render(80, 24)
	runningAttr := s.cells[l.tabY*s.W+runningRange[0]].Attr
	if runningAttr&AttrUnderline == 0 || runningAttr&AttrReverse != 0 {
		t.Fatalf("hovered running tab attr = %v, want underline without reverse", runningAttr)
	}
	if attr := s.cells[l.tabY*s.W+pendingRange[0]].Attr; attr&AttrUnderline != 0 || attr&AttrReverse == 0 {
		t.Fatalf("active pending tab attr changed: %v", attr)
	}
	if m.active != TabPending {
		t.Fatalf("hover changed the active tab to %v", m.active)
	}
	m.HandleKey(mouseMotionKey(40, l.contentTop+1))
	s = m.Render(80, 24)
	if attr := s.cells[l.tabY*s.W+runningRange[0]].Attr; attr&AttrUnderline != 0 {
		t.Fatalf("tab still underlined after moving away: %v", attr)
	}

	// Hovering an unselected row underlines its text without selecting it.
	rowY := l.listTop + 1
	m.HandleKey(mouseMotionKey(5, rowY))
	s = m.Render(80, 24)
	rowAttr := s.cells[rowY*s.W+1].Attr
	if rowAttr&AttrUnderline == 0 || rowAttr&AttrReverse != 0 {
		t.Fatalf("hovered row attr = %v, want underline without reverse", rowAttr)
	}
	if attr := s.cells[l.listTop*s.W+1].Attr; attr&AttrReverse == 0 || attr&AttrUnderline != 0 {
		t.Fatalf("selected row attr = %v, want reverse without underline", attr)
	}
	if m.selected[TabPending] != "p1" {
		t.Fatalf("hover changed selection to %q", m.selected[TabPending])
	}

	// Hovering the selected row keeps reverse and adds underline.
	m.HandleKey(mouseMotionKey(5, l.listTop))
	s = m.Render(80, 24)
	if attr := s.cells[l.listTop*s.W+1].Attr; attr&AttrReverse == 0 || attr&AttrUnderline == 0 {
		t.Fatalf("hovered selected row attr = %v, want reverse and underline", attr)
	}
	if m.selected[TabPending] != "p1" {
		t.Fatalf("hover on selected row changed selection to %q", m.selected[TabPending])
	}
	m.HandleKey(mouseMotionKey(40, l.contentTop+1))
	s = m.Render(80, 24)
	if attr := s.cells[l.listTop*s.W+1].Attr; attr&AttrUnderline != 0 || attr&AttrReverse == 0 {
		t.Fatalf("selected row attr after moving away = %v, want reverse only", attr)
	}
	if len(ctrl.decisions) != 0 || len(ctrl.interrupts) != 0 || m.mode != modeNormal || m.mousePress != nil {
		t.Fatalf("hover changed state: decisions=%d interrupts=%d mode=%v press=%v",
			len(ctrl.decisions), len(ctrl.interrupts), m.mode, m.mousePress)
	}
}

func TestScreenUnderlineANSI(t *testing.T) {
	s := NewScreen(4, 1)
	s.Put(0, 0, "x", AttrBold|AttrUnderline, 4)
	if !strings.Contains(s.ANSI(), "\x1b[4m") {
		t.Fatalf("underline ANSI missing: %q", s.ANSI())
	}
}
