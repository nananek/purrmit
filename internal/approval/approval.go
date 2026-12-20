package approval

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/nananek/purrmit/internal/audit"
	"github.com/nananek/purrmit/internal/config"
	"github.com/nananek/purrmit/internal/executor"
	"github.com/nananek/purrmit/internal/protocol"
)

type Signal = executor.Signal

const (
	SignalINT  = executor.SignalINT
	SignalKILL = executor.SignalKILL
)

var (
	ErrBusy        = errors.New("too many pending requests")
	ErrClosed      = errors.New("approval queue is closed")
	ErrNotPending  = errors.New("request is not pending")
	ErrNotRunning  = errors.New("request is not running")
	ErrInvalidText = errors.New("invalid text")
)

type PeerInfo struct {
	NodeName       string
	Tags           []string
	IP             string
	KeyFingerprint string
	KeyComment     string
}

type Submission struct {
	ID           string
	Snapshot     protocol.Snapshot
	Digest       string
	Peer         PeerInfo
	Target       config.Target
	EffectiveCwd string
	ExecCommand  string
}

type Entry struct {
	ID          string
	Explanation string
	TargetName  string
	Target      config.Target
	Cwd         string
	// Kind is the request kind: "request" for a shell command, or
	// "fetch" / "create" / "edit" for a file command. Command holds
	// the shell command for KindCommand and a short summary such as
	// "edit /path" for the file kinds. Path, Content, Patch,
	// ExpectedSHA256 and Mode carry the file command details the
	// console shows for approval.
	Kind           string
	Command        string
	Path           string
	Content        string
	Patch          string
	ExpectedSHA256 string
	Mode           int
	TimeoutSec     int
	Digest         string
	Peer           PeerInfo
	ReceivedAt     time.Time
	ExpiresAt      time.Time
	StartedAt      time.Time
	// Output is the retained tail of a running command's stdout and
	// stderr, for display in the console. It is empty for pending
	// entries. OutputDroppedBytes counts earlier output that was not
	// retained. The output is untrusted text and must be sanitized
	// before it is shown on a terminal.
	Output             []executor.OutputEvent
	OutputDroppedBytes int64
}

type Decision int

const (
	DecisionAllow Decision = iota + 1
	DecisionDeny
	DecisionQuestion
)

type OutcomeKind int

const (
	OutcomeAllow OutcomeKind = iota + 1
	OutcomeDeny
	OutcomeQuestion
	OutcomeTimeout
	OutcomeCanceled
	OutcomeStartError
)

type Outcome struct {
	Kind     OutcomeKind
	ID       string
	Reason   string
	Question string
	Handle   executor.Handle
	Err      error
}

// Resolution describes how a pending request stopped waiting for a decision.
// It is passed to Options.OnResolved after the queue lock is released.
type Resolution struct {
	Kind     OutcomeKind
	Reason   string
	Question string
	At       time.Time
}

type resolvedEvent struct {
	entry      Entry
	resolution Resolution
}

type Pending struct {
	ID        string
	ExpiresAt time.Time
	Outcome   <-chan Outcome
}

type Options struct {
	MaxPending      int
	ApprovalTimeout time.Duration
	Now             func() time.Time
	Start           func(Submission) (executor.Handle, error)
	Audit           *audit.Logger
	// OnNewPending runs after a new request is added to the queue. It is
	// called without the queue lock held.
	OnNewPending func(Entry)
	// OnResolved runs when a pending request leaves the queue for any
	// reason (approved, denied, question, timeout, canceled, or start
	// error). It is called without the queue lock held and at most once
	// per request.
	OnResolved func(Entry, Resolution)
}

type Queue struct {
	mu             sync.Mutex
	opts           Options
	pending        map[string]*pendingItem
	pendingOrder   []string
	running        map[string]*runningItem
	runningOrder   []string
	runningChanged chan struct{}
	closed         bool
}

type pendingItem struct {
	entry    Entry
	snapshot protocol.Snapshot
	outcome  chan Outcome
}

type runningItem struct {
	entry  Entry
	handle executor.Handle
}

func New(opts Options) *Queue {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.ApprovalTimeout <= 0 {
		opts.ApprovalTimeout = 600 * time.Second
	}
	return &Queue{
		opts:           opts,
		pending:        make(map[string]*pendingItem),
		running:        make(map[string]*runningItem),
		runningChanged: make(chan struct{}),
	}
}

func (q *Queue) now() time.Time {
	return q.opts.Now().UTC()
}

func (q *Queue) Submit(sub Submission) (*Pending, error) {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return nil, ErrClosed
	}
	now := q.now()
	expired := q.expireLocked(now)
	if len(q.pending) >= q.opts.MaxPending {
		q.mu.Unlock()
		q.notifyResolved(expired)
		return nil, ErrBusy
	}
	if _, ok := q.pending[sub.ID]; ok {
		q.mu.Unlock()
		q.notifyResolved(expired)
		return nil, fmt.Errorf("duplicate request id")
	}
	if _, ok := q.running[sub.ID]; ok {
		q.mu.Unlock()
		q.notifyResolved(expired)
		return nil, fmt.Errorf("duplicate request id")
	}
	expires := now.Add(q.opts.ApprovalTimeout)
	entry := Entry{
		ID:             sub.ID,
		Explanation:    sub.Snapshot.Explanation,
		TargetName:     sub.Snapshot.Target,
		Target:         sub.Target,
		Cwd:            sub.EffectiveCwd,
		Kind:           sub.Snapshot.Kind,
		Command:        sub.ExecCommand,
		Path:           sub.Snapshot.Path,
		Content:        sub.Snapshot.Content,
		Patch:          sub.Snapshot.Patch,
		ExpectedSHA256: sub.Snapshot.ExpectedSHA256,
		Mode:           sub.Snapshot.Mode,
		TimeoutSec:     sub.Snapshot.TimeoutSec,
		Digest:         sub.Digest,
		Peer: PeerInfo{
			NodeName:       sub.Peer.NodeName,
			Tags:           append([]string(nil), sub.Peer.Tags...),
			IP:             sub.Peer.IP,
			KeyFingerprint: sub.Peer.KeyFingerprint,
			KeyComment:     sub.Peer.KeyComment,
		},
		ReceivedAt: now,
		ExpiresAt:  expires,
	}
	item := &pendingItem{entry: entry, snapshot: sub.Snapshot, outcome: make(chan Outcome, 1)}
	q.pending[sub.ID] = item
	q.pendingOrder = append(q.pendingOrder, sub.ID)
	q.logRequestLocked(entry)
	q.mu.Unlock()
	q.notifyResolved(expired)

	if q.opts.OnNewPending != nil {
		q.opts.OnNewPending(entry)
	}
	return &Pending{ID: sub.ID, ExpiresAt: expires, Outcome: item.outcome}, nil
}

func (q *Queue) Expire() {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return
	}
	expired := q.expireLocked(q.now())
	q.mu.Unlock()
	q.notifyResolved(expired)
}

func (q *Queue) expireLocked(now time.Time) []resolvedEvent {
	changed := false
	var events []resolvedEvent
	for _, id := range q.pendingOrder {
		item, ok := q.pending[id]
		if !ok {
			changed = true
			continue
		}
		if !now.Before(item.entry.ExpiresAt) {
			delete(q.pending, id)
			changed = true
			item.outcome <- Outcome{Kind: OutcomeTimeout, ID: id}
			q.logDecisionLocked(id, "timeout", "", "", now)
			events = append(events, resolvedEvent{
				entry:      item.entry,
				resolution: Resolution{Kind: OutcomeTimeout, At: now},
			})
		}
	}
	if changed {
		q.pendingOrder = filterOrder(q.pendingOrder, q.pending)
	}
	return events
}

func (q *Queue) notifyResolved(events []resolvedEvent) {
	if q.opts.OnResolved == nil {
		return
	}
	for _, ev := range events {
		q.opts.OnResolved(ev.entry, ev.resolution)
	}
}

func (q *Queue) Decide(id string, decision Decision, text string) error {
	switch decision {
	case DecisionAllow:
		if text != "" {
			return fmt.Errorf("%w: allow must not include text", ErrInvalidText)
		}
	case DecisionDeny:
		if err := protocol.ValidateReasonText(text); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidText, err)
		}
	case DecisionQuestion:
		if err := protocol.ValidateQuestionText(text); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidText, err)
		}
	default:
		return fmt.Errorf("unknown decision")
	}

	q.mu.Lock()
	now := q.now()
	expired := q.expireLocked(now)
	item, ok := q.pending[id]
	if !ok || item == nil {
		q.mu.Unlock()
		q.notifyResolved(expired)
		return ErrNotPending
	}
	delete(q.pending, id)
	q.pendingOrder = filterOrder(q.pendingOrder, q.pending)

	switch decision {
	case DecisionDeny:
		item.outcome <- Outcome{Kind: OutcomeDeny, ID: id, Reason: text}
		q.logDecisionLocked(id, "denied", text, "", now)
		q.mu.Unlock()
		q.notifyResolved(expired)
		q.notifyResolved([]resolvedEvent{{
			entry:      item.entry,
			resolution: Resolution{Kind: OutcomeDeny, Reason: text, At: now},
		}})
		return nil
	case DecisionQuestion:
		item.outcome <- Outcome{Kind: OutcomeQuestion, ID: id, Question: text}
		q.logDecisionLocked(id, "question", "", text, now)
		q.mu.Unlock()
		q.notifyResolved(expired)
		q.notifyResolved([]resolvedEvent{{
			entry:      item.entry,
			resolution: Resolution{Kind: OutcomeQuestion, Question: text, At: now},
		}})
		return nil
	case DecisionAllow:
		q.logDecisionLocked(id, "approved", "", "", now)
		sub := Submission{
			ID:           item.entry.ID,
			Snapshot:     item.snapshot,
			Digest:       item.entry.Digest,
			Peer:         item.entry.Peer,
			Target:       item.entry.Target,
			EffectiveCwd: item.entry.Cwd,
			ExecCommand:  item.entry.Command,
		}
		var handle executor.Handle
		var startErr error
		if q.opts.Start != nil {
			handle, startErr = q.opts.Start(sub)
		} else {
			startErr = fmt.Errorf("executor is not configured")
		}
		if startErr != nil || handle == nil {
			if startErr == nil {
				startErr = fmt.Errorf("executor returned no handle")
			}
			done := q.now()
			q.mu.Unlock()
			q.logExecutionError(id, done, startErr)
			q.notifyResolved(expired)
			q.notifyResolved([]resolvedEvent{{
				entry:      item.entry,
				resolution: Resolution{Kind: OutcomeStartError, Reason: startErr.Error(), At: done},
			}})
			item.outcome <- Outcome{Kind: OutcomeStartError, ID: id, Err: startErr}
			return nil
		}

		startedAt := q.now()
		entry := item.entry
		entry.StartedAt = startedAt
		run := &runningItem{entry: entry, handle: handle}
		q.running[id] = run
		q.runningOrder = append(q.runningOrder, id)
		q.signalRunningChangedLocked()
		q.mu.Unlock()
		q.notifyResolved(expired)
		q.notifyResolved([]resolvedEvent{{
			entry:      item.entry,
			resolution: Resolution{Kind: OutcomeAllow, At: startedAt},
		}})

		go q.watchExecution(id, handle)
		item.outcome <- Outcome{Kind: OutcomeAllow, ID: id, Handle: handle}
		return nil
	}
	q.mu.Unlock()
	q.notifyResolved(expired)
	return fmt.Errorf("unknown decision")
}
func (q *Queue) watchExecution(id string, handle executor.Handle) {
	<-handle.Done()
	res := handle.Result()
	q.logExecutionResult(id, res)
	q.mu.Lock()
	delete(q.running, id)
	q.runningOrder = filterRunningOrder(q.runningOrder, q.running)
	q.signalRunningChangedLocked()
	q.mu.Unlock()
}

func (q *Queue) signalRunningChangedLocked() {
	close(q.runningChanged)
	q.runningChanged = make(chan struct{})
}

func (q *Queue) Cancel(id string) bool {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return false
	}
	now := q.now()
	expired := q.expireLocked(now)
	item, ok := q.pending[id]
	if !ok {
		q.mu.Unlock()
		q.notifyResolved(expired)
		return false
	}
	delete(q.pending, id)
	q.pendingOrder = filterOrder(q.pendingOrder, q.pending)
	item.outcome <- Outcome{Kind: OutcomeCanceled, ID: id}
	q.logDecisionLocked(id, "canceled", "", "", now)
	q.mu.Unlock()
	q.notifyResolved(expired)
	q.notifyResolved([]resolvedEvent{{
		entry:      item.entry,
		resolution: Resolution{Kind: OutcomeCanceled, At: now},
	}})
	return true
}

func (q *Queue) Interrupt(id string, sig Signal) error {
	q.mu.Lock()
	run, ok := q.running[id]
	if !ok {
		q.mu.Unlock()
		return ErrNotRunning
	}
	now := q.now()
	handle := run.handle
	q.mu.Unlock()

	err := handle.Interrupt(sig)
	result := "sent"
	if err != nil {
		if errors.Is(err, executor.ErrFinished) {
			result = "already finished"
		} else {
			result = "failed: " + err.Error()
		}
	}
	q.mu.Lock()
	q.logInterruptLocked(id, sig, result, now)
	q.mu.Unlock()
	if errors.Is(err, executor.ErrFinished) {
		return ErrNotRunning
	}
	return err
}

func (q *Queue) Pending() []Entry {
	q.mu.Lock()
	var expired []resolvedEvent
	if !q.closed {
		expired = q.expireLocked(q.now())
	}
	out := make([]Entry, 0, len(q.pendingOrder))
	for _, id := range q.pendingOrder {
		if item, ok := q.pending[id]; ok {
			out = append(out, item.entry)
		}
	}
	q.mu.Unlock()
	q.notifyResolved(expired)
	return out
}

func (q *Queue) Running() []Entry {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]Entry, 0, len(q.runningOrder))
	for _, id := range q.runningOrder {
		if run, ok := q.running[id]; ok {
			entry := run.entry
			snapshot := run.handle.OutputSnapshot()
			entry.Output = snapshot.Events
			entry.OutputDroppedBytes = snapshot.DroppedBytes
			out = append(out, entry)
		}
	}
	return out
}

// Shutdown rejects all pending requests, interrupts running commands with
// SIGINT, and sends SIGKILL to anything still running after grace.
func (q *Queue) Shutdown(grace time.Duration) {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return
	}
	q.closed = true
	now := q.now()
	var resolved []resolvedEvent
	for _, id := range q.pendingOrder {
		item, ok := q.pending[id]
		if !ok {
			continue
		}
		delete(q.pending, id)
		reason := "purrmit が終了したため拒否しました"
		item.outcome <- Outcome{Kind: OutcomeDeny, ID: id, Reason: reason}
		q.logDecisionLocked(id, "denied", reason, "", now)
		resolved = append(resolved, resolvedEvent{
			entry:      item.entry,
			resolution: Resolution{Kind: OutcomeDeny, Reason: reason, At: now},
		})
	}
	q.pendingOrder = nil
	ids := append([]string(nil), q.runningOrder...)
	q.mu.Unlock()
	q.notifyResolved(resolved)

	for _, id := range ids {
		_ = q.interruptForShutdown(id, SignalINT)
	}
	if grace > 0 && q.waitRunningEmpty(grace) {
		return
	}
	ids = q.currentRunningIDs()
	for _, id := range ids {
		_ = q.interruptForShutdown(id, SignalKILL)
	}
	if grace > 0 {
		q.waitRunningEmpty(grace)
	}
}

func (q *Queue) interruptForShutdown(id string, sig Signal) error {
	q.mu.Lock()
	run, ok := q.running[id]
	if !ok {
		q.mu.Unlock()
		return ErrNotRunning
	}
	handle := run.handle
	now := q.now()
	q.mu.Unlock()
	err := handle.Interrupt(sig)
	result := "sent"
	if err != nil {
		if errors.Is(err, executor.ErrFinished) {
			result = "already finished"
		} else {
			result = "failed: " + err.Error()
		}
	}
	q.mu.Lock()
	q.logInterruptLocked(id, sig, result, now)
	q.mu.Unlock()
	return err
}

func (q *Queue) currentRunningIDs() []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	return append([]string(nil), q.runningOrder...)
}

func (q *Queue) waitRunningEmpty(timeout time.Duration) bool {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		q.mu.Lock()
		n := len(q.running)
		changed := q.runningChanged
		q.mu.Unlock()
		if n == 0 {
			return true
		}
		select {
		case <-changed:
		case <-timer.C:
			return false
		}
	}
}

func filterOrder(order []string, set map[string]*pendingItem) []string {
	out := order[:0]
	for _, id := range order {
		if _, ok := set[id]; ok {
			out = append(out, id)
		}
	}
	return out
}

func filterOrderMap(order []string, set map[string]*runningItem) []string {
	out := order[:0]
	for _, id := range order {
		if _, ok := set[id]; ok {
			out = append(out, id)
		}
	}
	return out
}

// filterOrder is also used for running maps; keep separate conversion helper.
func filterRunningOrder(order []string, set map[string]*runningItem) []string {
	return filterOrderMap(order, set)
}

func (q *Queue) logRequestLocked(e Entry) {
	if q.opts.Audit == nil {
		return
	}
	_ = q.opts.Audit.Log(audit.RequestRecord{
		Type:           "request",
		Time:           audit.TimeString(e.ReceivedAt),
		ID:             e.ID,
		NodeName:       e.Peer.NodeName,
		NodeTags:       append([]string(nil), e.Peer.Tags...),
		RemoteIP:       e.Peer.IP,
		KeyFingerprint: e.Peer.KeyFingerprint,
		KeyComment:     e.Peer.KeyComment,
		Target:         e.TargetName,
		Cwd:            e.Cwd,
		Kind:           e.Kind,
		Command:        auditCommand(e),
		Path:           e.Path,
		ExpectedSHA256: e.ExpectedSHA256,
		ContentSHA256:  contentSHA256(e),
		ContentBytes:   contentBytes(e),
		PatchSHA256:    patchSHA256(e),
		PatchBytes:     patchBytes(e),
		Mode:           auditMode(e),
		Explanation:    e.Explanation,
		TimeoutSec:     e.TimeoutSec,
		Digest:         e.Digest,
	})
}

func (q *Queue) logDecisionLocked(id, decision, reason, question string, at time.Time) {
	if q.opts.Audit == nil {
		return
	}
	_ = q.opts.Audit.Log(audit.DecisionRecord{
		Type:     "decision",
		Time:     audit.TimeString(at),
		ID:       id,
		Decision: decision,
		Reason:   reason,
		Question: question,
	})
}

func (q *Queue) logInterruptLocked(id string, sig Signal, result string, at time.Time) {
	if q.opts.Audit == nil {
		return
	}
	_ = q.opts.Audit.Log(audit.InterruptRecord{
		Type:   "interrupt",
		Time:   audit.TimeString(at),
		ID:     id,
		Signal: sig.String(),
		Result: result,
	})
}

func (q *Queue) logExecutionResult(id string, res executor.Result) {
	if q.opts.Audit == nil {
		return
	}
	code := res.Code
	errMsg := ""
	if res.Err != nil {
		errMsg = res.Err.Error()
	}
	_ = q.opts.Audit.Log(audit.ExecutionRecord{
		Type:      "execution",
		ID:        id,
		StartTime: audit.TimeString(res.StartedAt),
		EndTime:   audit.TimeString(res.EndedAt),
		ExitCode:  &code,
		TimedOut:  res.TimedOut,
		Error:     errMsg,
	})
}

func (q *Queue) logExecutionError(id string, at time.Time, err error) {
	if q.opts.Audit == nil {
		return
	}
	_ = q.opts.Audit.Log(audit.ExecutionRecord{
		Type:      "execution",
		ID:        id,
		StartTime: audit.TimeString(at),
		EndTime:   audit.TimeString(at),
		Error:     err.Error(),
	})
}

// auditCommand returns the command text for the audit log. File
// commands have no shell command; their path and content hash are
// logged in their own fields instead of a synthesized command string.
func auditCommand(e Entry) string {
	if protocol.IsFileKind(e.Kind) {
		return ""
	}
	return e.Command
}

func contentSHA256(e Entry) string {
	if e.Kind != protocol.KindCreate {
		return ""
	}
	return protocol.Snapshot{Kind: e.Kind, Content: e.Content}.ContentSHA256()
}

func contentBytes(e Entry) int {
	if e.Kind != protocol.KindCreate {
		return 0
	}
	return len(e.Content)
}

func patchSHA256(e Entry) string {
	if e.Kind != protocol.KindEdit {
		return ""
	}
	return protocol.Snapshot{Kind: e.Kind, Patch: e.Patch}.PatchSHA256()
}

func patchBytes(e Entry) int {
	if e.Kind != protocol.KindEdit {
		return 0
	}
	return len(e.Patch)
}

func auditMode(e Entry) string {
	if e.Kind != protocol.KindCreate {
		return ""
	}
	return fmt.Sprintf("%04o", e.Mode)
}
