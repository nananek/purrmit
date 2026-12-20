package console

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/nananek/purrmit/internal/approval"
	"github.com/nananek/purrmit/internal/executor"
	"github.com/nananek/purrmit/internal/protocol"
)

type Controller interface {
	Pending() []approval.Entry
	Running() []approval.Entry
	Decide(id string, decision approval.Decision, text string) error
	Interrupt(id string, sig approval.Signal) error
}

type Tab int

const (
	TabPending Tab = iota
	TabRunning
)

type KeyKind int

const (
	KeyOther KeyKind = iota
	KeyRune
	KeyTab
	KeyUp
	KeyDown
	KeyPgUp
	KeyPgDn
	KeyEsc
	KeyEnter
	KeyBackspace
	KeyCtrlC
	KeyMouse
)

type MouseButton int

const (
	MouseNone MouseButton = iota
	MouseLeft
	MouseMiddle
	MouseRight
	MouseWheelUp
	MouseWheelDown
	MouseWheelLeft
	MouseWheelRight
)

// MouseEvent is one mouse report in 0-based cell coordinates.
type MouseEvent struct {
	X, Y    int
	Button  MouseButton
	Release bool
	Drag    bool
	// Motion is a pointer move without a button held (any-event tracking).
	// It only moves the hover underline and never decides or selects.
	Motion    bool
	Modifiers int
}

type Key struct {
	Kind  KeyKind
	Rune  rune
	Mouse MouseEvent
}

type mode int

const (
	modeNormal mode = iota
	modeInputReason
	modeInputQuestion
	modeConfirmKill
	modeConfirmExit
	modeHelp
)

type ConnectionInfo struct {
	ExecutionHost string
	SSHHostname   string
	SSHUser       string
	SSHPort       int
	LocalCwd      string
	HomeDir       string
}

func (c ConnectionInfo) hasInfo() bool {
	return c.ExecutionHost != "" || (c.SSHHostname != "" && c.SSHPort > 0)
}

func (c ConnectionInfo) sshTarget() string {
	if c.SSHUser != "" {
		return c.SSHUser + "@" + c.SSHHostname
	}
	return c.SSHHostname
}

func (c ConnectionInfo) sshCommand() string {
	return fmt.Sprintf("ssh -T -p %d %s hello", c.SSHPort, c.sshTarget())
}

func abbreviateHome(path, home string) string {
	if path == "" || home == "" {
		return path
	}
	cleanPath := filepath.Clean(path)
	cleanHome := filepath.Clean(home)
	if cleanPath == cleanHome {
		return "~"
	}
	prefix := cleanHome + string(filepath.Separator)
	if strings.HasPrefix(cleanPath, prefix) {
		return "~/" + strings.TrimPrefix(cleanPath, prefix)
	}
	return path
}

type Model struct {
	ctrl     Controller
	now      func() time.Time
	conn     ConnectionInfo
	pending  []approval.Entry
	running  []approval.Entry
	active   Tab
	selected map[Tab]string
	scroll   map[string]int
	// follow records, per running entry, whether the detail view
	// follows new output at the bottom. Entries not in the map follow;
	// scrolling up stops following and scrolling back to the bottom
	// resumes it.
	follow    map[string]bool
	mode      mode
	input     []rune
	inputID   string
	status    string
	confirmID string
	quit      bool
	width     int
	height    int
	// mousePress is the button currently held down, if any. Button
	// actions run on release, and only when the release is on the same
	// button and the displayed item is still the one that was pressed.
	mousePress *mousePress
	// hover is what the pointer is resting on. It only drives the
	// underline in the screen and never changes selection or decisions.
	hover hoverTarget
	// statusExpires is when a completion message clears itself. The
	// zero time keeps the message until it is replaced or cleared.
	statusExpires time.Time
	// pendingSeen is the set of pending request IDs already shown. An
	// ID that is not in it is a new arrival.
	pendingSeen map[string]bool
	// pendingNotice is set when a pending request arrives while a tab
	// other than the pending tab is open, and drives the tab blink.
	pendingNotice   bool
	pendingNoticeAt time.Time
	// reducedMotion keeps the pending tab in the attention color
	// instead of blinking it.
	reducedMotion bool
}

type mousePress struct {
	action mouseAction
	mode   mode
	tab    Tab
	id     string
	at     time.Time
}

// mousePressTimeout bounds how long a button press stays armed. If the
// release happens outside the terminal it is never reported, and a
// stale press must not pair with a later release inside the terminal.
const mousePressTimeout = 10 * time.Second

const (
	// statusTimeout is how long the result of an action stays on the
	// status line before it clears itself.
	statusTimeout = 4 * time.Second
	// pendingNoticeHalfPeriod is how long one half of the pending tab
	// blink lasts.
	pendingNoticeHalfPeriod = 600 * time.Millisecond
)

func NewModel(ctrl Controller, now func() time.Time) *Model {
	if now == nil {
		now = time.Now
	}
	return &Model{
		ctrl:        ctrl,
		now:         now,
		selected:    map[Tab]string{TabPending: "", TabRunning: ""},
		scroll:      make(map[string]int),
		follow:      make(map[string]bool),
		pendingSeen: make(map[string]bool),
		width:       80,
		height:      24,
	}
}

func (m *Model) SetConnection(info ConnectionInfo) { m.conn = info }

// SetReducedMotion keeps the pending tab in the attention color instead
// of blinking it.
func (m *Model) SetReducedMotion(v bool) { m.reducedMotion = v }

// setStatus shows a message that stays until it is replaced or cleared.
// Errors and prompts use it so they stay readable.
func (m *Model) setStatus(text string) {
	m.status = text
	m.statusExpires = time.Time{}
}

// setDoneStatus shows the result of an action. It clears itself after
// statusTimeout, and repeating the action restarts the timer.
func (m *Model) setDoneStatus(text string) {
	m.status = text
	m.statusExpires = m.now().Add(statusTimeout)
}

// clearStatus removes the status message.
func (m *Model) clearStatus() {
	m.status = ""
	m.statusExpires = time.Time{}
}

// expireStatus clears a completion message once its time is up.
func (m *Model) expireStatus() {
	if m.status == "" || m.statusExpires.IsZero() {
		return
	}
	if !m.now().Before(m.statusExpires) {
		m.clearStatus()
	}
}

func (m *Model) Quit() bool { return m.quit }

func (m *Model) Refresh() {
	m.pending = m.ctrl.Pending()
	m.running = m.ctrl.Running()
	m.notePendingArrivals()
	m.expireStatus()
	m.normalizeSelection()
}

// notePendingArrivals looks at the pending list on every refresh, which
// is the same polling the screen already uses. A request that was not
// shown before starts the tab blink while another tab is open. Opening
// the pending tab, or having nothing left to wait for, stops it.
func (m *Model) notePendingArrivals() {
	seen := make(map[string]bool, len(m.pending))
	arrived := false
	for _, e := range m.pending {
		seen[e.ID] = true
		if !m.pendingSeen[e.ID] {
			arrived = true
		}
	}
	m.pendingSeen = seen
	if m.active == TabPending || len(m.pending) == 0 {
		m.clearPendingNotice()
		return
	}
	if arrived {
		m.pendingNotice = true
		m.pendingNoticeAt = m.now()
	}
}

func (m *Model) clearPendingNotice() {
	m.pendingNotice = false
	m.pendingNoticeAt = time.Time{}
}

// pendingNoticeLit reports whether the pending tab shows the attention
// color at now. With reduced motion it stays lit instead of blinking.
func (m *Model) pendingNoticeLit(now time.Time) bool {
	if !m.pendingNotice || m.active == TabPending {
		return false
	}
	if m.reducedMotion {
		return true
	}
	elapsed := now.Sub(m.pendingNoticeAt)
	if elapsed < 0 {
		return true
	}
	return elapsed%(2*pendingNoticeHalfPeriod) < pendingNoticeHalfPeriod
}

// setActiveTab switches tabs. Opening the pending tab stops the blink.
func (m *Model) setActiveTab(tab Tab) {
	m.active = tab
	if tab == TabPending {
		m.clearPendingNotice()
	}
}

func (m *Model) entriesFor(tab Tab) []approval.Entry {
	if tab == TabPending {
		return m.pending
	}
	return m.running
}

func (m *Model) normalizeSelection() {
	for _, tab := range []Tab{TabPending, TabRunning} {
		list := m.entriesFor(tab)
		if len(list) == 0 {
			m.selected[tab] = ""
			continue
		}
		id := m.selected[tab]
		found := false
		for _, e := range list {
			if e.ID == id {
				found = true
				break
			}
		}
		if !found {
			m.selected[tab] = list[0].ID
		}
	}
}

func (m *Model) selectedIndex(tab Tab) int {
	list := m.entriesFor(tab)
	id := m.selected[tab]
	for i, e := range list {
		if e.ID == id {
			return i
		}
	}
	return -1
}

func (m *Model) selectedEntry() (approval.Entry, bool) {
	list := m.entriesFor(m.active)
	idx := m.selectedIndex(m.active)
	if idx < 0 || idx >= len(list) {
		return approval.Entry{}, false
	}
	return list[idx], true
}

func (m *Model) scrollKey(tab Tab, id string) string {
	return fmt.Sprintf("%d:%s", tab, id)
}

func (m *Model) HandleKey(k Key) {
	if m.quit {
		return
	}
	if k.Kind == KeyMouse {
		m.handleMouse(k.Mouse)
		return
	}
	// A keyboard action cancels any half-finished mouse click, so the
	// later release cannot act on whatever is displayed then.
	m.mousePress = nil
	// Capture the item currently displayed before refreshing: a key must never
	// be applied to a different item that became selected in the meantime.
	displayedTab := m.active
	displayedID := m.selected[displayedTab]
	m.Refresh()
	switch m.mode {
	case modeInputReason, modeInputQuestion:
		m.handleInputKey(k)
		return
	case modeConfirmKill:
		m.handleConfirmKill(k)
		return
	case modeConfirmExit:
		m.handleConfirmExit(k)
		return
	case modeHelp:
		m.mode = modeNormal
		m.clearStatus()
		return
	}

	switch k.Kind {
	case KeyTab:
		if m.active == TabPending {
			m.setActiveTab(TabRunning)
		} else {
			m.setActiveTab(TabPending)
		}
		m.clearStatus()
	case KeyUp:
		idx := m.selectedIndex(m.active)
		if idx > 0 {
			m.selected[m.active] = m.entriesFor(m.active)[idx-1].ID
		}
		m.clearStatus()
	case KeyDown:
		idx := m.selectedIndex(m.active)
		list := m.entriesFor(m.active)
		if idx >= 0 && idx+1 < len(list) {
			m.selected[m.active] = list[idx+1].ID
		}
		m.clearStatus()
	case KeyPgUp:
		m.scrollSelected(-m.pageHeight())
	case KeyPgDn:
		m.scrollSelected(m.pageHeight())
	case KeyCtrlC:
		m.interruptSelected(displayedTab, displayedID)
	case KeyEsc:
		m.requestExit()
	case KeyRune:
		m.handleNormalRune(displayedTab, displayedID, k.Rune)
	}
}

func (m *Model) interruptSelected(tab Tab, id string) {
	if tab != TabRunning {
		m.setStatus("実行中のコマンドを選択してください")
		return
	}
	e, ok := m.findRunning(id)
	if !ok {
		m.setStatus("実行中のコマンドは終了しました")
		return
	}
	if err := m.ctrl.Interrupt(e.ID, approval.SignalINT); err != nil {
		m.setStatus("SIGINT を送れませんでした: " + err.Error())
	} else {
		m.setDoneStatus("SIGINT を送りました")
	}
	m.Refresh()
}

func (m *Model) requestExit() {
	if len(m.pending) > 0 || len(m.running) > 0 {
		m.mode = modeConfirmExit
		m.setStatus("終了しますか？")
	} else {
		m.quit = true
	}
}

func (m *Model) handleNormalRune(tab Tab, id string, r rune) {
	switch r {
	case 'y':
		e, ok := m.requirePending(tab, id)
		if !ok {
			return
		}
		if err := m.ctrl.Decide(e.ID, approval.DecisionAllow, ""); err != nil {
			m.setStatus("認可できませんでした: " + err.Error())
		} else {
			m.setDoneStatus("認可しました")
		}
		m.Refresh()
	case 'n':
		e, ok := m.requirePending(tab, id)
		if !ok {
			return
		}
		if err := m.ctrl.Decide(e.ID, approval.DecisionDeny, ""); err != nil {
			m.setStatus("拒否できませんでした: " + err.Error())
		} else {
			m.setDoneStatus("拒否しました")
		}
		m.Refresh()
	case 'r':
		e, ok := m.requirePending(tab, id)
		if !ok {
			return
		}
		m.mode = modeInputReason
		m.input = nil
		m.inputID = e.ID
		m.clearStatus()
	case 'q':
		e, ok := m.requirePending(tab, id)
		if !ok {
			return
		}
		m.mode = modeInputQuestion
		m.input = nil
		m.inputID = e.ID
		m.clearStatus()
	case 'K':
		if tab != TabRunning {
			m.setStatus("実行中のコマンドを選択してください")
			return
		}
		e, ok := m.findRunning(id)
		if !ok {
			m.setStatus("実行中のコマンドは終了しました")
			return
		}
		m.mode = modeConfirmKill
		m.confirmID = e.ID
		m.clearStatus()
	case '?':
		m.mode = modeHelp
		m.clearStatus()
	}
}

func (m *Model) findPending(id string) (approval.Entry, bool) {
	if id == "" {
		return approval.Entry{}, false
	}
	for _, e := range m.pending {
		if e.ID == id {
			return e, true
		}
	}
	return approval.Entry{}, false
}

func (m *Model) findRunning(id string) (approval.Entry, bool) {
	if id == "" {
		return approval.Entry{}, false
	}
	for _, e := range m.running {
		if e.ID == id {
			return e, true
		}
	}
	return approval.Entry{}, false
}

func (m *Model) requirePending(tab Tab, id string) (approval.Entry, bool) {
	if tab != TabPending || m.active != TabPending {
		m.setStatus("待ちリクエストを選択してください")
		return approval.Entry{}, false
	}
	if id == "" {
		m.setStatus("待ちリクエストがありません")
		return approval.Entry{}, false
	}
	e, ok := m.findPending(id)
	if !ok {
		m.setStatus("選択中のリクエストは終了しました")
		return approval.Entry{}, false
	}
	return e, true
}

func (m *Model) handleInputKey(k Key) {
	switch k.Kind {
	case KeyEsc, KeyCtrlC:
		m.mode = modeNormal
		m.input = nil
		m.inputID = ""
		m.setDoneStatus("取り消しました")
	case KeyBackspace:
		if len(m.input) > 0 {
			m.input = m.input[:len(m.input)-1]
		}
		m.clearStatus()
	case KeyEnter:
		text := string(m.input)
		e, ok := m.findPending(m.inputID)
		if !ok {
			m.mode = modeNormal
			m.input = nil
			m.inputID = ""
			m.setStatus("選択中のリクエストは終了しました")
			return
		}
		if m.mode == modeInputQuestion {
			if strings.TrimSpace(text) == "" {
				m.setStatus("質問文を入力してください")
				return
			}
			if err := m.ctrl.Decide(e.ID, approval.DecisionQuestion, text); err != nil {
				m.setStatus("質問を送れませんでした: " + err.Error())
				return
			}
			m.mode = modeNormal
			m.input = nil
			m.inputID = ""
			m.setDoneStatus("質問を送りました")
			m.Refresh()
			return
		}
		if err := m.ctrl.Decide(e.ID, approval.DecisionDeny, text); err != nil {
			m.setStatus("拒否できませんでした: " + err.Error())
			return
		}
		m.mode = modeNormal
		m.input = nil
		m.inputID = ""
		m.setDoneStatus("拒否しました")
		m.Refresh()
	case KeyRune:
		r := k.Rune
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return
		}
		if len(string(m.input))+utf8.RuneLen(r) > 4096 {
			m.setStatus("4096 バイトを超えています")
			return
		}
		m.input = append(m.input, r)
		m.clearStatus()
	}
}

func (m *Model) handleConfirmKill(k Key) {
	switch {
	case k.Kind == KeyEsc || k.Kind == KeyCtrlC:
		m.mode = modeNormal
		m.confirmID = ""
		m.setDoneStatus("SIGKILL を送りませんでした")
	case k.Kind == KeyRune && (k.Rune == 'y' || k.Rune == 'Y'):
		id := m.confirmID
		m.mode = modeNormal
		m.confirmID = ""
		if err := m.ctrl.Interrupt(id, approval.SignalKILL); err != nil {
			m.setStatus("SIGKILL を送れませんでした: " + err.Error())
		} else {
			m.setDoneStatus("SIGKILL を送りました")
		}
		m.Refresh()
	case k.Kind == KeyRune && (k.Rune == 'n' || k.Rune == 'N'):
		m.mode = modeNormal
		m.confirmID = ""
		m.setDoneStatus("SIGKILL を送りませんでした")
	}
}

func (m *Model) handleConfirmExit(k Key) {
	if k.Kind == KeyRune && (k.Rune == 'y' || k.Rune == 'Y') {
		m.quit = true
		return
	}
	if k.Kind == KeyEsc || k.Kind == KeyCtrlC || (k.Kind == KeyRune && (k.Rune == 'n' || k.Rune == 'N')) {
		m.mode = modeNormal
		m.setDoneStatus("終了を取り消しました")
	}
}

func (m *Model) scrollSelected(delta int) {
	e, ok := m.selectedEntry()
	if !ok {
		return
	}
	w, h := m.dims()
	if w < 80 || h < 24 {
		return
	}
	l := layoutForTop(w, h, m.topRows())
	running := m.active == TabRunning
	rows := buildDetailRows(e, running, m.now(), w-2, len(m.pending))
	maxOff := len(rows) - l.contentH
	if maxOff < 0 {
		maxOff = 0
	}
	key := m.scrollKey(m.active, e.ID)
	off := m.scroll[key]
	if running && m.following(key) {
		off = maxOff
	}
	off += delta
	if off < 0 {
		off = 0
	}
	if off > maxOff {
		off = maxOff
	}
	m.scroll[key] = off
	if running {
		m.follow[key] = off >= maxOff
	}
}

func (m *Model) following(key string) bool {
	follow, ok := m.follow[key]
	return !ok || follow
}

func (m *Model) dims() (int, int) {
	w, h := m.width, m.height
	if w <= 0 {
		w = 80
	}
	if h <= 0 {
		h = 24
	}
	return w, h
}

func (m *Model) pageHeight() int {
	_, h := m.dims()
	w := m.width
	if w <= 0 {
		w = 80
	}
	l := layoutForTop(w, h, m.topRows())
	if l.contentH < 1 {
		return 1
	}
	return l.contentH
}

type layout struct {
	w, h       int
	tabY       int
	listTop    int
	listRows   int
	sepY       int
	detailTop  int
	contentTop int
	contentH   int
	statusY    int
	helpY      int
}

func layoutFor(w, h int) layout {
	return layoutForTop(w, h, 0)
}

func layoutForTop(w, h, topRows int) layout {
	listRows := h/4 - 1
	if listRows < 2 {
		listRows = 2
	}
	if listRows > 8 {
		listRows = 8
	}
	tabY := topRows
	listTop := tabY + 1
	sepY := listTop + listRows
	detailTop := sepY + 1
	// The bottom line stays blank so the buttons are not flush
	// against the terminal's status bar.
	statusY := h - 3
	helpY := h - 2
	contentTop := detailTop + 1
	contentH := statusY - contentTop
	if contentH < 1 {
		contentH = 1
	}
	return layout{
		w: w, h: h,
		tabY:       tabY,
		listTop:    listTop,
		listRows:   listRows,
		sepY:       sepY,
		detailTop:  detailTop,
		contentTop: contentTop,
		contentH:   contentH,
		statusY:    statusY,
		helpY:      helpY,
	}
}

func (m *Model) connectionLines() []string {
	if !m.conn.hasInfo() {
		return nil
	}
	cwd := abbreviateHome(m.conn.LocalCwd, m.conn.HomeDir)
	if cwd == "" {
		cwd = "(なし)"
	}
	return []string{
		"running as: " + Sanitize(m.conn.ExecutionHost),
		"default cwd: " + Sanitize(cwd),
		"command to connect: " + Sanitize(m.conn.sshCommand()),
	}
}

func (m *Model) topRows() int {
	return len(m.connectionLines())
}

func (m *Model) Render(w, h int) *Screen {
	if w < 1 {
		w = 1
	}
	if h < 1 {
		h = 1
	}
	m.width, m.height = w, h
	s := NewScreen(w, h)
	s.Clear()

	if w < 80 || h < 24 {
		drawTooSmall(s, w, h)
		return s
	}
	if m.mode == modeHelp {
		m.drawHelp(s, w, h)
		return s
	}

	l := layoutForTop(w, h, m.topRows())
	m.drawConnection(s, w)
	m.drawHeader(s, l, w)
	m.drawList(s, l)
	for x := 0; x < w; x++ {
		s.Put(x, l.sepY, "─", AttrNormal, 1)
	}
	m.drawDetail(s, l)
	if m.mode == modeConfirmKill || m.mode == modeConfirmExit {
		m.drawConfirm(s, l)
	}
	m.drawStatus(s, l)
	m.drawHelpLine(s, l)
	return s
}

func drawTooSmall(s *Screen, w, h int) {
	lines := []string{
		"端末サイズが小さすぎます",
		fmt.Sprintf("80x24 以上に広げてください (現在 %dx%d)", w, h),
	}
	for i, line := range lines {
		y := h/2 - 1 + i
		if y < 0 || y >= h {
			continue
		}
		text := Sanitize(line)
		if StringWidth(text) > w {
			text = TruncateToWidth(text, w)
		}
		x := (w - StringWidth(text)) / 2
		if x < 0 {
			x = 0
		}
		s.Put(x, y, text, AttrNormal, w)
	}
}

func (m *Model) drawConnection(s *Screen, w int) {
	innerW := w - 2
	if innerW < 1 {
		innerW = 1
	}
	for i, line := range m.connectionLines() {
		s.Put(1, i, TruncateToWidth(line, innerW), AttrNormal, innerW)
	}
}

func (m *Model) drawHeader(s *Screen, l layout, w int) {
	pending := fmt.Sprintf("[待ち (%d)]", len(m.pending))
	running := fmt.Sprintf("[実行中 (%d)]", len(m.running))
	pendingRange, runningRange := m.tabRanges()
	pendingAttr := AttrBold
	if m.active == TabPending {
		pendingAttr |= AttrReverse
	}
	if m.hoverOnTab(TabPending) {
		pendingAttr |= AttrUnderline
	}
	if m.pendingNoticeLit(m.now()) {
		pendingAttr |= AttrYellow
	}
	runningAttr := AttrBold
	if m.active == TabRunning {
		runningAttr |= AttrReverse
	}
	if m.hoverOnTab(TabRunning) {
		runningAttr |= AttrUnderline
	}
	s.Put(pendingRange[0], l.tabY, pending, pendingAttr, w-pendingRange[0])
	s.Put(runningRange[0], l.tabY, running, runningAttr, w-runningRange[0])
}

func (m *Model) drawList(s *Screen, l layout) {
	list := m.entriesFor(m.active)
	if len(list) == 0 {
		msg := "  (待ちリクエストはありません)"
		if m.active == TabRunning {
			msg = "  (実行中のコマンドはありません)"
		}
		s.Put(0, l.listTop, msg, AttrNormal, l.w)
		return
	}
	idx := m.selectedIndex(m.active)
	if idx < 0 {
		idx = 0
	}
	start := m.listStart(l)
	for row := 0; row < l.listRows; row++ {
		i := start + row
		if i >= len(list) {
			break
		}
		e := list[i]
		y := l.listTop + row
		text := m.listRowText(e, i == idx)
		attr := AttrNormal
		if i == idx {
			attr = AttrReverse
			s.Fill(0, y, l.w, " ", AttrReverse)
		}
		if m.hoverOnRow(e.ID) {
			attr |= AttrUnderline
		}
		text = TruncateToWidth(text, l.w)
		s.Put(0, y, text, attr, l.w)
	}
}

func (m *Model) listRowText(e approval.Entry, selected bool) string {
	t := e.ReceivedAt
	if m.active == TabRunning && !e.StartedAt.IsZero() {
		t = e.StartedAt
	}
	summary := e.Explanation
	if m.active == TabRunning {
		summary = e.Command
	}
	summary = strings.ReplaceAll(Sanitize(summary), "\n", " ")
	shortID := e.ID
	if len(shortID) > 8 {
		shortID = shortID[:8]
	}
	loc := m.now().Location()
	return fmt.Sprintf(" %s %s %s  %s", shortID, t.In(loc).Format("15:04:05"), Sanitize(e.TargetName), summary)
}

func (m *Model) drawDetail(s *Screen, l layout) {
	innerW := l.w - 2
	if innerW < 1 {
		innerW = 1
	}
	e, ok := m.selectedEntry()
	if !ok {
		msg := "待ちリクエストはありません"
		if m.active == TabRunning {
			msg = "実行中のコマンドはありません"
		}
		s.Put(1, l.detailTop, msg, AttrBold, innerW)
		return
	}
	running := m.active == TabRunning
	rows := buildDetailRows(e, running, m.now(), innerW, len(m.pending))
	maxOff := len(rows) - l.contentH
	if maxOff < 0 {
		maxOff = 0
	}
	key := m.scrollKey(m.active, e.ID)
	off := m.scroll[key]
	if running && m.following(key) {
		off = maxOff
	}
	if off < 0 {
		off = 0
	}
	if off > maxOff {
		off = maxOff
	}
	m.scroll[key] = off
	end := off + l.contentH
	if end > len(rows) {
		end = len(rows)
	}
	header := fmt.Sprintf("詳細 %d-%d / %d 行", off+1, end, len(rows))
	switch {
	case running && m.following(key) && maxOff > 0:
		header += "  出力に追従中 (上へスクロールで停止)"
	case maxOff > 0:
		header += "  PgUp/PgDn・ホイールでスクロール"
	default:
		header += "  全体を表示中"
	}
	s.Put(1, l.detailTop, TruncateToWidth(header, innerW), AttrBold, innerW)
	for j := 0; j < l.contentH; j++ {
		idx := off + j
		if idx >= len(rows) {
			break
		}
		x := 1
		remaining := innerW
		for _, seg := range rows[idx].segments {
			if remaining <= 0 {
				break
			}
			used := s.Put(x, l.contentTop+j, seg.text, seg.attr, remaining)
			x += used
			remaining -= used
		}
	}
}

// detailRow is one display row of the detail view, made of segments
// with their own attributes. Numbered text (explanations, commands and
// file contents) puts the line number in a plain segment and the body
// in a bold one, so the numbers do not compete with the text the user
// is checking.
type detailRow struct {
	segments []detailSegment
}

type detailSegment struct {
	text string
	attr Attr
}

func plainRow(text string) detailRow {
	return detailRow{segments: []detailSegment{{text: text, attr: AttrNormal}}}
}

func (r detailRow) text() string {
	var b strings.Builder
	for _, seg := range r.segments {
		b.WriteString(seg.text)
	}
	return b.String()
}

func buildDetailRows(e approval.Entry, running bool, now time.Time, width, pendingCount int) []detailRow {
	if width < 10 {
		width = 10
	}
	var rows []detailRow
	add := func(s string) {
		for _, line := range wrapPlain(s, width) {
			rows = append(rows, plainRow(line))
		}
	}
	addCwd := func(value string) {
		const label = "cwd: "
		wrapped := LayoutNumbered(value, width-len(label))
		for i, r := range wrapped {
			prefix := label
			if i > 0 {
				prefix = strings.Repeat(" ", len(label))
			}
			rows = append(rows, detailRow{segments: []detailSegment{
				{text: prefix, attr: AttrNormal},
				{text: r.Text, attr: AttrBold},
			}})
		}
	}
	blank := func() { rows = append(rows, plainRow("")) }
	tags := strings.Join(e.Peer.Tags, ", ")
	if tags == "" {
		tags = "(なし)"
	}
	add("依頼元: " + e.Peer.NodeName + "  タグ: " + tags)
	add("接続元 IP: " + e.Peer.IP)
	keyComment := e.Peer.KeyComment
	if keyComment == "" {
		keyComment = "(コメントなし)"
	}
	add("使用公開鍵: " + e.Peer.KeyFingerprint + "  " + keyComment)

	loc := now.Location()
	received := e.ReceivedAt.In(loc).Format("15:04:05")
	if running {
		started := e.StartedAt.In(loc).Format("15:04:05")
		elapsed := now.Sub(e.StartedAt)
		if elapsed < 0 {
			elapsed = 0
		}
		add(fmt.Sprintf("ID: %s  開始: %s  経過: %s  実行中", e.ID, started, formatDuration(elapsed)))
	} else {
		rem := e.ExpiresAt.Sub(now)
		if rem < 0 {
			rem = 0
		}
		remSec := int64((rem + time.Second - 1) / time.Second)
		add(fmt.Sprintf("ID: %s  受信: %s  残り: %s  待ち %d 件", e.ID, received, formatSeconds(remSec), pendingCount))
	}

	if e.Target.Type == "local" {
		add("実行場所: このマシン（ゲートウェイ）")
		if protocol.IsFileKind(e.Kind) {
			add("※ local は手元のファイルを読み書きします")
		} else {
			add("※ local は手元のファイルや接続したデバイスを使えるコマンドです")
		}
		addCwd(e.Cwd)
	} else {
		portInfo := "既定ポート"
		if e.Target.Port != 0 {
			portInfo = fmt.Sprintf("port %d", e.Target.Port)
		}
		add(fmt.Sprintf("実行場所: SSH ターゲット %s (%s, %s)", e.TargetName, e.Target.Destination, portInfo))
		if e.Cwd == "" {
			addCwd("(指定なし: ログイン先のホームディレクトリ)")
		} else {
			addCwd(e.Cwd)
		}
	}
	blank()
	add("説明（エージェントが書いた未検証のテキスト）:")
	rows = append(rows, formatNumberedRows(e.Explanation, width)...)
	blank()
	switch e.Kind {
	case protocol.KindFetch:
		add("ファイルの読み取り (fetch):")
		add("path: " + e.Path)
		blank()
		add("※ 認可すると、このファイルの内容をそのままエージェントへ送ります")
	case protocol.KindCreate, protocol.KindEdit:
		if e.Kind == protocol.KindCreate {
			add("ファイルの新規作成 (create):")
		} else {
			add("ファイルの編集 (edit):")
		}
		add("path: " + e.Path)
		if e.Kind == protocol.KindCreate {
			add(fmt.Sprintf("mode: %04o", e.Mode))
		} else {
			add("現在の内容の SHA-256 (expected_sha256):")
			add("  " + e.ExpectedSHA256)
		}
		if e.Kind == protocol.KindCreate {
			contentSHA := protocol.Snapshot{Kind: e.Kind, Content: e.Content}.ContentSHA256()
			add(fmt.Sprintf("新しい内容: %d バイト, SHA-256 %s", len(e.Content), contentSHA))
		} else {
			patchSHA := protocol.Snapshot{Kind: e.Kind, Patch: e.Patch}.PatchSHA256()
			add(fmt.Sprintf("patch: %d バイト, SHA-256 %s", len(e.Patch), patchSHA))
		}
		blank()
		if e.Kind == protocol.KindCreate {
			add("※ 既にあるファイルは上書きしません。ある場合は失敗します")
		} else {
			add("※ 現在の内容の SHA-256 が上と一致しない場合は書き込みません")
		}
		blank()
		if e.Kind == protocol.KindEdit {
			add("差分（patch）:")
			rows = append(rows, formatPatchRows(e.Patch, width)...)
		} else {
			add("新しい内容全文:")
			if e.Content == "" {
				add("(空のファイル)")
			} else {
				rows = append(rows, formatNumberedRows(e.Content, width)...)
			}
		}
	default:
		add("実行されるコマンド全文:")
		rows = append(rows, formatNumberedRows(e.Command, width)...)
		blank()
		if e.Target.Type == "local" {
			add("※ local: この文字列を /bin/sh -c で実行します")
		} else {
			add("※ ssh: この文字列をリモートで実行します")
		}
	}
	if running {
		blank()
		add("標準出力・標準エラー（末尾）:")
		if e.OutputDroppedBytes > 0 {
			add(fmt.Sprintf("※ 先頭 %d バイトは表示用に保持していません", e.OutputDroppedBytes))
		}
		rows = append(rows, formatOutputRows(e.Output, width)...)
	}
	return rows
}

// maxDisplayedOutputLines bounds how many output lines are formatted
// for the detail view. The retained tail is already byte-bounded, but
// many short lines could otherwise make every redraw format tens of
// thousands of rows.
const maxDisplayedOutputLines = 500

type outputLine struct {
	stream executor.Stream
	text   string
}

// formatOutputRows renders retained stdout/stderr for the detail view.
// Output is untrusted: every line goes through Sanitize (via
// LayoutNumbered) so OSC, CSI and other control sequences are shown as
// visible escapes and never reach the terminal.
func formatOutputRows(events []executor.OutputEvent, width int) []detailRow {
	if len(events) == 0 {
		return []detailRow{plainRow("(まだ出力はありません)")}
	}
	var lines []outputLine
	var cur []byte
	var curStream executor.Stream
	started := false
	flush := func() {
		text := strings.TrimSuffix(string(cur), "\r")
		lines = append(lines, outputLine{stream: curStream, text: text})
		cur = nil
		started = false
	}
	for _, ev := range events {
		data := ev.Data
		for len(data) > 0 {
			if started && ev.Stream != curStream {
				// The other stream produced output in the middle of
				// a line. Show the partial line as it stands so the
				// order stays readable.
				flush()
			}
			if !started {
				curStream = ev.Stream
				started = true
			}
			i := 0
			for i < len(data) && data[i] != '\n' {
				i++
			}
			cur = append(cur, data[:i]...)
			if i < len(data) {
				flush()
				data = data[i+1:]
			} else {
				data = nil
			}
		}
	}
	if started {
		flush()
	}
	if len(lines) == 0 {
		return []detailRow{plainRow("(まだ出力はありません)")}
	}
	omitted := 0
	if len(lines) > maxDisplayedOutputLines {
		omitted = len(lines) - maxDisplayedOutputLines
		lines = lines[omitted:]
	}
	const prefixWidth = 6
	contentWidth := width - prefixWidth
	if contentWidth < 1 {
		contentWidth = 1
	}
	var rows []detailRow
	if omitted > 0 {
		rows = append(rows, plainRow(fmt.Sprintf("※ 前の %d 行は表示していません", omitted)))
	}
	for _, line := range lines {
		prefix := "out | "
		if line.stream == executor.StreamStderr {
			prefix = "err | "
		}
		for _, r := range LayoutNumbered(line.text, contentWidth) {
			p := prefix
			if r.Continue {
				p = "    -> "
			}
			rows = append(rows, detailRow{segments: []detailSegment{
				{text: p, attr: AttrNormal},
				{text: r.Text, attr: AttrBold},
			}})
		}
	}
	return rows
}

func formatDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	return formatSeconds(int64(d / time.Second))
}

func formatSeconds(sec int64) string {
	if sec < 0 {
		sec = 0
	}
	h := sec / 3600
	m := (sec % 3600) / 60
	s := sec % 60
	if h > 0 {
		return fmt.Sprintf("%02d:%02d:%02d", h, m, s)
	}
	return fmt.Sprintf("%02d:%02d", m, s)
}

func (m *Model) drawStatus(s *Screen, l layout) {
	innerW := l.w - 2
	if innerW < 1 {
		innerW = 1
	}
	text := ""
	switch m.mode {
	case modeInputReason, modeInputQuestion:
		prompt := "拒否理由: "
		if m.mode == modeInputQuestion {
			prompt = "質問: "
		}
		input := Sanitize(string(m.input))
		avail := innerW - StringWidth(prompt) - 1
		if avail < 0 {
			avail = 0
		}
		text = prompt + tailToWidth(input, avail) + "_"
	case modeConfirmKill:
		text = "SIGKILL を送ります。y で実行、n か Esc で取り消し"
	case modeConfirmExit:
		text = "終了します。y で終了、n か Esc で取り消し"
	default:
		text = m.status
	}
	text = Sanitize(text)
	if StringWidth(text) > innerW {
		text = TruncateToWidth(text, innerW)
	}
	s.Put(1, l.statusY, text, AttrBold, innerW)
}

// helpLineText is the bottom line as plain text, for width checks.
func (m *Model) helpLineText() string {
	var parts []string
	for _, b := range m.buttons() {
		parts = append(parts, b.label)
	}
	if hint := m.buttonHint(); hint != "" {
		parts = append(parts, hint)
	}
	return strings.Join(parts, " ")
}

func (m *Model) drawHelpLine(s *Screen, l layout) {
	innerW := l.w - 2
	if innerW < 1 {
		innerW = 1
	}
	ranges, _ := m.buttonRanges()
	for i, b := range m.buttons() {
		attr := AttrBold
		if m.hoverOnButton(b.action) {
			attr |= AttrUnderline
		}
		if m.mousePress != nil && m.mousePress.action == b.action && m.mousePress.mode == m.mode &&
			m.now().Sub(m.mousePress.at) <= mousePressTimeout {
			attr |= AttrReverse
		}
		s.Put(ranges[i][0], l.helpY, b.label, attr, innerW-(ranges[i][0]-1))
	}
	if hint := m.buttonHint(); hint != "" {
		_, x := m.buttonRanges()
		if x < l.w-1 {
			s.Put(x, l.helpY, TruncateToWidth(hint, l.w-1-x), AttrNormal, l.w-1-x)
		}
	}
}

func (m *Model) drawConfirm(s *Screen, l layout) {
	innerW := l.w - 2
	// Clear the detail area.
	for y := l.detailTop; y < l.statusY; y++ {
		for x := 0; x < l.w; x++ {
			s.Put(x, y, " ", AttrNormal, 1)
		}
	}
	var title string
	var lines []string
	if m.mode == modeConfirmKill {
		title = "SIGKILL の確認"
		lines = []string{
			"選んだ実行中のコマンドに SIGKILL を送ります。",
			"SIGKILL では後片付けは行われず、ファイルやデータが壊れるおそれがあります。",
			"[y] 実行    [n] / [Esc] 取り消し",
		}
	} else {
		title = "終了の確認"
		lines = []string{
			"待ちリクエストまたは実行中のコマンドがあります。",
			"終了すると待ちは拒否され、実行中には SIGINT、一定時間で SIGKILL を送ります。",
			"[y] 終了    [n] / [Esc] 取り消し",
		}
	}
	y := l.contentTop
	s.Put(2, y, title, AttrBold|AttrReverse, innerW-2)
	y++
	if y < l.statusY {
		s.Put(2, y, "", AttrNormal, innerW-2)
		y++
	}
	for _, line := range lines {
		for _, wrapped := range wrapPlain(line, innerW-4) {
			if y >= l.statusY {
				break
			}
			s.Put(2, y, wrapped, AttrNormal, innerW-2)
			y++
		}
	}
}

func (m *Model) drawHelp(s *Screen, w, h int) {
	lines := []string{
		"purrmit 操作 (任意のキーかクリックで閉じます)",
		"",
		"Tab        待ちリクエストと実行中の一覧を切り替える",
		"↑ / ↓      項目を選ぶ",
		"PgUp/PgDn  選んだ項目の詳細をスクロールする",
		"y          選んだ待ちリクエストを認可する",
		"n          選んだ待ちリクエストを拒否する",
		"r          理由を 1 行入力して拒否する",
		"q          質問を 1 行入力してエージェントへ返す",
		"Ctrl+C     選んだ実行中のコマンドへ SIGINT を送る",
		"K          確認のうえ実行中のコマンドへ SIGKILL を送る",
		"Esc        終了する (待ちや実行中があるときは確認する)",
		"?          この操作の説明を表示する",
		"",
		"マウス     タブと一覧をクリックして選ぶ。重ねると下線が出る",
		"ホイール   一覧の上では項目を選び、それ以外では詳細をスクロールする",
		"ボタン     下部の [ ] をクリックする。押して同じボタンで離すと実行する",
		"文字選択   端末によっては Shift を押しながらドラッグする",
	}
	y := 1
	for i, line := range lines {
		if y >= h-1 {
			break
		}
		text := Sanitize(line)
		if i == 0 {
			s.Put(2, y, TruncateToWidth(text, w-4), AttrBold|AttrReverse, w-4)
		} else {
			s.Put(2, y, TruncateToWidth(text, w-4), AttrNormal, w-4)
		}
		y++
	}
}
