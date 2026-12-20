package console

import "fmt"

// Mouse support for the approval console.
//
// Tabs and list rows act on press, like other list UIs. The buttons in
// the bottom line act on release, and only when the press and the
// release are on the same button while the same item is displayed, so
// a stray press, a drag off the button, or an item that expired in the
// meantime cannot turn into an approval of something else. The wheel
// moves the selection over the list and scrolls the detail elsewhere.

type mouseAction int

const (
	mouseActionNone mouseAction = iota
	mouseActionApprove
	mouseActionDeny
	mouseActionReason
	mouseActionQuestion
	mouseActionInterrupt
	mouseActionKill
	mouseActionExit
	mouseActionHelp
	mouseActionConfirmYes
	mouseActionConfirmNo
	mouseActionInputConfirm
	mouseActionInputCancel
)

type mouseButton struct {
	label  string
	action mouseAction
}

type hoverKind int

const (
	hoverNone hoverKind = iota
	hoverButton
	hoverTab
	hoverRow
)

// hoverTarget is what the pointer rests on. It is only for the underline
// in the screen: hovering never changes the selection, the mode or a
// decision.
type hoverTarget struct {
	kind   hoverKind
	action mouseAction
	mode   mode
	tab    Tab
	id     string
}

func (m *Model) hoverOnButton(action mouseAction) bool {
	return m.hover.kind == hoverButton && m.hover.mode == m.mode && m.hover.action == action
}

func (m *Model) hoverOnTab(tab Tab) bool {
	return m.hover.kind == hoverTab && m.hover.mode == m.mode && m.hover.tab == tab
}

func (m *Model) hoverOnRow(id string) bool {
	return m.hover.kind == hoverRow && m.hover.mode == m.mode && m.hover.tab == m.active && m.hover.id == id
}

// buttons returns the clickable buttons shown in the bottom line for the
// current mode and tab. The labels keep the key that does the same
// thing, so the keyboard operation stays discoverable.
func (m *Model) buttons() []mouseButton {
	switch m.mode {
	case modeInputReason, modeInputQuestion:
		return []mouseButton{
			{"[Enter 確定]", mouseActionInputConfirm},
			{"[Esc 取り消し]", mouseActionInputCancel},
		}
	case modeConfirmKill:
		return []mouseButton{
			{"[y 実行]", mouseActionConfirmYes},
			{"[n 取り消し]", mouseActionConfirmNo},
		}
	case modeConfirmExit:
		return []mouseButton{
			{"[y 終了]", mouseActionConfirmYes},
			{"[n 取り消し]", mouseActionConfirmNo},
		}
	case modeHelp:
		return nil
	}
	if m.active == TabRunning {
		return []mouseButton{
			{"[^C 中断]", mouseActionInterrupt},
			{"[K 強制終了]", mouseActionKill},
			{"[? ヘルプ]", mouseActionHelp},
			{"[Esc 終了]", mouseActionExit},
		}
	}
	return []mouseButton{
		{"[y 認可]", mouseActionApprove},
		{"[n 拒否]", mouseActionDeny},
		{"[r 理由]", mouseActionReason},
		{"[q 質問]", mouseActionQuestion},
		{"[? ヘルプ]", mouseActionHelp},
		{"[Esc 終了]", mouseActionExit},
	}
}

// buttonHint is the non-clickable text after the buttons.
func (m *Model) buttonHint() string {
	switch m.mode {
	case modeInputReason, modeInputQuestion:
		if m.status != "" {
			return Sanitize(m.status)
		}
		return "Backspace で削除"
	case modeConfirmKill, modeConfirmExit, modeHelp:
		return ""
	}
	return "ホイール スクロール"
}

// buttonRanges lays the buttons out from x=1 with one space between
// them, matching drawHelpLine. It returns each button's [start, end)
// columns and the column just past the last button.
func (m *Model) buttonRanges() ([][2]int, int) {
	buttons := m.buttons()
	ranges := make([][2]int, len(buttons))
	x := 1
	for i, b := range buttons {
		w := StringWidth(b.label)
		ranges[i] = [2]int{x, x + w}
		x += w + 1
	}
	return ranges, x
}

func (m *Model) buttonAt(x, y int, l layout) (mouseAction, bool) {
	if y != l.helpY {
		return mouseActionNone, false
	}
	ranges, _ := m.buttonRanges()
	for i, r := range ranges {
		if x >= r[0] && x < r[1] {
			return m.buttons()[i].action, true
		}
	}
	return mouseActionNone, false
}

// tabRanges returns the [start, end) columns of the two tab labels,
// matching drawHeader.
func (m *Model) tabRanges() (pending, running [2]int) {
	pw := StringWidth(fmt.Sprintf("[待ち (%d)]", len(m.pending)))
	rw := StringWidth(fmt.Sprintf("[実行中 (%d)]", len(m.running)))
	pending = [2]int{1, 1 + pw}
	running = [2]int{pending[1] + 1, pending[1] + 1 + rw}
	return pending, running
}

// listStart is the index of the first list row shown, matching drawList.
func (m *Model) listStart(l layout) int {
	idx := m.selectedIndex(m.active)
	if idx < 0 {
		idx = 0
	}
	if idx >= l.listRows {
		return idx - l.listRows + 1
	}
	return 0
}

func (m *Model) handleMouse(ev MouseEvent) {
	// Modified clicks belong to the terminal (Shift+drag selects text,
	// Ctrl+wheel zooms in many terminals), so they are ignored. Middle
	// and right buttons do nothing.
	if ev.Modifiers != 0 {
		return
	}
	w, h := m.dims()
	if w < 80 || h < 24 {
		return
	}
	// Capture the displayed item before refreshing, as in HandleKey.
	displayedTab := m.active
	displayedID := m.selected[displayedTab]
	m.Refresh()
	l := layoutForTop(w, h, m.topRows())

	// Motion without a button and a drag both only move the hover
	// underline. A drag must not cancel the armed press or act on a
	// release, so it stops here.
	if ev.Motion || ev.Drag {
		m.hover = m.hoverAt(ev.X, ev.Y, l)
		return
	}

	switch ev.Button {
	case MouseWheelUp, MouseWheelDown:
		m.handleWheel(ev, l)
	case MouseLeft:
		if ev.Release {
			m.handleMouseRelease(ev, l)
		} else {
			m.handleMousePress(ev, l, displayedTab, displayedID)
		}
	case MouseNone:
		// Legacy release report: it does not say which button was
		// released, so treat it as the left button release.
		if ev.Release {
			m.handleMouseRelease(ev, l)
		}
	}
}

// hoverAt returns the hover target under the given cell, using the same
// geometry as the click targets.
func (m *Model) hoverAt(x, y int, l layout) hoverTarget {
	if action, ok := m.buttonAt(x, y, l); ok {
		return hoverTarget{kind: hoverButton, action: action, mode: m.mode}
	}
	if y == l.tabY {
		pending, running := m.tabRanges()
		switch {
		case x >= pending[0] && x < pending[1]:
			return hoverTarget{kind: hoverTab, mode: m.mode, tab: TabPending}
		case x >= running[0] && x < running[1]:
			return hoverTarget{kind: hoverTab, mode: m.mode, tab: TabRunning}
		}
	}
	if y >= l.listTop && y < l.listTop+l.listRows {
		list := m.entriesFor(m.active)
		i := m.listStart(l) + (y - l.listTop)
		if i >= 0 && i < len(list) {
			return hoverTarget{kind: hoverRow, mode: m.mode, tab: m.active, id: list[i].ID}
		}
	}
	return hoverTarget{}
}

func (m *Model) handleWheel(ev MouseEvent, l layout) {
	if m.mode != modeNormal {
		return
	}
	m.mousePress = nil
	delta := 1
	if ev.Button == MouseWheelUp {
		delta = -1
	}
	if ev.Y >= l.listTop && ev.Y < l.listTop+l.listRows {
		// Over the list the wheel moves the selection.
		idx := m.selectedIndex(m.active)
		list := m.entriesFor(m.active)
		next := idx + delta
		if idx >= 0 && next >= 0 && next < len(list) {
			m.selected[m.active] = list[next].ID
			m.clearStatus()
		}
		return
	}
	m.scrollSelected(delta * 3)
}

func (m *Model) handleMousePress(ev MouseEvent, l layout, displayedTab Tab, displayedID string) {
	m.mousePress = nil
	if m.mode == modeHelp {
		m.mode = modeNormal
		m.clearStatus()
		return
	}
	if action, ok := m.buttonAt(ev.X, ev.Y, l); ok {
		m.mousePress = &mousePress{
			action: action,
			mode:   m.mode,
			tab:    displayedTab,
			id:     displayedID,
			at:     m.now(),
		}
		return
	}
	if m.mode != modeNormal {
		return
	}
	if ev.Y == l.tabY {
		pending, running := m.tabRanges()
		switch {
		case ev.X >= pending[0] && ev.X < pending[1]:
			m.setActiveTab(TabPending)
			m.clearStatus()
		case ev.X >= running[0] && ev.X < running[1]:
			m.setActiveTab(TabRunning)
			m.clearStatus()
		}
		return
	}
	if ev.Y >= l.listTop && ev.Y < l.listTop+l.listRows {
		list := m.entriesFor(m.active)
		i := m.listStart(l) + (ev.Y - l.listTop)
		if i >= 0 && i < len(list) {
			m.selected[m.active] = list[i].ID
			m.clearStatus()
		}
	}
}

func (m *Model) handleMouseRelease(ev MouseEvent, l layout) {
	press := m.mousePress
	m.mousePress = nil
	if press == nil {
		return
	}
	if age := m.now().Sub(press.at); age < 0 || age > mousePressTimeout {
		return
	}
	action, ok := m.buttonAt(ev.X, ev.Y, l)
	if !ok || action != press.action {
		return
	}
	// The mode, tab and displayed item must be the ones that were
	// pressed. If the item expired or the selection moved while the
	// button was held, the click is dropped instead of retargeted.
	if m.mode != press.mode || m.active != press.tab || m.selected[press.tab] != press.id {
		return
	}
	m.runMouseAction(press)
}

func (m *Model) runMouseAction(press *mousePress) {
	switch press.action {
	case mouseActionApprove:
		m.handleNormalRune(press.tab, press.id, 'y')
	case mouseActionDeny:
		m.handleNormalRune(press.tab, press.id, 'n')
	case mouseActionReason:
		m.handleNormalRune(press.tab, press.id, 'r')
	case mouseActionQuestion:
		m.handleNormalRune(press.tab, press.id, 'q')
	case mouseActionKill:
		m.handleNormalRune(press.tab, press.id, 'K')
	case mouseActionInterrupt:
		m.interruptSelected(press.tab, press.id)
	case mouseActionExit:
		m.requestExit()
	case mouseActionHelp:
		m.mode = modeHelp
		m.clearStatus()
	case mouseActionConfirmYes:
		// Reuse the keyboard confirmation paths so the checks and
		// status messages stay identical.
		if m.mode == modeConfirmKill {
			m.handleConfirmKill(Key{Kind: KeyRune, Rune: 'y'})
		} else if m.mode == modeConfirmExit {
			m.handleConfirmExit(Key{Kind: KeyRune, Rune: 'y'})
		}
	case mouseActionConfirmNo:
		if m.mode == modeConfirmKill {
			m.handleConfirmKill(Key{Kind: KeyRune, Rune: 'n'})
		} else if m.mode == modeConfirmExit {
			m.handleConfirmExit(Key{Kind: KeyRune, Rune: 'n'})
		}
	case mouseActionInputConfirm:
		m.handleInputKey(Key{Kind: KeyEnter})
	case mouseActionInputCancel:
		m.handleInputKey(Key{Kind: KeyEsc})
	}
}
