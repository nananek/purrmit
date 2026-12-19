// Package fileop executes the fetch, create and edit file commands.
//
// These commands exist so that reading and writing a file does not have
// to be expressed as a shell command. Their constraints are enforced
// here, by purrmit, after the user approves the request:
//
//   - edit carries a unified diff patch and expected_sha256, the hash
//     of the content the patch was made against, as computed by the
//     agent from an earlier fetch. The current file is hashed again
//     here and the patch is applied only when the hashes match, so an
//     edit based on stale content never lands.
//   - create refuses to overwrite: an existing path, including a
//     dangling symlink, is an error.
//   - From the hash verification (or the existence check for create)
//     until the write finishes, the parent directory is held under an
//     exclusive flock, so two file commands cannot interleave a check
//     and a write. The new content is written to a temporary file in
//     the same directory and moved into place with rename (edit) or
//     link (create), so readers see either the old or the new content,
//     never a partial write.
//
// Nothing in this package runs before approval, and the checks above are
// deliberately not done at submission time: probing whether a file
// exists, or whether a guessed hash matches, must not be possible
// without the user's approval.
package fileop

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/nananek/purrmit/internal/config"
	"github.com/nananek/purrmit/internal/executor"
	"github.com/nananek/purrmit/internal/protocol"
	"github.com/nananek/purrmit/internal/unidiff"
)

// Spec describes one approved file command.
type Spec struct {
	TargetName string
	Target     config.Target
	Snapshot   protocol.Snapshot
	// Cwd is the effective working directory: resolved for local
	// targets, possibly empty for ssh targets (the login directory).
	Cwd     string
	Timeout time.Duration
}

// Start begins the file command in a goroutine and returns its handle.
// The operation itself runs after approval; Start only validates the
// spec, so it never touches the file.
func Start(spec Spec) (executor.Handle, error) {
	if !protocol.IsFileKind(spec.Snapshot.Kind) {
		return nil, fmt.Errorf("not a file command: %q", spec.Snapshot.Kind)
	}
	if spec.Target.Type != "local" && spec.Target.Type != "ssh" {
		return nil, fmt.Errorf("unknown target type")
	}
	ctx, cancel := context.WithTimeout(context.Background(), spec.Timeout)
	h := &handle{
		out:    make(chan executor.OutputEvent, 64),
		done:   make(chan struct{}),
		cancel: cancel,
	}
	h.result.StartedAt = time.Now().UTC()
	go h.run(ctx, spec)
	return h, nil
}

type opResult struct {
	stdout   []byte
	stderr   string
	code     int
	timedOut bool
}

type handle struct {
	out    chan executor.OutputEvent
	done   chan struct{}
	cancel context.CancelFunc

	mu          sync.Mutex
	finished    bool
	interrupted executor.Signal
	result      executor.Result

	outMu     sync.Mutex
	tail      []executor.OutputEvent
	tailBytes int
	dropped   int64
}

func (h *handle) run(ctx context.Context, spec Spec) {
	defer h.cancel()
	var res opResult
	if spec.Target.Type == "ssh" {
		res = runSSH(ctx, spec)
	} else {
		res = runLocal(ctx, spec)
	}

	h.mu.Lock()
	if h.interrupted != 0 && res.code != 0 {
		// Report an interrupt the way a signalled command is reported.
		if h.interrupted == executor.SignalKILL {
			res.code = 137
		} else {
			res.code = 130
		}
	}
	h.mu.Unlock()

	if len(res.stdout) > 0 {
		for len(res.stdout) > 0 {
			n := 32 * 1024
			if n > len(res.stdout) {
				n = len(res.stdout)
			}
			h.emit(executor.OutputEvent{Stream: executor.StreamStdout, Data: res.stdout[:n]})
			res.stdout = res.stdout[n:]
		}
	}
	if res.stderr != "" {
		h.emit(executor.OutputEvent{Stream: executor.StreamStderr, Data: []byte(res.stderr)})
	}

	h.mu.Lock()
	h.finished = true
	h.result.Code = res.code
	h.result.TimedOut = res.timedOut || errors.Is(ctx.Err(), context.DeadlineExceeded)
	h.result.EndedAt = time.Now().UTC()
	h.mu.Unlock()
	close(h.out)
	close(h.done)
}

func (h *handle) emit(ev executor.OutputEvent) {
	data := append([]byte(nil), ev.Data...)
	ev.Data = data
	h.record(ev)
	h.out <- ev
}

func (h *handle) record(ev executor.OutputEvent) {
	h.outMu.Lock()
	defer h.outMu.Unlock()
	h.tail = append(h.tail, executor.OutputEvent{Stream: ev.Stream, Data: append([]byte(nil), ev.Data...)})
	h.tailBytes += len(ev.Data)
	for h.tailBytes > executor.MaxRetainedOutputBytes && len(h.tail) > 0 {
		excess := h.tailBytes - executor.MaxRetainedOutputBytes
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
}

func (h *handle) Output() <-chan executor.OutputEvent { return h.out }
func (h *handle) Done() <-chan struct{}               { return h.done }

func (h *handle) OutputSnapshot() executor.OutputSnapshot {
	h.outMu.Lock()
	defer h.outMu.Unlock()
	events := make([]executor.OutputEvent, len(h.tail))
	for i, ev := range h.tail {
		events[i] = executor.OutputEvent{Stream: ev.Stream, Data: append([]byte(nil), ev.Data...)}
	}
	return executor.OutputSnapshot{Events: events, DroppedBytes: h.dropped}
}

func (h *handle) Result() executor.Result {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.result
}

func (h *handle) Interrupt(sig executor.Signal) error {
	h.mu.Lock()
	if h.finished {
		h.mu.Unlock()
		return executor.ErrFinished
	}
	h.interrupted = sig
	h.mu.Unlock()
	h.cancel()
	return nil
}

func failure(spec Spec, format string, args ...any) opResult {
	msg := fmt.Sprintf(format, args...)
	return opResult{
		stderr: fmt.Sprintf("purrmit: %s %s: %s\n", spec.Snapshot.Kind, spec.Snapshot.Path, msg),
		code:   1,
	}
}

func resolveLocalPath(cwd, path string) string {
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	return filepath.Join(cwd, path)
}

func runLocal(ctx context.Context, spec Spec) opResult {
	path := resolveLocalPath(spec.Cwd, spec.Snapshot.Path)
	switch spec.Snapshot.Kind {
	case protocol.KindFetch:
		return localFetch(ctx, spec, path)
	case protocol.KindCreate:
		return localCreate(ctx, spec, path)
	case protocol.KindEdit:
		return localEdit(ctx, spec, path)
	}
	return failure(spec, "unknown file command")
}

func localFetch(ctx context.Context, spec Spec, path string) opResult {
	f, err := openRegular(path)
	if err != nil {
		return failure(spec, "%s", localErrText(err))
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return failure(spec, "%s", localErrText(err))
	}
	if !info.Mode().IsRegular() {
		return failure(spec, "not a regular file")
	}
	unlock, err := flock(ctx, f, syscall.LOCK_SH)
	if err != nil {
		return failure(spec, "%s", err)
	}
	defer unlock()
	before := info
	data, err := io.ReadAll(io.LimitReader(f, protocol.MaxFileBytes+1))
	if err != nil {
		return failure(spec, "%s", localErrText(err))
	}
	if len(data) > protocol.MaxFileBytes {
		return failure(spec, "file is larger than %d bytes; use a shell command request for larger files", protocol.MaxFileBytes)
	}
	if err := ctx.Err(); err != nil {
		return failure(spec, "%s", err)
	}
	// A writer that ignores the shared lock can still change the file
	// while it is read. If it did, the bytes may be torn, so refuse
	// them instead of handing the agent a mix of two versions.
	if after, err := f.Stat(); err == nil && !sameFileState(before, after) {
		return failure(spec, "file changed while reading; fetch again")
	}
	return opResult{stdout: data, code: 0}
}

func localCreate(ctx context.Context, spec Spec, path string) opResult {
	dir := filepath.Dir(path)
	unlock, err := lockDir(ctx, dir)
	if err != nil {
		return failure(spec, "%s", err)
	}
	defer unlock()

	if _, err := os.Lstat(path); err == nil {
		return failure(spec, "already exists; create never overwrites, use edit for an existing file")
	} else if !errors.Is(err, os.ErrNotExist) {
		return failure(spec, "%s", localErrText(err))
	}
	tmp, err := writeTemp(dir, spec.Snapshot.Content, os.FileMode(spec.Snapshot.Mode))
	if err != nil {
		return failure(spec, "%s", localErrText(err))
	}
	defer os.Remove(tmp)
	if err := ctx.Err(); err != nil {
		return failure(spec, "%s", err)
	}
	// link(2) fails if the destination appeared in the meantime, so the
	// no-overwrite rule holds even against writers that ignore the lock.
	if err := os.Link(tmp, path); err != nil {
		if errors.Is(err, os.ErrExist) {
			return failure(spec, "already exists; create never overwrites, use edit for an existing file")
		}
		return failure(spec, "%s", localErrText(err))
	}
	syncDir(dir)
	return summary(spec, "created", spec.Snapshot.Path, spec.Snapshot.Content)
}

func localEdit(ctx context.Context, spec Spec, path string) opResult {
	// Resolve symlinks so the rename replaces the file the link points
	// to, not the link itself. Re-resolve under the directory lock and
	// retry if the link moved, so the file that is hashed is the file
	// that is replaced.
	for attempt := 0; attempt < 3; attempt++ {
		real, err := filepath.EvalSymlinks(path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return failure(spec, "does not exist; edit never creates, use create for a new file")
			}
			return failure(spec, "%s", localErrText(err))
		}
		dir := filepath.Dir(real)
		unlock, err := lockDir(ctx, dir)
		if err != nil {
			return failure(spec, "%s", err)
		}
		again, err := filepath.EvalSymlinks(path)
		if err != nil || again != real {
			unlock()
			if err != nil && errors.Is(err, os.ErrNotExist) {
				return failure(spec, "does not exist; edit never creates, use create for a new file")
			}
			continue
		}
		res := localEditLocked(ctx, spec, path, real, dir)
		unlock()
		return res
	}
	return failure(spec, "path kept changing while locking; fetch again and retry")
}

func localEditLocked(ctx context.Context, spec Spec, path, real, dir string) opResult {
	info, err := os.Stat(real)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return failure(spec, "does not exist; edit never creates, use create for a new file")
		}
		return failure(spec, "%s", localErrText(err))
	}
	if !info.Mode().IsRegular() {
		return failure(spec, "not a regular file")
	}
	if info.Size() > protocol.MaxFileBytes {
		return failure(spec, "file is larger than %d bytes; use a shell command request for larger files", protocol.MaxFileBytes)
	}
	current, err := readFileLimited(ctx, real)
	if err != nil {
		return failure(spec, "%s", localErrText(err))
	}
	actual := sha256Hex(current)
	if actual != spec.Snapshot.ExpectedSHA256 {
		return failure(spec, "sha256 mismatch: expected %s, actual %s; fetch the file again, recompute the hash, and retry",
			spec.Snapshot.ExpectedSHA256, actual)
	}
	newContent, err := applyPatch(spec, string(current))
	if err != nil {
		return failure(spec, "%s", err)
	}
	if err := ctx.Err(); err != nil {
		return failure(spec, "%s", err)
	}
	mode := os.FileMode(0o644)
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		mode = os.FileMode(st.Mode & 0o7777)
	} else {
		mode = info.Mode().Perm()
	}
	tmp, err := writeTemp(dir, newContent, mode)
	if err != nil {
		return failure(spec, "%s", localErrText(err))
	}
	defer os.Remove(tmp)
	if err := ctx.Err(); err != nil {
		return failure(spec, "%s", err)
	}
	// The directory lock only binds cooperating writers. Re-check the
	// file's identity and hash right before the rename, so a writer
	// that ignored the lock and changed the file after the first check
	// is caught here instead of being overwritten.
	if now, err := os.Stat(real); err != nil || !sameFileState(info, now) {
		return failure(spec, "file changed while editing; fetch the file again, recompute the hash, and retry")
	}
	if again, err := hashFile(ctx, real); err != nil || again != spec.Snapshot.ExpectedSHA256 {
		return failure(spec, "file changed while editing; fetch the file again, recompute the hash, and retry")
	}
	if err := os.Rename(tmp, real); err != nil {
		return failure(spec, "%s", localErrText(err))
	}
	syncDir(dir)
	return summary(spec, "edited", spec.Snapshot.Path, newContent)
}

func summary(spec Spec, verb, path, content string) opResult {
	return opResult{
		stdout: []byte(fmt.Sprintf("%s %s (%d bytes, sha256 %s)\n",
			verb, path, len(content), sha256Hex([]byte(content)))),
		code: 0,
	}
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// applyPatch parses the request's patch and applies it to current,
// which the caller has already verified against expected_sha256.
func applyPatch(spec Spec, current string) (string, error) {
	patch, err := unidiff.Parse(spec.Snapshot.Patch)
	if err != nil {
		return "", fmt.Errorf("patch is not a valid single-file unified diff: %s", err)
	}
	result, err := patch.Apply(current)
	if err != nil {
		return "", fmt.Errorf("patch does not apply to the current content: %s; fetch the file again and remake the patch", err)
	}
	if len(result) > protocol.MaxFileBytes {
		return "", fmt.Errorf("edited file would be larger than %d bytes; use a shell command request for larger files", protocol.MaxFileBytes)
	}
	return result, nil
}

func readFileLimited(ctx context.Context, path string) ([]byte, error) {
	f, err := openRegular(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return io.ReadAll(io.LimitReader(f, protocol.MaxFileBytes+1))
}

// writeTemp writes content to a new temporary file in dir with the given
// mode and fsyncs it before returning its name.
func writeTemp(dir, content string, mode os.FileMode) (string, error) {
	f, err := os.CreateTemp(dir, ".purrmit-*")
	if err != nil {
		return "", err
	}
	name := f.Name()
	ok := false
	defer func() {
		_ = f.Close()
		if !ok {
			_ = os.Remove(name)
		}
	}()
	if _, err := io.WriteString(f, content); err != nil {
		return "", err
	}
	// CreateTemp makes the file 0600. Set the final mode before the file
	// becomes visible under its real name, so it never appears with a
	// wider mode than intended. syscall.Chmod keeps setuid/setgid/sticky
	// bits that os.Chmod would drop when preserving an edited file's mode.
	if err := syscall.Chmod(name, uint32(mode)); err != nil {
		return "", err
	}
	if err := f.Sync(); err != nil {
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	ok = true
	return name, nil
}

// openRegular opens path without blocking. A FIFO or device would
// otherwise hang the open before the regular-file check can reject it.
func openRegular(path string) (*os.File, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(fd), path), nil
}

// sameFileState reports whether two stats describe the same file in the
// same state: same device and inode, same size, same modification time.
func sameFileState(a, b os.FileInfo) bool {
	if a.Size() != b.Size() || !a.ModTime().Equal(b.ModTime()) {
		return false
	}
	sa, oka := a.Sys().(*syscall.Stat_t)
	sb, okb := b.Sys().(*syscall.Stat_t)
	if oka && okb {
		return sa.Dev == sb.Dev && sa.Ino == sb.Ino
	}
	return os.SameFile(a, b)
}

func hashFile(ctx context.Context, path string) (string, error) {
	f, err := openRegular(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	buf := make([]byte, 32*1024)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, err := f.Read(buf)
		if n > 0 {
			h.Write(buf[:n])
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func lockDir(ctx context.Context, dir string) (func(), error) {
	f, err := os.Open(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("parent directory %s does not exist", dir)
		}
		return nil, err
	}
	unlock, err := flock(ctx, f, syscall.LOCK_EX)
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() {
		unlock()
		_ = f.Close()
	}, nil
}

// flock takes an flock(2) lock, retrying until ctx is done so that a
// contended lock can still be interrupted or time out.
func flock(ctx context.Context, f *os.File, how int) (func(), error) {
	for {
		err := syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB)
		if err == nil {
			return func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("waiting for the file lock: %w", ctx.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func syncDir(dir string) {
	if f, err := os.Open(dir); err == nil {
		_ = f.Sync()
		_ = f.Close()
	}
}

func localErrText(err error) string {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return pe.Err.Error()
	}
	var le *os.LinkError
	if errors.As(err, &le) {
		return le.Err.Error()
	}
	return err.Error()
}

// runSSH executes the file command on an ssh target. The remote side is
// a fixed POSIX shell script generated by purrmit; the agent's content
// travels on stdin and is only consumed after the existence or hash
// check has passed under the remote directory lock. The script needs
// flock, sha256sum, mktemp and readlink on the remote (util-linux and
// coreutils on Linux).
func runSSH(ctx context.Context, spec Spec) opResult {
	if spec.Snapshot.Kind == protocol.KindEdit {
		return runSSHEdit(ctx, spec)
	}
	return runSSHScript(ctx, spec)
}

// runSSHEdit applies an edit on an ssh target in two phases, both after
// approval: read the current content, verify its hash against
// expected_sha256 and apply the patch here, then write the result with
// the remote edit script, which verifies the hash again under the
// remote directory lock before replacing the file. The lock is not
// held between the phases, but the second verification means a change
// in between fails the edit instead of being overwritten.
func runSSHEdit(ctx context.Context, spec Spec) opResult {
	fetchSpec := spec
	fetchSpec.Snapshot.Kind = protocol.KindFetch
	fetched := runSSHScript(ctx, fetchSpec)
	if fetched.code != 0 {
		// Report the failure as the edit the user approved.
		fetched.stderr = strings.Replace(fetched.stderr, "purrmit: fetch ", "purrmit: edit ", 1)
		return fetched
	}
	actual := sha256Hex(fetched.stdout)
	if actual != spec.Snapshot.ExpectedSHA256 {
		return failure(spec, "sha256 mismatch: expected %s, actual %s; fetch the file again, recompute the hash, and retry",
			spec.Snapshot.ExpectedSHA256, actual)
	}
	newContent, err := applyPatch(spec, string(fetched.stdout))
	if err != nil {
		return failure(spec, "%s", err)
	}
	writeSpec := spec
	writeSpec.Snapshot.Content = newContent
	return runSSHScript(ctx, writeSpec)
}

func runSSHScript(ctx context.Context, spec Spec) opResult {
	script := remoteScript(spec)
	args := executor.SSHArgs(spec.Target, script)
	cmd := exec.CommandContext(ctx, "ssh", args...)
	cmd.Stdin = strings.NewReader(spec.Snapshot.Content)
	setProcessGroup(cmd)
	var stdout, stderr cappedBuffer
	stdout.limit = protocol.MaxFileBytes + 1
	if spec.Snapshot.Kind != protocol.KindFetch {
		stdout.limit = 64 * 1024
	}
	stderr.limit = 64 * 1024
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	timedOut := errors.Is(ctx.Err(), context.DeadlineExceeded)
	if err == nil {
		if spec.Snapshot.Kind == protocol.KindFetch && stdout.total > protocol.MaxFileBytes {
			return failure(spec, "file is larger than %d bytes; use a shell command request for larger files", protocol.MaxFileBytes)
		}
		return opResult{stdout: stdout.buf, code: 0}
	}
	code := 1
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() > 0 {
		code = ee.ExitCode()
	}
	msg := strings.TrimSpace(stderr.String())
	if msg == "" {
		msg = fmt.Sprintf("purrmit: %s %s: ssh failed: %v", spec.Snapshot.Kind, spec.Snapshot.Path, err)
	} else if !strings.HasPrefix(msg, "purrmit:") {
		// ssh's own diagnostics (connection failures and the like).
		msg = fmt.Sprintf("purrmit: %s %s: %s", spec.Snapshot.Kind, spec.Snapshot.Path, msg)
	}
	return opResult{stderr: msg + "\n", code: code, timedOut: timedOut}
}

type cappedBuffer struct {
	buf   []byte
	total int
	limit int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	b.total += len(p)
	if room := b.limit - len(b.buf); room > 0 {
		if len(p) > room {
			b.buf = append(b.buf, p[:room]...)
		} else {
			b.buf = append(b.buf, p...)
		}
	}
	return len(p), nil
}

func (b *cappedBuffer) String() string { return string(b.buf) }

func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 5 * time.Second
}

func remoteScript(spec Spec) string {
	snap := spec.Snapshot
	timeoutSec := int(spec.Timeout / time.Second)
	if timeoutSec < 1 {
		timeoutSec = 1
	}
	var b strings.Builder
	fmt.Fprintf(&b, "path=%s\n", executor.QuoteSingle(snap.Path))
	fmt.Fprintf(&b, "cwd=%s\n", executor.QuoteSingle(spec.Cwd))
	fmt.Fprintf(&b, "kind=%s\n", executor.QuoteSingle(snap.Kind))
	fmt.Fprintf(&b, "expected=%s\n", executor.QuoteSingle(snap.ExpectedSHA256))
	fmt.Fprintf(&b, "mode=%s\n", executor.QuoteSingle(fmt.Sprintf("%04o", snap.Mode)))
	fmt.Fprintf(&b, "newsha=%s\n", executor.QuoteSingle(sha256Hex([]byte(snap.Content))))
	fmt.Fprintf(&b, "newsize=%d\n", len(snap.Content))
	fmt.Fprintf(&b, "limit=%d\n", protocol.MaxFileBytes)
	fmt.Fprintf(&b, "lockwait=%d\n", timeoutSec)
	b.WriteString(remoteScriptBody)
	return b.String()
}

const remoteScriptBody = `
fail() { echo "purrmit: $kind $path: $1" >&2; exit 1; }
if [ -n "$cwd" ]; then
  cd -- "$cwd" || fail "cannot cd to $cwd"
fi
case "$kind" in
fetch)
  [ -f "$path" ] || fail "not a regular file"
  exec 9<"$path" || fail "cannot open"
  flock -s -w "$lockwait" 9 || fail "waiting for the file lock timed out"
  head -c $((limit + 1)) <&9
  ;;
create)
  dir=$(dirname -- "$path")
  [ -d "$dir" ] || fail "parent directory $dir does not exist"
  exec 9<"$dir" || fail "cannot open parent directory $dir"
  flock -x -w "$lockwait" 9 || fail "waiting for the file lock timed out"
  if [ -e "$path" ] || [ -L "$path" ]; then
    fail "already exists; create never overwrites, use edit for an existing file"
  fi
  tmp=$(mktemp "$dir/.purrmit-XXXXXX") || fail "cannot create a temporary file in $dir"
  trap 'rm -f -- "$tmp"' EXIT
  cat > "$tmp" || fail "cannot write the new content"
  chmod "$mode" -- "$tmp" || fail "cannot set mode $mode"
  ln -- "$tmp" "$path" || fail "already exists; create never overwrites, use edit for an existing file"
  rm -f -- "$tmp"
  trap - EXIT
  printf 'created %s (%s bytes, sha256 %s)\n' "$path" "$newsize" "$newsha"
  ;;
edit)
  [ -f "$path" ] || fail "does not exist or is not a regular file; edit never creates, use create for a new file"
  attempt=0
  real=
  while [ "$attempt" -lt 3 ]; do
    real=$(readlink -f -- "$path") || fail "cannot resolve the path"
    dir=$(dirname -- "$real")
    exec 9<"$dir" || fail "cannot open parent directory $dir"
    flock -x -w "$lockwait" 9 || fail "waiting for the file lock timed out"
    again=$(readlink -f -- "$path") || fail "cannot resolve the path"
    if [ "$again" = "$real" ]; then
      break
    fi
    exec 9<&-
    real=
    attempt=$((attempt + 1))
  done
  [ -n "$real" ] || fail "path kept changing while locking; fetch again and retry"
  [ -f "$real" ] || fail "not a regular file"
  size=$(wc -c < "$real" | tr -d ' ')
  if [ "$size" -gt "$limit" ]; then
    fail "file is larger than $limit bytes; use a shell command request for larger files"
  fi
  actual=$(sha256sum -- "$real") || fail "cannot hash the current content"
  actual=${actual%% *}
  if [ "$actual" != "$expected" ]; then
    fail "sha256 mismatch: expected $expected, actual $actual; fetch the file again, recompute the hash, and retry"
  fi
  tmp=$(mktemp "$dir/.purrmit-XXXXXX") || fail "cannot create a temporary file in $dir"
  trap 'rm -f -- "$tmp"' EXIT
  cat > "$tmp" || fail "cannot write the new content"
  chmod --reference="$real" -- "$tmp" || fail "cannot preserve the file mode"
  mv -- "$tmp" "$real" || fail "cannot move the new content into place"
  trap - EXIT
  printf 'edited %s (%s bytes, sha256 %s)\n' "$path" "$newsize" "$newsha"
  ;;
esac
`
