package executor

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/nananek/purrmit/internal/config"
)

func collect(h Handle) (Result, []OutputEvent) {
	var events []OutputEvent
	for ev := range h.Output() {
		events = append(events, ev)
	}
	<-h.Done()
	return h.Result(), events
}

func localSpec(t *testing.T, command string, timeout time.Duration) Spec {
	t.Helper()
	return Spec{
		TargetName: "local",
		Target:     config.Target{Type: "local"},
		Command:    command,
		Cwd:        t.TempDir(),
		Timeout:    timeout,
	}
}

func TestCommandHelpers(t *testing.T) {
	if got := QuoteSingle("a'b"); got != `'a'\''b'` {
		t.Fatalf("QuoteSingle = %q", got)
	}
	if got := RemoteCommand("echo hi", ""); got != "echo hi" {
		t.Fatalf("RemoteCommand no cwd = %q", got)
	}
	if got := RemoteCommand("echo hi", "/srv/app"); got != `cd -- '/srv/app' && echo hi` {
		t.Fatalf("RemoteCommand = %q", got)
	}
	if got := RemoteCommand("echo hi", "/tmp/a b'c"); got != `cd -- '/tmp/a b'\''c' && echo hi` {
		t.Fatalf("RemoteCommand quote = %q", got)
	}
	target := config.Target{Type: "ssh", Destination: "deploy@prod.example", Port: 2222}
	got := SSHArgs(target, "echo hi")
	want := []string{
		"-T",
		"-o", "BatchMode=yes",
		"-o", "ForwardAgent=no",
		"-o", "ForwardX11=no",
		"-o", "ClearAllForwardings=yes",
		"-o", "ConnectTimeout=10",
		"-p", "2222",
		"deploy@prod.example",
		"echo hi",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("SSHArgs = %#v\nwant %#v", got, want)
	}
	target.Port = 0
	got = SSHArgs(target, "x")
	for _, a := range got {
		if a == "-p" {
			t.Fatalf("unexpected -p without port: %v", got)
		}
	}
}

func TestResolveLocalCwd(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	got, err := ResolveLocalCwd(config.Target{Type: "local"}, "")
	if err != nil || got != wd {
		t.Fatalf("default cwd = %q, err=%v; want %q", got, err, wd)
	}
	got, err = ResolveLocalCwd(config.Target{Type: "local", Cwd: "/target/cwd"}, "")
	if err != nil || got != "/target/cwd" {
		t.Fatalf("target cwd = %q, err=%v", got, err)
	}
	got, err = ResolveLocalCwd(config.Target{Type: "local", Cwd: "/target/cwd"}, "/request/cwd")
	if err != nil || got != "/request/cwd" {
		t.Fatalf("request cwd = %q, err=%v", got, err)
	}
}

func TestLocalStdoutStderrExitAndEnv(t *testing.T) {
	t.Setenv("PURRMIT_TEST_ENV", "env-value")
	spec := localSpec(t, `printf '%s' "$PURRMIT_TEST_ENV"; printf 'err' >&2; exit 7`, 5*time.Second)
	runner := NewRunner()
	h, err := runner.Start(spec)
	if err != nil {
		t.Fatal(err)
	}
	res, events := collect(h)
	if res.Code != 7 {
		t.Fatalf("code = %d, want 7", res.Code)
	}
	if res.TimedOut {
		t.Fatal("timed_out should be false")
	}
	var out, errOut strings.Builder
	for _, ev := range events {
		if len(ev.Data) > 32*1024 {
			t.Fatalf("chunk too large: %d", len(ev.Data))
		}
		switch ev.Stream {
		case StreamStdout:
			out.Write(ev.Data)
		case StreamStderr:
			errOut.Write(ev.Data)
		}
	}
	if out.String() != "env-value" {
		t.Fatalf("stdout = %q", out.String())
	}
	if errOut.String() != "err" {
		t.Fatalf("stderr = %q", errOut.String())
	}
}

func TestLocalCwdAndStdin(t *testing.T) {
	dir := t.TempDir()
	spec := Spec{
		Target:  config.Target{Type: "local"},
		Command: `pwd; if read x; then echo got; else echo eof; fi`,
		Cwd:     dir,
		Timeout: 5 * time.Second,
	}
	h, err := NewRunner().Start(spec)
	if err != nil {
		t.Fatal(err)
	}
	res, events := collect(h)
	if res.Code != 0 {
		t.Fatalf("code = %d", res.Code)
	}
	var out strings.Builder
	for _, ev := range events {
		if ev.Stream == StreamStdout {
			out.Write(ev.Data)
		}
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) < 2 || lines[0] != dir || lines[1] != "eof" {
		t.Fatalf("output = %q", out.String())
	}

	// Empty cwd inherits the process working directory (where purrmit started).
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	h, err = NewRunner().Start(Spec{Target: config.Target{Type: "local"}, Command: "pwd", Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	res, events = collect(h)
	if res.Code != 0 {
		t.Fatalf("default cwd code = %d", res.Code)
	}
	var defaultOut strings.Builder
	for _, ev := range events {
		if ev.Stream == StreamStdout {
			defaultOut.Write(ev.Data)
		}
	}
	if got := strings.TrimSpace(defaultOut.String()); got != wd {
		t.Fatalf("default cwd output = %q, want %q", got, wd)
	}

	// Missing cwd must fail before start, returning an error (not a Handle).
	missing := filepath.Join(t.TempDir(), "missing")
	_, err = NewRunner().Start(Spec{Target: config.Target{Type: "local"}, Command: "true", Cwd: missing, Timeout: time.Second})
	if err == nil {
		t.Fatal("missing cwd must fail")
	}
}

func TestLocalTimeoutKillsProcessGroup(t *testing.T) {
	spec := localSpec(t, `sleep 30 & wait`, 200*time.Millisecond)
	start := time.Now()
	h, err := NewRunner().Start(spec)
	if err != nil {
		t.Fatal(err)
	}
	res, _ := collect(h)
	elapsed := time.Since(start)
	if !res.TimedOut {
		t.Fatal("expected timed_out=true")
	}
	if res.Code != 143 && res.Code != 137 {
		t.Fatalf("code = %d, want 143 or 137", res.Code)
	}
	if elapsed > 4*time.Second {
		t.Fatalf("timeout took too long: %v", elapsed)
	}
}

func TestLocalInterruptSIGINTAndSIGKILL(t *testing.T) {
	h, err := NewRunner().Start(localSpec(t, `sleep 30`, 10*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	if err := h.Interrupt(SignalINT); err != nil {
		t.Fatalf("Interrupt(SIGINT): %v", err)
	}
	done := make(chan Result, 1)
	go func() {
		res, _ := collect(h)
		done <- res
	}()
	select {
	case res := <-done:
		if res.Code != 130 {
			t.Fatalf("SIGINT code = %d, want 130", res.Code)
		}
		if res.TimedOut {
			t.Fatal("timed_out should be false for interrupt")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("process did not stop after SIGINT")
	}
	if err := h.Interrupt(SignalINT); !errors.Is(err, ErrFinished) {
		t.Fatalf("Interrupt after finish = %v, want ErrFinished", err)
	}

	h2, err := NewRunner().Start(localSpec(t, `trap '' INT; sleep 30`, 10*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	if err := h2.Interrupt(SignalINT); err != nil {
		t.Fatalf("Interrupt(SIGINT ignored): %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	if err := h2.Interrupt(SignalKILL); err != nil {
		t.Fatalf("Interrupt(SIGKILL): %v", err)
	}
	res2, _ := collect(h2)
	if res2.Code != 137 {
		t.Fatalf("SIGKILL code = %d, want 137", res2.Code)
	}
}

func TestLocalEscapedDescendantDoesNotBlockCompletion(t *testing.T) {
	h, err := NewRunner().Start(localSpec(t, `setsid sleep 2 &`, 5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for range h.Output() {
		}
	}()
	select {
	case <-h.Done():
	case <-time.After(900 * time.Millisecond):
		t.Fatal("command completion stayed blocked by a descendant holding the output pipe")
	}
	if h.Result().TimedOut {
		t.Fatal("command unexpectedly timed out")
	}
}

func TestSSHRunnerUsesFakeSSH(t *testing.T) {
	binDir := t.TempDir()
	argsFile := filepath.Join(t.TempDir(), "args.txt")
	script := `#!/bin/sh
printf '%s\n' "$@" > "$PURRMIT_ARGS_FILE"
printf 'out'
printf 'err' >&2
exit 42
`
	if err := os.WriteFile(filepath.Join(binDir, "ssh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("PURRMIT_ARGS_FILE", argsFile)

	target := config.Target{Type: "ssh", Destination: "deploy@prod.example", Port: 2222}
	remote := RemoteCommand("echo hi", "/srv/app")
	spec := Spec{
		TargetName: "prod",
		Target:     target,
		Command:    remote,
		Timeout:    5 * time.Second,
	}
	h, err := NewRunner().Start(spec)
	if err != nil {
		t.Fatal(err)
	}
	res, events := collect(h)
	if res.Code != 42 || res.TimedOut {
		t.Fatalf("result = %+v", res)
	}
	var out, errOut strings.Builder
	for _, ev := range events {
		if ev.Stream == StreamStdout {
			out.Write(ev.Data)
		} else {
			errOut.Write(ev.Data)
		}
	}
	if out.String() != "out" || errOut.String() != "err" {
		t.Fatalf("out=%q err=%q", out.String(), errOut.String())
	}
	raw, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	gotArgs := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	wantArgs := SSHArgs(target, remote)
	if !reflect.DeepEqual(gotArgs, wantArgs) {
		t.Fatalf("args = %#v\nwant %#v", gotArgs, wantArgs)
	}
}

func TestOutputSnapshotRetainsTail(t *testing.T) {
	// More output than the retained cap, on both streams. The full
	// output must still stream to the consumer; only the snapshot is
	// trimmed to the tail.
	spec := localSpec(t, `printf 'start\n'; head -c 200000 /dev/zero | tr '\0' 'a'; printf 'end\n'; printf 'oops\n' >&2`, 10*time.Second)
	h, err := NewRunner().Start(spec)
	if err != nil {
		t.Fatal(err)
	}
	res, events := collect(h)
	if res.Code != 0 {
		t.Fatalf("code = %d", res.Code)
	}
	var streamed int
	for _, ev := range events {
		streamed += len(ev.Data)
	}
	wantStreamed := len("start\n") + 200000 + len("end\n") + len("oops\n")
	if streamed != wantStreamed {
		t.Fatalf("streamed %d bytes, want %d", streamed, wantStreamed)
	}

	snap := h.OutputSnapshot()
	var retained int
	var tail strings.Builder
	for _, ev := range snap.Events {
		retained += len(ev.Data)
		tail.Write(ev.Data)
	}
	if retained > MaxRetainedOutputBytes {
		t.Fatalf("retained %d bytes, cap %d", retained, MaxRetainedOutputBytes)
	}
	if snap.DroppedBytes != int64(wantStreamed-retained) {
		t.Fatalf("dropped = %d, want %d", snap.DroppedBytes, wantStreamed-retained)
	}
	if strings.Contains(tail.String(), "start") {
		t.Fatal("snapshot kept the beginning instead of the tail")
	}
	if !strings.HasSuffix(tail.String(), "end\noops\n") && !strings.HasSuffix(tail.String(), "oops\nend\n") {
		t.Fatalf("snapshot tail = %q", tail.String()[len(tail.String())-32:])
	}

	// The snapshot is a copy: mutating it must not affect later ones.
	if len(snap.Events) > 0 && len(snap.Events[0].Data) > 0 {
		snap.Events[0].Data[0] = 'Z'
		again := h.OutputSnapshot()
		if again.Events[0].Data[0] == 'Z' {
			t.Fatal("snapshot shares backing storage with the handle")
		}
	}
}

func TestOutputSnapshotWhileRunning(t *testing.T) {
	spec := localSpec(t, `printf 'first\n'; sleep 2; printf 'second\n'`, 10*time.Second)
	h, err := NewRunner().Start(spec)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = h.Interrupt(SignalKILL)
		collect(h)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		snap := h.OutputSnapshot()
		var got strings.Builder
		for _, ev := range snap.Events {
			got.Write(ev.Data)
		}
		if strings.Contains(got.String(), "first") {
			if strings.Contains(got.String(), "second") {
				t.Fatal("snapshot contains output that has not happened yet")
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("first output never appeared in snapshot: %q", got.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}
