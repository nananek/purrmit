package executor

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/nananek/purrmit/internal/config"
)

type Signal int

const (
	SignalINT Signal = iota + 1
	SignalKILL
)

func (s Signal) String() string {
	switch s {
	case SignalINT:
		return "SIGINT"
	case SignalKILL:
		return "SIGKILL"
	default:
		return "UNKNOWN"
	}
}

var ErrFinished = errors.New("process already finished")

type Stream string

const (
	StreamStdout Stream = "stdout"
	StreamStderr Stream = "stderr"
)

type OutputEvent struct {
	Stream Stream
	Data   []byte
}

// MaxRetainedOutputBytes bounds how much of a running command's output
// is kept for display in the approval console. Only the tail is kept:
// the point is to see what the command is doing now before deciding
// whether to interrupt it. The full output still streams to the agent.
const MaxRetainedOutputBytes = 64 * 1024

// OutputSnapshot is the retained tail of a command's output, in the
// order it was read, plus how many earlier bytes were dropped.
type OutputSnapshot struct {
	Events       []OutputEvent
	DroppedBytes int64
}

type Result struct {
	Code      int
	TimedOut  bool
	StartedAt time.Time
	EndedAt   time.Time
	Err       error
}

type Handle interface {
	Output() <-chan OutputEvent
	// OutputSnapshot returns the retained tail of the output so far.
	// It is safe to call while the command is running and does not
	// consume anything from Output.
	OutputSnapshot() OutputSnapshot
	Done() <-chan struct{}
	Result() Result
	Interrupt(sig Signal) error
}

type Spec struct {
	TargetName string
	Target     config.Target
	Command    string
	Cwd        string
	Timeout    time.Duration
}

type Runner struct{}

func NewRunner() *Runner { return &Runner{} }

func (r *Runner) Start(spec Spec) (Handle, error) {
	switch spec.Target.Type {
	case "local":
		return startLocal(spec)
	case "ssh":
		return startSSH(spec)
	default:
		return nil, fmt.Errorf("unknown target type")
	}
}

type processHandle struct {
	out      chan OutputEvent
	done     chan struct{}
	mu       sync.Mutex
	pgid     int
	finished bool
	timedOut bool
	result   Result
	killT    *time.Timer
	timeoutT *time.Timer

	outMu     sync.Mutex
	tail      []OutputEvent
	tailBytes int
	dropped   int64
}

func startCommand(cmd *exec.Cmd, timeout time.Duration) (Handle, error) {
	outR, outW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		_ = outR.Close()
		_ = outW.Close()
		return nil, err
	}
	cmd.Stdout = outW
	cmd.Stderr = errW
	cmd.Stdin = nil
	setProcessGroup(cmd)

	startedAt := time.Now().UTC()
	if err := cmd.Start(); err != nil {
		_ = outR.Close()
		_ = outW.Close()
		_ = errR.Close()
		_ = errW.Close()
		return nil, err
	}
	_ = outW.Close()
	_ = errW.Close()

	h := &processHandle{
		out:  make(chan OutputEvent, 64),
		done: make(chan struct{}),
		pgid: cmd.Process.Pid,
	}
	h.result.StartedAt = startedAt

	if timeout > 0 {
		h.timeoutT = time.AfterFunc(timeout, h.onTimeout)
	}

	readDone := make(chan struct{})
	go func() {
		var readers sync.WaitGroup
		readers.Add(2)
		go func() {
			defer readers.Done()
			readPipe(outR, StreamStdout, h.out, h.recordOutput)
		}()
		go func() {
			defer readers.Done()
			readPipe(errR, StreamStderr, h.out, h.recordOutput)
		}()
		readers.Wait()
		close(readDone)
	}()

	go func() {
		waitErr := cmd.Wait()
		// Wait briefly for buffered output, then stop waiting for pipes that may
		// still be held open by a descendant that escaped the process group.
		select {
		case <-readDone:
		case <-time.After(250 * time.Millisecond):
			_ = outR.Close()
			_ = errR.Close()
			<-readDone
		}
		_ = outR.Close()
		_ = errR.Close()

		h.mu.Lock()
		h.finished = true
		if h.killT != nil {
			h.killT.Stop()
		}
		if h.timeoutT != nil {
			h.timeoutT.Stop()
		}
		code := 0
		if ps := cmd.ProcessState; ps != nil {
			if ws, ok := ps.Sys().(syscall.WaitStatus); ok {
				if ws.Signaled() {
					code = 128 + int(ws.Signal())
				} else {
					code = ws.ExitStatus()
				}
			} else {
				code = ps.ExitCode()
				if code < 0 {
					code = 1
				}
			}
		} else {
			code = 1
		}
		h.result.Code = code
		h.result.TimedOut = h.timedOut
		h.result.EndedAt = time.Now().UTC()
		if waitErr != nil && cmd.ProcessState == nil {
			h.result.Err = waitErr
		}
		h.mu.Unlock()
		close(h.out)
		close(h.done)
	}()
	return h, nil
}

func readPipe(r *os.File, stream Stream, out chan<- OutputEvent, record func(OutputEvent)) {
	buf := make([]byte, 32*1024)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			data := make([]byte, n)
			copy(data, buf[:n])
			ev := OutputEvent{Stream: stream, Data: data}
			// Record before forwarding, so the console can show the
			// output even while forwarding to the agent is blocked.
			record(ev)
			out <- ev
		}
		if err != nil {
			return
		}
	}
}

func (h *processHandle) recordOutput(ev OutputEvent) {
	h.outMu.Lock()
	defer h.outMu.Unlock()
	data := append([]byte(nil), ev.Data...)
	h.tail = append(h.tail, OutputEvent{Stream: ev.Stream, Data: data})
	h.tailBytes += len(data)
	for h.tailBytes > MaxRetainedOutputBytes && len(h.tail) > 0 {
		excess := h.tailBytes - MaxRetainedOutputBytes
		first := &h.tail[0]
		if len(first.Data) <= excess {
			h.dropped += int64(len(first.Data))
			h.tailBytes -= len(first.Data)
			h.tail = h.tail[1:]
			continue
		}
		first.Data = first.Data[excess:]
		h.dropped += int64(excess)
		h.tailBytes -= excess
	}
	// Do not let the backing array grow without bound as events are
	// dropped from the front.
	if cap(h.tail) > 1024 && len(h.tail) < cap(h.tail)/4 {
		h.tail = append([]OutputEvent(nil), h.tail...)
	}
}

func (h *processHandle) OutputSnapshot() OutputSnapshot {
	h.outMu.Lock()
	defer h.outMu.Unlock()
	events := make([]OutputEvent, len(h.tail))
	for i, ev := range h.tail {
		events[i] = OutputEvent{Stream: ev.Stream, Data: append([]byte(nil), ev.Data...)}
	}
	return OutputSnapshot{Events: events, DroppedBytes: h.dropped}
}

func (h *processHandle) Output() <-chan OutputEvent { return h.out }
func (h *processHandle) Done() <-chan struct{}      { return h.done }

func (h *processHandle) Result() Result {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.result
}

func (h *processHandle) onTimeout() {
	h.mu.Lock()
	if h.finished || h.timedOut {
		h.mu.Unlock()
		return
	}
	h.timedOut = true
	pgid := h.pgid
	h.killT = time.AfterFunc(5*time.Second, func() {
		h.mu.Lock()
		if h.finished {
			h.mu.Unlock()
			return
		}
		h.mu.Unlock()
		_ = killGroup(pgid, syscall.SIGKILL)
	})
	h.mu.Unlock()
	_ = killGroup(pgid, syscall.SIGTERM)
}

func (h *processHandle) Interrupt(sig Signal) error {
	var sysSig syscall.Signal
	switch sig {
	case SignalINT:
		sysSig = syscall.SIGINT
	case SignalKILL:
		sysSig = syscall.SIGKILL
	default:
		return fmt.Errorf("unknown signal")
	}
	h.mu.Lock()
	if h.finished {
		h.mu.Unlock()
		return ErrFinished
	}
	pgid := h.pgid
	h.mu.Unlock()
	err := killGroup(pgid, sysSig)
	if errors.Is(err, syscall.ESRCH) {
		return ErrFinished
	}
	return err
}

func startLocal(spec Spec) (Handle, error) {
	cwd, err := ResolveLocalCwd(spec.Target, spec.Cwd)
	if err != nil {
		return nil, fmt.Errorf("resolve working directory: %w", err)
	}
	info, err := os.Stat(cwd)
	if err != nil {
		return nil, fmt.Errorf("working directory is not available: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("working directory is not a directory")
	}
	cmd := exec.Command("/bin/sh", "-c", spec.Command)
	cmd.Dir = cwd
	return startCommand(cmd, spec.Timeout)
}

func startSSH(spec Spec) (Handle, error) {
	args := SSHArgs(spec.Target, spec.Command)
	cmd := exec.Command("ssh", args...)
	return startCommand(cmd, spec.Timeout)
}
