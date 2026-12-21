package approval

import (
	"bufio"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nananek/purrmit/internal/audit"
	"github.com/nananek/purrmit/internal/config"
	"github.com/nananek/purrmit/internal/executor"
	"github.com/nananek/purrmit/internal/protocol"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type fakeHandle struct {
	out     chan executor.OutputEvent
	done    chan struct{}
	once    sync.Once
	mu      sync.Mutex
	result  executor.Result
	signals []executor.Signal
	intErr  error
	onInt   func(Signal)
	snap    executor.OutputSnapshot
}

func newFakeHandle() *fakeHandle {
	return &fakeHandle{
		out:  make(chan executor.OutputEvent, 8),
		done: make(chan struct{}),
	}
}

func (h *fakeHandle) Output() <-chan executor.OutputEvent { return h.out }
func (h *fakeHandle) OutputSnapshot() executor.OutputSnapshot {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.snap
}
func (h *fakeHandle) Done() <-chan struct{} { return h.done }
func (h *fakeHandle) Result() executor.Result {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.result
}
func (h *fakeHandle) Interrupt(sig Signal) error {
	h.mu.Lock()
	if h.intErr != nil {
		err := h.intErr
		h.mu.Unlock()
		return err
	}
	h.signals = append(h.signals, sig)
	cb := h.onInt
	h.mu.Unlock()
	if cb != nil {
		cb(sig)
	}
	return nil
}
func (h *fakeHandle) finish(code int, timedOut bool) {
	h.once.Do(func() {
		h.mu.Lock()
		h.result = executor.Result{Code: code, TimedOut: timedOut, StartedAt: time.Now(), EndedAt: time.Now()}
		h.mu.Unlock()
		close(h.out)
		close(h.done)
	})
}
func (h *fakeHandle) signalList() []Signal {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]Signal(nil), h.signals...)
}

func testSubmission(id string) Submission {
	return Submission{
		ID: id,
		Snapshot: protocol.Snapshot{
			Explanation: "テストの説明",
			Target:      "local",
			Command:     "echo hi",
			Cwd:         "/tmp",
			TimeoutSec:  30,
		},
		Digest: "digest-" + id,
		Peer: PeerInfo{
			NodeName:       "muse.example.ts.net",
			Tags:           []string{"tag:muse-agent"},
			IP:             "100.64.0.2",
			KeyFingerprint: "SHA256:abc",
			KeyComment:     "muse",
		},
		Target:       config.Target{Type: "local"},
		EffectiveCwd: "/tmp",
		ExecCommand:  "echo hi",
	}
}

func newQueueForTest(t *testing.T, clock *fakeClock, start func(Submission) (executor.Handle, error)) (*Queue, *audit.Logger, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.jsonl")
	logger, err := audit.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = logger.Close() })
	if start == nil {
		start = func(Submission) (executor.Handle, error) {
			return newFakeHandle(), nil
		}
	}
	q := New(Options{
		MaxPending:      4,
		ApprovalTimeout: 600 * time.Second,
		Now:             clock.Now,
		Start:           start,
		Audit:           logger,
	})
	return q, logger, path
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition was not met in time")
}

func readAuditRecords(t *testing.T, path string) []map[string]any {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []map[string]any
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 1024*1024)
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatal(err)
		}
		out = append(out, m)
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestSubmitAllowInterruptFinishAndAudit(t *testing.T) {
	clock := newFakeClock()
	var mu sync.Mutex
	var started Submission
	handle := newFakeHandle()
	start := func(sub Submission) (executor.Handle, error) {
		mu.Lock()
		started = sub
		mu.Unlock()
		return handle, nil
	}
	q, _, auditPath := newQueueForTest(t, clock, start)

	pending, err := q.Submit(testSubmission("id1"))
	if err != nil {
		t.Fatal(err)
	}
	if pending.ID != "id1" || !pending.ExpiresAt.Equal(clock.Now().Add(600*time.Second)) {
		t.Fatalf("pending = %+v", pending)
	}
	list := q.Pending()
	if len(list) != 1 {
		t.Fatalf("pending len = %d", len(list))
	}
	e := list[0]
	if e.Explanation != "テストの説明" || e.TargetName != "local" || e.Command != "echo hi" || e.Cwd != "/tmp" {
		t.Fatalf("entry = %+v", e)
	}
	if e.Peer.NodeName != "muse.example.ts.net" || len(e.Peer.Tags) != 1 {
		t.Fatalf("peer = %+v", e.Peer)
	}

	if err := q.Decide("id1", DecisionAllow, ""); err != nil {
		t.Fatalf("Decide: %v", err)
	}
	outcome := <-pending.Outcome
	if outcome.Kind != OutcomeAllow || outcome.Handle != handle {
		t.Fatalf("outcome = %+v", outcome)
	}
	mu.Lock()
	if started.ID != "id1" || started.ExecCommand != "echo hi" || started.Snapshot.Explanation != "テストの説明" {
		t.Fatalf("started submission = %+v", started)
	}
	mu.Unlock()
	if len(q.Pending()) != 0 {
		t.Fatal("pending should be empty")
	}
	if running := q.Running(); len(running) != 1 || running[0].ID != "id1" {
		t.Fatalf("running = %+v", running)
	}

	if err := q.Interrupt("unknown", SignalINT); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("unknown interrupt = %v", err)
	}
	if err := q.Interrupt("id1", SignalINT); err != nil {
		t.Fatalf("Interrupt: %v", err)
	}
	if got := handle.signalList(); len(got) != 1 || got[0] != SignalINT {
		t.Fatalf("signals = %v", got)
	}

	handle.finish(0, false)
	waitFor(t, time.Second, func() bool { return len(q.Running()) == 0 })
	recs := readAuditRecords(t, auditPath)
	types := make([]string, 0, len(recs))
	for _, r := range recs {
		types = append(types, r["type"].(string))
	}
	joined := strings.Join(types, ",")
	for _, want := range []string{"request", "decision", "interrupt", "execution"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("audit missing %s: %v", want, types)
		}
	}
	for _, r := range recs {
		if r["type"] == "request" {
			if r["command"] != "echo hi" || r["explanation"] != "テストの説明" || r["digest"] != "digest-id1" {
				t.Fatalf("request record = %v", r)
			}
		}
		if r["type"] == "decision" && r["decision"] != "approved" {
			t.Fatalf("decision record = %v", r)
		}
		if r["type"] == "interrupt" && (r["signal"] != "SIGINT" || r["result"] != "sent") {
			t.Fatalf("interrupt record = %v", r)
		}
		if r["type"] == "execution" && (r["exit_code"] != float64(0) || r["timed_out"] != false) {
			t.Fatalf("execution record = %v", r)
		}
	}
	if err := q.Interrupt("id1", SignalINT); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("interrupt after finish = %v", err)
	}
}

func TestDenyAndQuestionSingleUse(t *testing.T) {
	clock := newFakeClock()
	startCalls := 0
	start := func(Submission) (executor.Handle, error) {
		startCalls++
		return newFakeHandle(), nil
	}
	q, _, auditPath := newQueueForTest(t, clock, start)

	p, err := q.Submit(testSubmission("deny1"))
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Decide("deny1", DecisionDeny, ""); err != nil {
		t.Fatal(err)
	}
	out := <-p.Outcome
	if out.Kind != OutcomeDeny || out.Reason != "" {
		t.Fatalf("outcome = %+v", out)
	}
	if err := q.Decide("deny1", DecisionAllow, ""); !errors.Is(err, ErrNotPending) {
		t.Fatalf("second decision = %v", err)
	}
	if q.Cancel("deny1") {
		t.Fatal("cancel after deny should be false")
	}
	if startCalls != 0 {
		t.Fatal("deny must not start")
	}

	p2, err := q.Submit(testSubmission("q1"))
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Decide("q1", DecisionQuestion, "なぜ必要ですか？"); err != nil {
		t.Fatal(err)
	}
	out2 := <-p2.Outcome
	if out2.Kind != OutcomeQuestion || out2.Question != "なぜ必要ですか？" {
		t.Fatalf("outcome = %+v", out2)
	}
	if err := q.Decide("q1", DecisionAllow, ""); !errors.Is(err, ErrNotPending) {
		t.Fatalf("allow after question = %v", err)
	}
	if startCalls != 0 {
		t.Fatal("question must not start")
	}
	recs := readAuditRecords(t, auditPath)
	var decisions []string
	for _, r := range recs {
		if r["type"] == "decision" {
			decisions = append(decisions, r["decision"].(string))
			if r["decision"] == "denied" {
				if _, ok := r["reason"]; ok {
					t.Fatalf("user deny audit record has reason: %v", r)
				}
			}
		}
	}
	if len(decisions) != 2 || decisions[0] != "denied" || decisions[1] != "question" {
		t.Fatalf("decisions = %v", decisions)
	}
}

func TestDecisionTextValidation(t *testing.T) {
	clock := newFakeClock()
	q, _, _ := newQueueForTest(t, clock, nil)
	if _, err := q.Submit(testSubmission("id")); err != nil {
		t.Fatal(err)
	}
	if err := q.Decide("id", DecisionAllow, "text"); !errors.Is(err, ErrInvalidText) {
		t.Fatalf("allow with text = %v", err)
	}
	if err := q.Decide("id", DecisionQuestion, "   "); !errors.Is(err, ErrInvalidText) {
		t.Fatalf("blank question = %v", err)
	}
	if err := q.Decide("id", DecisionQuestion, "a\nb"); !errors.Is(err, ErrInvalidText) {
		t.Fatalf("multiline question = %v", err)
	}
	if err := q.Decide("id", DecisionQuestion, strings.Repeat("a", 4097)); !errors.Is(err, ErrInvalidText) {
		t.Fatalf("long question = %v", err)
	}
	if err := q.Decide("id", DecisionDeny, "理由"); !errors.Is(err, ErrInvalidText) {
		t.Fatalf("deny with text = %v", err)
	}
	if len(q.Pending()) != 1 {
		t.Fatal("invalid decisions must leave the request pending")
	}
	if err := q.Decide("id", DecisionDeny, ""); err != nil {
		t.Fatalf("empty deny should be allowed: %v", err)
	}
}

func TestTimeoutUsesFakeClock(t *testing.T) {
	clock := newFakeClock()
	q, _, auditPath := newQueueForTest(t, clock, nil)
	p, err := q.Submit(testSubmission("t1"))
	if err != nil {
		t.Fatal(err)
	}
	clock.Advance(599 * time.Second)
	q.Expire()
	if len(q.Pending()) != 1 {
		t.Fatal("request expired too early")
	}
	clock.Advance(time.Second)
	q.Expire()
	out := <-p.Outcome
	if out.Kind != OutcomeTimeout || out.ID != "t1" {
		t.Fatalf("outcome = %+v", out)
	}
	if len(q.Pending()) != 0 {
		t.Fatal("expired request still pending")
	}
	if err := q.Decide("t1", DecisionAllow, ""); !errors.Is(err, ErrNotPending) {
		t.Fatalf("expired decision = %v", err)
	}
	recs := readAuditRecords(t, auditPath)
	found := false
	for _, r := range recs {
		if r["type"] == "decision" && r["decision"] == "timeout" {
			found = true
		}
	}
	if !found {
		t.Fatalf("timeout decision not audited: %v", recs)
	}
}

func TestCancelPendingAndRunning(t *testing.T) {
	clock := newFakeClock()
	handle := newFakeHandle()
	q, _, _ := newQueueForTest(t, clock, func(Submission) (executor.Handle, error) { return handle, nil })
	p, err := q.Submit(testSubmission("c1"))
	if err != nil {
		t.Fatal(err)
	}
	if !q.Cancel("c1") {
		t.Fatal("Cancel pending returned false")
	}
	out := <-p.Outcome
	if out.Kind != OutcomeCanceled {
		t.Fatalf("outcome = %+v", out)
	}
	if q.Cancel("c1") {
		t.Fatal("second Cancel returned true")
	}
	if err := q.Decide("c1", DecisionAllow, ""); !errors.Is(err, ErrNotPending) {
		t.Fatalf("decide after cancel = %v", err)
	}

	p2, err := q.Submit(testSubmission("c2"))
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Decide("c2", DecisionAllow, ""); err != nil {
		t.Fatal(err)
	}
	<-p2.Outcome
	if q.Cancel("c2") {
		t.Fatal("Cancel running should return false")
	}
	if got := handle.signalList(); len(got) != 0 {
		t.Fatalf("Cancel running must not signal: %v", got)
	}
	handle.finish(0, false)
	waitFor(t, time.Second, func() bool { return len(q.Running()) == 0 })
}

func TestMaxPendingAndIDCollision(t *testing.T) {
	clock := newFakeClock()
	q, _, _ := newQueueForTest(t, clock, nil)
	q.opts.MaxPending = 1
	p, err := q.Submit(testSubmission("a"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.Submit(testSubmission("b")); !errors.Is(err, ErrBusy) {
		t.Fatalf("expected ErrBusy, got %v", err)
	}
	if _, err := q.Submit(testSubmission("a")); !errors.Is(err, ErrBusy) {
		t.Fatalf("expected ErrBusy for duplicate while full, got %v", err)
	}
	if err := q.Decide("a", DecisionDeny, ""); err != nil {
		t.Fatal(err)
	}
	<-p.Outcome
	if _, err := q.Submit(testSubmission("a")); err != nil {
		t.Fatalf("reuse ID after finish should be allowed here: %v", err)
	}
}

func TestConcurrentDecisionIsSingleUse(t *testing.T) {
	clock := newFakeClock()
	startCalls := 0
	var mu sync.Mutex
	q, _, _ := newQueueForTest(t, clock, func(Submission) (executor.Handle, error) {
		mu.Lock()
		startCalls++
		mu.Unlock()
		return newFakeHandle(), nil
	})
	p, err := q.Submit(testSubmission("race"))
	if err != nil {
		t.Fatal(err)
	}
	decisions := []Decision{DecisionAllow, DecisionDeny, DecisionQuestion, DecisionAllow, DecisionDeny}
	var wg sync.WaitGroup
	errs := make([]error, len(decisions))
	for i, d := range decisions {
		wg.Add(1)
		go func(i int, d Decision) {
			defer wg.Done()
			text := ""
			if d == DecisionQuestion {
				text = "質問"
			}
			errs[i] = q.Decide("race", d, text)
		}(i, d)
	}
	wg.Wait()
	successes := 0
	for _, e := range errs {
		if e == nil {
			successes++
		} else if !errors.Is(e, ErrNotPending) {
			t.Fatalf("unexpected error: %v", e)
		}
	}
	if successes != 1 {
		t.Fatalf("successful decisions = %d, want 1", successes)
	}
	out := <-p.Outcome
	if out.Kind == OutcomeAllow {
		time.Sleep(20 * time.Millisecond)
		mu.Lock()
		calls := startCalls
		mu.Unlock()
		if calls != 1 {
			t.Fatalf("start calls = %d, want 1", calls)
		}
		if out.Handle != nil {
			// Finish the running handle so no goroutine lingers.
			if h, ok := out.Handle.(*fakeHandle); ok {
				h.finish(0, false)
			}
		}
	} else {
		mu.Lock()
		calls := startCalls
		mu.Unlock()
		if calls != 0 {
			t.Fatalf("start calls = %d, want 0", calls)
		}
	}
}

func TestStartError(t *testing.T) {
	clock := newFakeClock()
	q, _, auditPath := newQueueForTest(t, clock, func(Submission) (executor.Handle, error) {
		return nil, errors.New("start failed")
	})
	p, err := q.Submit(testSubmission("e1"))
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Decide("e1", DecisionAllow, ""); err != nil {
		t.Fatal(err)
	}
	out := <-p.Outcome
	if out.Kind != OutcomeStartError || out.Err == nil {
		t.Fatalf("outcome = %+v", out)
	}
	if len(q.Running()) != 0 || len(q.Pending()) != 0 {
		t.Fatal("failed start must not remain in queues")
	}
	recs := readAuditRecords(t, auditPath)
	found := false
	for _, r := range recs {
		if r["type"] == "execution" && r["error"] == "start failed" {
			found = true
		}
	}
	if !found {
		t.Fatalf("start failure not audited: %v", recs)
	}
}

func TestShutdownDeniesPendingAndSignalsRunning(t *testing.T) {
	clock := newFakeClock()
	handle := newFakeHandle()
	q, _, auditPath := newQueueForTest(t, clock, func(Submission) (executor.Handle, error) { return handle, nil })

	pendingReq, err := q.Submit(testSubmission("p1"))
	if err != nil {
		t.Fatal(err)
	}
	runOut, err := q.Submit(testSubmission("r1"))
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Decide("r1", DecisionAllow, ""); err != nil {
		t.Fatal(err)
	}
	<-runOut.Outcome
	if len(q.Running()) != 1 {
		t.Fatal("expected running request")
	}

	shutdownDone := make(chan struct{})
	go func() {
		q.Shutdown(60 * time.Millisecond)
		close(shutdownDone)
	}()

	out := <-pendingReq.Outcome
	if out.Kind != OutcomeDeny || out.Reason == "" {
		t.Fatalf("pending outcome = %+v", out)
	}
	waitFor(t, time.Second, func() bool {
		sigs := handle.signalList()
		return len(sigs) >= 1 && sigs[0] == SignalINT
	})
	select {
	case <-shutdownDone:
		t.Fatal("Shutdown returned before SIGKILL grace")
	default:
	}
	waitFor(t, time.Second, func() bool {
		sigs := handle.signalList()
		return len(sigs) >= 2 && sigs[1] == SignalKILL
	})
	handle.finish(137, false)
	select {
	case <-shutdownDone:
	case <-time.After(time.Second):
		t.Fatal("Shutdown did not return after handle finished")
	}
	if _, err := q.Submit(testSubmission("after")); !errors.Is(err, ErrClosed) {
		t.Fatalf("Submit after Shutdown = %v", err)
	}
	recs := readAuditRecords(t, auditPath)
	var interrupts []string
	for _, r := range recs {
		if r["type"] == "interrupt" {
			interrupts = append(interrupts, r["signal"].(string))
		}
		if r["type"] == "decision" && r["id"] == "p1" && r["decision"] != "denied" {
			t.Fatalf("pending shutdown decision = %v", r)
		}
	}
	if len(interrupts) < 2 || interrupts[0] != "SIGINT" || interrupts[1] != "SIGKILL" {
		t.Fatalf("interrupt audit = %v", interrupts)
	}
}

func TestRunningEntryCarriesOutputSnapshot(t *testing.T) {
	clock := newFakeClock()
	handle := newFakeHandle()
	handle.snap = executor.OutputSnapshot{
		Events: []executor.OutputEvent{
			{Stream: executor.StreamStdout, Data: []byte("hello\n")},
			{Stream: executor.StreamStderr, Data: []byte("oops\n")},
		},
		DroppedBytes: 123,
	}
	q, _, _ := newQueueForTest(t, clock, func(Submission) (executor.Handle, error) {
		return handle, nil
	})
	pending, err := q.Submit(testSubmission("id1"))
	if err != nil {
		t.Fatal(err)
	}
	if got := q.Pending(); len(got) != 1 || len(got[0].Output) != 0 {
		t.Fatalf("pending entry should not carry output: %+v", got)
	}
	if err := q.Decide("id1", DecisionAllow, ""); err != nil {
		t.Fatal(err)
	}
	<-pending.Outcome
	running := q.Running()
	if len(running) != 1 {
		t.Fatalf("running = %+v", running)
	}
	if len(running[0].Output) != 2 || string(running[0].Output[0].Data) != "hello\n" ||
		running[0].Output[1].Stream != executor.StreamStderr ||
		running[0].OutputDroppedBytes != 123 {
		t.Fatalf("running output = %+v dropped=%d", running[0].Output, running[0].OutputDroppedBytes)
	}
	handle.finish(0, false)
	waitFor(t, time.Second, func() bool { return len(q.Running()) == 0 })
}
