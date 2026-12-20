package sshserver

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nananek/purrmit/internal/approval"
	"github.com/nananek/purrmit/internal/config"
	"github.com/nananek/purrmit/internal/executor"
	"github.com/nananek/purrmit/internal/fileop"
	"github.com/nananek/purrmit/internal/protocol"
	"github.com/nananek/purrmit/internal/tailnet"
	"golang.org/x/crypto/ssh"
)

type fakeVerifier struct {
	mu   sync.Mutex
	info tailnet.PeerInfo
	err  error
}

func (f *fakeVerifier) Verify(context.Context, net.Addr) (tailnet.PeerInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return tailnet.PeerInfo{}, f.err
	}
	return f.info, nil
}

type testEnv struct {
	t          *testing.T
	listener   net.Listener
	queue      *approval.Queue
	server     *Server
	clientKey  ssh.Signer
	otherKey   ssh.Signer
	verifier   *fakeVerifier
	policyMu   sync.Mutex
	policy     func(*approval.Queue)
	stopExpire chan struct{}
}

func newTestEnv(t *testing.T, approvalTimeout time.Duration, maxPending int) *testEnv {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	hostKey, err := LoadOrCreateHostKey(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_, clientPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	clientKey, err := ssh.NewSignerFromKey(clientPriv)
	if err != nil {
		t.Fatal(err)
	}
	_, otherPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	otherKey, err := ssh.NewSignerFromKey(otherPriv)
	if err != nil {
		t.Fatal(err)
	}
	if approvalTimeout <= 0 {
		approvalTimeout = 600 * time.Second
	}
	if maxPending <= 0 {
		maxPending = 4
	}
	env := &testEnv{
		t:          t,
		listener:   ln,
		clientKey:  clientKey,
		otherKey:   otherKey,
		verifier:   &fakeVerifier{info: tailnet.PeerInfo{NodeName: "muse.example.ts.net", Tags: []string{"tag:muse-agent"}, IP: "100.64.0.2"}},
		stopExpire: make(chan struct{}),
	}
	runner := executor.NewRunner()
	env.queue = approval.New(approval.Options{
		MaxPending:      maxPending,
		ApprovalTimeout: approvalTimeout,
		Now:             time.Now,
		Start: func(sub approval.Submission) (executor.Handle, error) {
			if protocol.IsFileKind(sub.Snapshot.Kind) {
				return fileop.Start(fileop.Spec{
					TargetName: sub.Snapshot.Target,
					Target:     sub.Target,
					Snapshot:   sub.Snapshot,
					Cwd:        sub.EffectiveCwd,
					Timeout:    time.Duration(sub.Snapshot.TimeoutSec) * time.Second,
				})
			}
			return runner.Start(executor.Spec{
				TargetName: sub.Snapshot.Target,
				Target:     sub.Target,
				Command:    sub.ExecCommand,
				Cwd:        sub.EffectiveCwd,
				Timeout:    time.Duration(sub.Snapshot.TimeoutSec) * time.Second,
			})
		},
		OnNewPending: func(approval.Entry) {
			env.policyMu.Lock()
			p := env.policy
			env.policyMu.Unlock()
			if p != nil {
				p(env.queue)
			}
		},
	})
	go func() {
		tick := time.NewTicker(5 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-env.stopExpire:
				return
			case <-tick.C:
				env.queue.Expire()
			}
		}
	}()
	srv, err := New(Config{
		Listener:              ln,
		Verifier:              env.verifier,
		HostKey:               hostKey,
		AuthorizedKeys:        []AuthorizedKey{{Key: clientKey.PublicKey(), Comment: "muse-test-key"}},
		SSHUser:               "agent",
		MaxConnections:        8,
		Targets:               map[string]config.Target{"local": {Type: "local"}},
		DefaultExecTimeoutSec: 30,
		MaxExecTimeoutSec:     300,
		Queue:                 env.queue,
		AuthTimeout:           2 * time.Second,
		RequestTimeout:        2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	env.server = srv
	go func() { _ = srv.Serve(context.Background()) }()
	t.Cleanup(func() {
		env.queue.Shutdown(200 * time.Millisecond)
		_ = srv.Close()
		close(env.stopExpire)
	})
	return env
}

func (e *testEnv) setPolicy(p func(*approval.Queue)) {
	e.policyMu.Lock()
	e.policy = p
	e.policyMu.Unlock()
}

func decidePendingOnce(q *approval.Queue, d approval.Decision, text string) {
	go func() {
		for i := 0; i < 500; i++ {
			pend := q.Pending()
			if len(pend) > 0 {
				id := pend[len(pend)-1].ID
				err := q.Decide(id, d, text)
				if err == nil || errors.Is(err, approval.ErrNotPending) {
					return
				}
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()
}

func (e *testEnv) clientConfig(user string, key ssh.Signer) *ssh.ClientConfig {
	return &ssh.ClientConfig{
		User:            user,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(key)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         3 * time.Second,
	}
}

func (e *testEnv) dial() (*ssh.Client, error) {
	return ssh.Dial("tcp", e.listener.Addr().String(), e.clientConfig("agent", e.clientKey))
}

func mustDial(t *testing.T, env *testEnv) *ssh.Client {
	t.Helper()
	client, err := env.dial()
	if err != nil {
		t.Fatalf("ssh.Dial: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

type eventRecord map[string]any

func decodeEvents(t *testing.T, raw []byte) []eventRecord {
	t.Helper()
	var out []eventRecord
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 1024*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("invalid event JSON %q: %v", line, err)
		}
		out = append(out, m)
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func eventNames(events []eventRecord) []string {
	out := make([]string, 0, len(events))
	for _, ev := range events {
		out = append(out, ev["event"].(string))
	}
	return out
}

func runRequest(t *testing.T, client *ssh.Client, body string) ([]eventRecord, int) {
	return runExec(t, client, "request", body)
}

func runExec(t *testing.T, client *ssh.Client, execName, body string) ([]eventRecord, int) {
	t.Helper()
	session, err := client.NewSession()
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer session.Close()
	stdout, err := session.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	session.Stdin = strings.NewReader(body)
	if err := session.Start(execName); err != nil {
		t.Fatalf("Start %s: %v", execName, err)
	}
	raw, err := io.ReadAll(stdout)
	if err != nil {
		t.Fatalf("read session output: %v", err)
	}
	waitErr := session.Wait()
	code := 0
	if waitErr != nil {
		var exitErr *ssh.ExitError
		if errors.As(waitErr, &exitErr) {
			code = exitErr.ExitStatus()
		} else {
			t.Fatalf("session.Wait: %v", waitErr)
		}
	}
	return decodeEvents(t, raw), code
}

func requestJSON(explanation, target, command, cwd string) string {
	m := map[string]any{
		"explanation": explanation,
		"target":      target,
		"command":     command,
	}
	if cwd != "" {
		m["cwd"] = cwd
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func findEvent(events []eventRecord, name string) eventRecord {
	for _, ev := range events {
		if ev["event"] == name {
			return ev
		}
	}
	return nil
}

func TestSSHAllowExecStreamsEventsAndExitStatus(t *testing.T) {
	env := newTestEnv(t, 0, 0)
	env.setPolicy(func(q *approval.Queue) { decidePendingOnce(q, approval.DecisionAllow, "") })
	client := mustDial(t, env)
	events, status := runRequest(t, client, requestJSON("出力を確認します", "local", `printf out; printf err >&2; exit 3`, t.TempDir()))
	if status != 3 {
		t.Fatalf("exit status = %d, want 3", status)
	}
	names := eventNames(events)
	if len(names) < 5 || names[0] != "pending" || names[1] != "approved" || names[len(names)-1] != "exit" {
		t.Fatalf("unexpected event sequence: %v", names)
	}
	pend := events[0]
	if len(pend["id"].(string)) != 32 {
		t.Fatalf("pending id = %v", pend["id"])
	}
	if pend["guide"] != protocol.ShortGuide {
		t.Fatalf("pending guide = %v", pend["guide"])
	}
	if _, err := time.Parse(time.RFC3339, pend["expires_at"].(string)); err != nil {
		t.Fatalf("expires_at = %v: %v", pend["expires_at"], err)
	}
	out := findEvent(events, "stdout")
	errEv := findEvent(events, "stderr")
	if out == nil || errEv == nil {
		t.Fatalf("missing stdout/stderr: %v", names)
	}
	gotOut, _ := base64.StdEncoding.DecodeString(out["data"].(string))
	gotErr, _ := base64.StdEncoding.DecodeString(errEv["data"].(string))
	if string(gotOut) != "out" || string(gotErr) != "err" {
		t.Fatalf("stdout=%q stderr=%q", gotOut, gotErr)
	}
	exitEv := findEvent(events, "exit")
	if exitEv["code"] != float64(3) || exitEv["timed_out"] != false {
		t.Fatalf("exit event = %v", exitEv)
	}
}

func TestSSHDenyQuestionAndTimeoutDoNotRun(t *testing.T) {
	cases := []struct {
		name       string
		policy     func(*approval.Queue)
		decision   approval.Decision
		text       string
		wantEvent  string
		timeout    time.Duration
		wantReason string
	}{
		{name: "deny", decision: approval.DecisionDeny, text: "やめましょう", wantEvent: "denied", wantReason: "やめましょう"},
		{name: "question", decision: approval.DecisionQuestion, text: "なぜ必要ですか？", wantEvent: "question", wantReason: "なぜ必要ですか？"},
		{name: "timeout", timeout: 80 * time.Millisecond, wantEvent: "timeout"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t, tc.timeout, 0)
			if tc.decision != 0 {
				d, text := tc.decision, tc.text
				env.setPolicy(func(q *approval.Queue) { decidePendingOnce(q, d, text) })
			}
			client := mustDial(t, env)
			dir := t.TempDir()
			marker := filepath.Join(dir, "marker")
			events, status := runRequest(t, client, requestJSON("マーカーを作ります", "local", "echo ran > "+marker, dir))
			if status != 1 {
				t.Fatalf("exit status = %d, want 1", status)
			}
			ev := findEvent(events, tc.wantEvent)
			if ev == nil {
				t.Fatalf("missing %s event: %v", tc.wantEvent, eventNames(events))
			}
			if tc.wantEvent == "denied" && ev["reason"] != tc.wantReason {
				t.Fatalf("denied reason = %v", ev["reason"])
			}
			if tc.wantEvent == "question" && ev["question"] != tc.wantReason {
				t.Fatalf("question = %v", ev["question"])
			}
			if tc.wantEvent == "timeout" && ev["phase"] != "approval" {
				t.Fatalf("timeout phase = %v", ev["phase"])
			}
			if findEvent(events, "approved") != nil {
				t.Fatal("must not send approved")
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatalf("command must not run: %v", err)
			}
			if tc.wantEvent == "question" {
				id := ev["id"].(string)
				if err := env.queue.Decide(id, approval.DecisionAllow, ""); !errors.Is(err, approval.ErrNotPending) {
					t.Fatalf("allow after question = %v", err)
				}
			}
		})
	}
}

func TestSSHRejectsShellPTYSubsystemAndWrongExec(t *testing.T) {
	env := newTestEnv(t, 0, 0)
	env.setPolicy(func(q *approval.Queue) { decidePendingOnce(q, approval.DecisionAllow, "") })
	dir := t.TempDir()
	marker := filepath.Join(dir, "marker")

	// shell request is rejected
	client := mustDial(t, env)
	s1, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	if err := s1.Shell(); err == nil {
		t.Fatal("shell request must be rejected")
	}
	_ = s1.Close()

	// pty request is rejected
	client = mustDial(t, env)
	s2, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	if err := s2.RequestPty("xterm", 24, 80, ssh.TerminalModes{}); err == nil {
		t.Fatal("pty request must be rejected")
	}
	_ = s2.Close()

	// subsystem request is rejected
	client = mustDial(t, env)
	s3, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	if err := s3.RequestSubsystem("sftp"); err == nil {
		t.Fatal("subsystem request must be rejected")
	}
	_ = s3.Close()

	// exec with an unknown command is accepted, returns an error event
	// and exits 1 without running anything.
	client = mustDial(t, env)
	events, status := runExec(t, client, "touch "+marker, "")
	if status != 1 {
		t.Fatalf("unknown exec status = %d, want 1", status)
	}
	ev := findEvent(events, "error")
	if ev == nil || ev["code"] != "invalid_request" {
		t.Fatalf("unknown exec events = %v", events)
	}
	if ev["guide"] != protocol.ShortGuide {
		t.Fatalf("error guide = %v", ev["guide"])
	}
	msg, _ := ev["message"].(string)
	for _, want := range []string{"hello", "request", "fetch", "create", "edit"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("unknown exec message %q does not mention %q", msg, want)
		}
	}
	if strings.Contains(msg, marker) {
		t.Fatalf("unknown exec message must not echo the command: %q", msg)
	}
	if findEvent(events, "pending") != nil {
		t.Fatalf("unknown exec must not be queued: %v", eventNames(events))
	}

	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("rejected commands must not run: %v", err)
	}
}

func TestSSHHelloReturnsGuideWithoutApproval(t *testing.T) {
	env := newTestEnv(t, 0, 0)
	env.server.cfg.Targets = map[string]config.Target{
		"local":   {Type: "local"},
		"prod":    {Type: "ssh", Destination: "deploy@prod.example", Port: 2222, Cwd: "/srv/app"},
		"staging": {Type: "ssh", Destination: "staging.internal", Cwd: "/opt/staging"},
	}
	client := mustDial(t, env)
	session, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	stdout, err := session.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	// No JSON is written and stdin is never closed: hello must answer
	// without reading stdin.
	pr, pw := io.Pipe()
	session.Stdin = pr
	if err := session.Start("hello"); err != nil {
		t.Fatalf("Start hello: %v", err)
	}
	raw, err := io.ReadAll(stdout)
	if err != nil {
		t.Fatalf("read hello output: %v", err)
	}
	_ = pw.Close()
	if waitErr := session.Wait(); waitErr != nil {
		t.Fatalf("hello exit: %v", waitErr)
	}
	events := decodeEvents(t, raw)
	if len(events) != 1 || events[0]["event"] != "hello" {
		t.Fatalf("hello events = %v", events)
	}
	ev := events[0]
	if ev["guide"] != protocol.HelloGuide {
		t.Fatalf("hello guide = %v", ev["guide"])
	}
	targets, ok := ev["targets"].([]any)
	if !ok || len(targets) != 3 {
		t.Fatalf("hello targets = %v", ev["targets"])
	}
	wantNames := []string{"local", "prod", "staging"}
	wantTypes := []string{"local", "ssh", "ssh"}
	wantCwds := []string{"", "/srv/app", "/opt/staging"}
	for i, rawTarget := range targets {
		target, ok := rawTarget.(map[string]any)
		if !ok {
			t.Fatalf("target %d = %v", i, rawTarget)
		}
		if target["name"] != wantNames[i] || target["type"] != wantTypes[i] {
			t.Fatalf("target %d = %v, want name=%q type=%q", i, target, wantNames[i], wantTypes[i])
		}
		cwd, hasCwd := target["cwd"]
		if wantCwds[i] == "" {
			if hasCwd {
				t.Fatalf("target %v must omit cwd", target)
			}
		} else if !hasCwd || cwd != wantCwds[i] {
			t.Fatalf("target %v cwd = %v, want %q", target, cwd, wantCwds[i])
		}
		for _, hidden := range []string{"destination", "port"} {
			if _, has := target[hidden]; has {
				t.Fatalf("target %v must not expose %s", target, hidden)
			}
		}
	}
	limits, ok := ev["limits"].(map[string]any)
	if !ok || limits["default_exec_timeout_sec"] != float64(30) || limits["max_exec_timeout_sec"] != float64(300) {
		t.Fatalf("hello limits = %v", ev["limits"])
	}
	if len(env.queue.Pending()) != 0 {
		t.Fatalf("hello must not be queued: %v", env.queue.Pending())
	}
	if findEvent(events, "pending") != nil {
		t.Fatalf("hello must not send pending: %v", eventNames(events))
	}
}

func TestSSHAuthFailuresAndVerifierRejection(t *testing.T) {
	env := newTestEnv(t, 0, 0)
	if _, err := ssh.Dial("tcp", env.listener.Addr().String(), env.clientConfig("other", env.clientKey)); err == nil {
		t.Fatal("wrong username must fail")
	}
	if _, err := ssh.Dial("tcp", env.listener.Addr().String(), env.clientConfig("agent", env.otherKey)); err == nil {
		t.Fatal("unauthorized key must fail")
	}
	env.verifier.mu.Lock()
	env.verifier.err = errors.New("disallowed tag")
	env.verifier.mu.Unlock()
	if _, err := env.dial(); err == nil {
		t.Fatal("verifier rejection must fail before SSH auth")
	}
}

func TestSSHInvalidAndUnknownTargetAndBusy(t *testing.T) {
	env := newTestEnv(t, 0, 0)

	events, status := runRequest(t, mustDial(t, env), `{"explanation":"x","target":"local"}`)
	if status != 1 {
		t.Fatalf("invalid status = %d", status)
	}
	ev := findEvent(events, "error")
	if ev == nil || ev["code"] != "invalid_request" {
		t.Fatalf("invalid events = %v", events)
	}
	if ev["guide"] != protocol.ShortGuide {
		t.Fatalf("error guide = %v", ev["guide"])
	}

	events, status = runRequest(t, mustDial(t, env), requestJSON("x", "missing", "echo hi", ""))
	if status != 1 {
		t.Fatalf("unknown status = %d", status)
	}
	ev = findEvent(events, "error")
	if ev == nil || ev["code"] != "unknown_target" {
		t.Fatalf("unknown target events = %v", events)
	}

	// Busy: occupy max pending 1 from another connection without deciding.
	env1 := newTestEnv(t, 0, 1)
	client1 := mustDial(t, env1)
	s1, err := client1.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer s1.Close()
	stdout1, err := s1.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	s1.Stdin = strings.NewReader(requestJSON("待ちのまま", "local", "echo hi", ""))
	if err := s1.Start("request"); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(stdout1)
	line, err := br.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	firstEvents := decodeEvents(t, []byte(line))
	if len(firstEvents) != 1 || firstEvents[0]["event"] != "pending" {
		t.Fatalf("first events = %v", firstEvents)
	}
	client2 := mustDial(t, env1)
	events, status = runRequest(t, client2, requestJSON("二件目", "local", "echo hi", ""))
	if status != 1 {
		t.Fatalf("busy status = %d", status)
	}
	ev = findEvent(events, "error")
	if ev == nil || ev["code"] != "busy" {
		t.Fatalf("busy events = %v", events)
	}
}

func TestSSHDisconnectBeforeDecisionCancels(t *testing.T) {
	env := newTestEnv(t, 0, 0)
	client := mustDial(t, env)
	dir := t.TempDir()
	marker := filepath.Join(dir, "marker")
	session, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := session.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	session.Stdin = strings.NewReader(requestJSON("切断テスト", "local", "echo ran > "+marker, dir))
	if err := session.Start("request"); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(stdout)
	line, err := br.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	events := decodeEvents(t, []byte(line))
	if len(events) != 1 || events[0]["event"] != "pending" {
		t.Fatalf("events = %v", events)
	}
	id := events[0]["id"].(string)
	_ = client.Close()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(env.queue.Pending()) == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(env.queue.Pending()) != 0 {
		t.Fatal("pending request was not canceled on disconnect")
	}
	time.Sleep(100 * time.Millisecond)
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("canceled command ran: %v", err)
	}
	if err := env.queue.Decide(id, approval.DecisionAllow, ""); !errors.Is(err, approval.ErrNotPending) {
		t.Fatalf("decide after disconnect = %v", err)
	}
}

func TestSSHDisconnectAfterApprovalContinues(t *testing.T) {
	env := newTestEnv(t, 0, 0)
	env.setPolicy(func(q *approval.Queue) { decidePendingOnce(q, approval.DecisionAllow, "") })
	client := mustDial(t, env)
	dir := t.TempDir()
	marker := filepath.Join(dir, "marker")
	// The command finishes after the client disconnects.
	session, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := session.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	session.Stdin = strings.NewReader(requestJSON("切断後も続行", "local", "sleep 0.2; echo done > "+marker, dir))
	if err := session.Start("request"); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(stdout)
	line1, err := br.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	line2, err := br.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	events := decodeEvents(t, []byte(line1+line2))
	if findEvent(events, "pending") == nil || findEvent(events, "approved") == nil {
		t.Fatalf("expected pending and approved, got %v", eventNames(events))
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && len(env.queue.Running()) == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	_ = client.Close()
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("command did not continue after disconnect: %v", err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && len(env.queue.Running()) != 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if len(env.queue.Running()) != 0 {
		t.Fatal("running entry was not cleared after execution")
	}
}

func TestSSHInterruptRunningSIGINTAndSIGKILL(t *testing.T) {
	env := newTestEnv(t, 0, 0)
	env.setPolicy(func(q *approval.Queue) { decidePendingOnce(q, approval.DecisionAllow, "") })

	runAndInterrupt := func(command string, sig approval.Signal, wantCode int) {
		t.Helper()
		client := mustDial(t, env)
		session, err := client.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		stdout, err := session.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		session.Stdin = strings.NewReader(requestJSON("中断テスト", "local", command, t.TempDir()))
		if err := session.Start("request"); err != nil {
			t.Fatal(err)
		}
		br := bufio.NewReader(stdout)
		var lines strings.Builder
		for i := 0; i < 2; i++ {
			line, err := br.ReadString('\n')
			if err != nil {
				t.Fatalf("read event: %v", err)
			}
			lines.WriteString(line)
		}
		events := decodeEvents(t, []byte(lines.String()))
		approved := findEvent(events, "approved")
		if approved == nil {
			t.Fatalf("missing approved: %v", eventNames(events))
		}
		id := approved["id"].(string)
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) && len(env.queue.Running()) == 0 {
			time.Sleep(5 * time.Millisecond)
		}
		if err := env.queue.Interrupt(id, sig); err != nil {
			t.Fatalf("Interrupt(%v): %v", sig, err)
		}
		rest, err := io.ReadAll(br)
		if err != nil {
			t.Fatal(err)
		}
		allEvents := decodeEvents(t, []byte(lines.String()+string(rest)))
		exitEv := findEvent(allEvents, "exit")
		if exitEv == nil {
			t.Fatalf("missing exit event: %v (raw=%q)", eventNames(allEvents), rest)
		}
		if exitEv["code"] != float64(wantCode) {
			t.Fatalf("exit code = %v, want %d", exitEv["code"], wantCode)
		}
		if exitEv["timed_out"] != false {
			t.Fatalf("timed_out = %v", exitEv["timed_out"])
		}
		waitErr := session.Wait()
		var exitErr *ssh.ExitError
		if !errors.As(waitErr, &exitErr) {
			t.Fatalf("Wait = %v, want ExitError", waitErr)
		}
		if exitErr.ExitStatus() != wantCode {
			t.Fatalf("ssh exit status = %d, want %d", exitErr.ExitStatus(), wantCode)
		}
		_ = session.Close()
		_ = client.Close()
	}

	runAndInterrupt("sleep 10", approval.SignalINT, 130)
	runAndInterrupt("trap '' INT; sleep 10", approval.SignalKILL, 137)
}

func TestLoadOrCreateHostKeyAndAuthorizedKeys(t *testing.T) {
	dir := t.TempDir()
	s1, err := LoadOrCreateHostKey(dir)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, hostKeyFileName)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("host key mode = %o", info.Mode().Perm())
	}
	s2, err := LoadOrCreateHostKey(dir)
	if err != nil {
		t.Fatal(err)
	}
	if HostKeyFingerprint(s1) != HostKeyFingerprint(s2) {
		t.Fatal("host key was not persisted")
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrCreateHostKey(dir); err == nil {
		t.Fatal("too-open host key must be rejected")
	}

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := ssh.NewPublicKey(priv.Public())
	if err != nil {
		t.Fatal(err)
	}
	authPath := filepath.Join(dir, "authorized_keys")
	content := "# comment\n\n" + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub))) + " muse-comment\n"
	if err := os.WriteFile(authPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	keys, err := LoadAuthorizedKeys(authPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 1 || keys[0].Comment != "muse-comment" {
		t.Fatalf("keys = %+v", keys)
	}
	if _, ok := matchAuthorizedKey(keys, pub); !ok {
		t.Fatal("matching key not found")
	}
	if err := os.WriteFile(authPath, []byte("not-a-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadAuthorizedKeys(authPath); err == nil {
		t.Fatal("malformed authorized_keys must fail")
	}
}

func stdoutText(events []eventRecord) string {
	var b strings.Builder
	for _, ev := range events {
		if ev["event"] == "stdout" {
			data, _ := base64.StdEncoding.DecodeString(ev["data"].(string))
			b.Write(data)
		}
	}
	return b.String()
}

func stderrText(events []eventRecord) string {
	var b strings.Builder
	for _, ev := range events {
		if ev["event"] == "stderr" {
			data, _ := base64.StdEncoding.DecodeString(ev["data"].(string))
			b.Write(data)
		}
	}
	return b.String()
}

func TestSSHFileCommands(t *testing.T) {
	env := newTestEnv(t, 0, 0)
	env.setPolicy(func(q *approval.Queue) { decidePendingOnce(q, approval.DecisionAllow, "") })
	dir := t.TempDir()
	// One request per connection, so dial for each file command.
	run := func(execName string, m map[string]any) ([]eventRecord, int) {
		b, _ := json.Marshal(m)
		return runExec(t, mustDial(t, env), execName, string(b))
	}

	body := func(m map[string]any) map[string]any {
		m["explanation"] = "ファイルを操作します"
		m["target"] = "local"
		m["cwd"] = dir
		return m
	}

	events, status := run("create", body(map[string]any{
		"path": "app.conf", "content": "key = 1\n",
	}))
	if status != 0 || !strings.Contains(stdoutText(events), "created app.conf") {
		t.Fatalf("create status=%d events=%v stderr=%q", status, eventNames(events), stderrText(events))
	}

	// create must not overwrite.
	events, status = run("create", body(map[string]any{
		"path": "app.conf", "content": "overwrite\n",
	}))
	if status == 0 || !strings.Contains(stderrText(events), "already exists") {
		t.Fatalf("second create status=%d stderr=%q", status, stderrText(events))
	}

	events, status = run("fetch", body(map[string]any{"path": "app.conf"}))
	if status != 0 || stdoutText(events) != "key = 1\n" {
		t.Fatalf("fetch status=%d out=%q", status, stdoutText(events))
	}

	// The file changes after the agent fetched it. An edit based on
	// the fetched content is refused and leaves the file alone.
	if err := os.WriteFile(filepath.Join(dir, "app.conf"), []byte("key = changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("key = 1\n"))
	events, status = run("edit", body(map[string]any{
		"path":            "app.conf",
		"patch":           "@@ -1 +1 @@\n-key = 1\n+key = 2\n",
		"expected_sha256": hex.EncodeToString(sum[:]),
	}))
	if status == 0 || !strings.Contains(stderrText(events), "sha256 mismatch") {
		t.Fatalf("stale edit status=%d stderr=%q", status, stderrText(events))
	}
	data, err := os.ReadFile(filepath.Join(dir, "app.conf"))
	if err != nil || string(data) != "key = changed\n" {
		t.Fatalf("file after stale edit = %q, %v", data, err)
	}
}

func TestSSHFileCommandDeniedDoesNotTouchFile(t *testing.T) {
	env := newTestEnv(t, 0, 0)
	env.setPolicy(func(q *approval.Queue) { decidePendingOnce(q, approval.DecisionDeny, "やめましょう") })
	client := mustDial(t, env)
	dir := t.TempDir()
	b, _ := json.Marshal(map[string]any{
		"explanation": "ファイルを作ります",
		"target":      "local",
		"cwd":         dir,
		"path":        "new.txt",
		"content":     "hello\n",
	})
	events, status := runExec(t, client, "create", string(b))
	if status != 1 || findEvent(events, "denied") == nil {
		t.Fatalf("denied create status=%d events=%v", status, eventNames(events))
	}
	if _, err := os.Stat(filepath.Join(dir, "new.txt")); !os.IsNotExist(err) {
		t.Fatalf("denied create touched the file: %v", err)
	}
}
