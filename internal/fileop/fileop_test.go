package fileop

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nananek/purrmit/internal/config"
	"github.com/nananek/purrmit/internal/executor"
	"github.com/nananek/purrmit/internal/protocol"
)

// patchReplace is a one-line unified diff replacing oldLine with newLine.
func patchReplace(oldLine, newLine string) string {
	return "@@ -1 +1 @@\n-" + oldLine + "\n+" + newLine + "\n"
}

func hashOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func localSpec(cwd string, snap protocol.Snapshot) Spec {
	return Spec{
		TargetName: "local",
		Target:     config.Target{Type: "local"},
		Snapshot:   snap,
		Cwd:        cwd,
		Timeout:    10 * time.Second,
	}
}

func run(t *testing.T, spec Spec) (executor.Result, string, string) {
	t.Helper()
	h, err := Start(spec)
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr strings.Builder
	for ev := range h.Output() {
		if ev.Stream == executor.StreamStdout {
			stdout.Write(ev.Data)
		} else {
			stderr.Write(ev.Data)
		}
	}
	<-h.Done()
	return h.Result(), stdout.String(), stderr.String()
}

func TestFetchCreateEditLocal(t *testing.T) {
	dir := t.TempDir()

	// create a new file, with an explicit mode.
	res, out, errOut := run(t, localSpec(dir, protocol.Snapshot{
		Kind: protocol.KindCreate, Path: "app.conf", Content: "key = 1\n", Mode: 0o600,
	}))
	if res.Code != 0 {
		t.Fatalf("create code=%d stderr=%q", res.Code, errOut)
	}
	if !strings.Contains(out, "created app.conf") || !strings.Contains(out, hashOf("key = 1\n")) {
		t.Fatalf("create stdout = %q", out)
	}
	info, err := os.Stat(filepath.Join(dir, "app.conf"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o, want 600", info.Mode().Perm())
	}

	// fetch returns exactly the file bytes.
	res, out, errOut = run(t, localSpec(dir, protocol.Snapshot{
		Kind: protocol.KindFetch, Path: "app.conf",
	}))
	if res.Code != 0 || out != "key = 1\n" {
		t.Fatalf("fetch code=%d out=%q stderr=%q", res.Code, out, errOut)
	}

	// edit with the hash computed from the fetched content.
	res, out, errOut = run(t, localSpec(dir, protocol.Snapshot{
		Kind: protocol.KindEdit, Path: "app.conf",
		Patch: patchReplace("key = 1", "key = 2"), ExpectedSHA256: hashOf(out),
	}))
	if res.Code != 0 {
		t.Fatalf("edit code=%d stderr=%q", res.Code, errOut)
	}
	data, err := os.ReadFile(filepath.Join(dir, "app.conf"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "key = 2\n" {
		t.Fatalf("content after edit = %q", data)
	}
	info, err = os.Stat(filepath.Join(dir, "app.conf"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode after edit = %o, want preserved 600", info.Mode().Perm())
	}
}

func TestCreateNeverOverwrites(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "exists.txt")
	if err := os.WriteFile(path, []byte("old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, _, errOut := run(t, localSpec(dir, protocol.Snapshot{
		Kind: protocol.KindCreate, Path: "exists.txt", Content: "new\n", Mode: 0o644,
	}))
	if res.Code == 0 || !strings.Contains(errOut, "already exists") {
		t.Fatalf("create over existing: code=%d stderr=%q", res.Code, errOut)
	}
	data, _ := os.ReadFile(path)
	if string(data) != "old\n" {
		t.Fatalf("existing file was overwritten: %q", data)
	}

	// A dangling symlink also counts as existing.
	if err := os.Symlink(filepath.Join(dir, "nowhere"), filepath.Join(dir, "link.txt")); err != nil {
		t.Fatal(err)
	}
	res, _, errOut = run(t, localSpec(dir, protocol.Snapshot{
		Kind: protocol.KindCreate, Path: "link.txt", Content: "new\n", Mode: 0o644,
	}))
	if res.Code == 0 || !strings.Contains(errOut, "already exists") {
		t.Fatalf("create over dangling symlink: code=%d stderr=%q", res.Code, errOut)
	}
}

func TestEditRejectsStaleHash(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.conf")
	if err := os.WriteFile(path, []byte("current\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// The agent hashed an older version of the file.
	res, _, errOut := run(t, localSpec(dir, protocol.Snapshot{
		Kind: protocol.KindEdit, Path: "app.conf",
		Patch: patchReplace("older", "new"), ExpectedSHA256: hashOf("older\n"),
	}))
	if res.Code == 0 || !strings.Contains(errOut, "sha256 mismatch") {
		t.Fatalf("stale edit: code=%d stderr=%q", res.Code, errOut)
	}
	if !strings.Contains(errOut, hashOf("current\n")) {
		t.Fatalf("mismatch message should name the actual hash: %q", errOut)
	}
	data, _ := os.ReadFile(path)
	if string(data) != "current\n" {
		t.Fatalf("file changed despite mismatch: %q", data)
	}
	// No temporary file is left behind.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("leftover files in dir: %v", entries)
	}
}

func TestEditMissingAndFetchErrors(t *testing.T) {
	dir := t.TempDir()
	res, _, errOut := run(t, localSpec(dir, protocol.Snapshot{
		Kind: protocol.KindEdit, Path: "missing.txt",
		Patch: patchReplace("old", "new"), ExpectedSHA256: hashOf(""),
	}))
	if res.Code == 0 || !strings.Contains(errOut, "does not exist") {
		t.Fatalf("edit missing: code=%d stderr=%q", res.Code, errOut)
	}
	if _, err := os.Stat(filepath.Join(dir, "missing.txt")); !os.IsNotExist(err) {
		t.Fatal("edit created the file")
	}

	res, _, errOut = run(t, localSpec(dir, protocol.Snapshot{
		Kind: protocol.KindFetch, Path: "missing.txt",
	}))
	if res.Code == 0 || errOut == "" {
		t.Fatalf("fetch missing: code=%d stderr=%q", res.Code, errOut)
	}

	res, _, errOut = run(t, localSpec(dir, protocol.Snapshot{
		Kind: protocol.KindCreate, Path: "no/such/dir/file.txt", Content: "x", Mode: 0o644,
	}))
	if res.Code == 0 || !strings.Contains(errOut, "parent directory") {
		t.Fatalf("create in missing dir: code=%d stderr=%q", res.Code, errOut)
	}

	// A directory is not fetchable or editable.
	if err := os.Mkdir(filepath.Join(dir, "subdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	res, _, errOut = run(t, localSpec(dir, protocol.Snapshot{
		Kind: protocol.KindFetch, Path: "subdir",
	}))
	if res.Code == 0 || !strings.Contains(errOut, "not a regular file") {
		t.Fatalf("fetch directory: code=%d stderr=%q", res.Code, errOut)
	}
}

func TestFetchTooLarge(t *testing.T) {
	dir := t.TempDir()
	big := strings.Repeat("a", protocol.MaxFileBytes+1)
	if err := os.WriteFile(filepath.Join(dir, "big.txt"), []byte(big), 0o644); err != nil {
		t.Fatal(err)
	}
	res, out, errOut := run(t, localSpec(dir, protocol.Snapshot{
		Kind: protocol.KindFetch, Path: "big.txt",
	}))
	if res.Code == 0 || out != "" || !strings.Contains(errOut, "larger than") {
		t.Fatalf("fetch too large: code=%d outlen=%d stderr=%q", res.Code, len(out), errOut)
	}
}

func TestEditThroughSymlinkKeepsLink(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real.conf")
	if err := os.WriteFile(real, []byte("old\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, filepath.Join(dir, "link.conf")); err != nil {
		t.Fatal(err)
	}
	res, _, errOut := run(t, localSpec(dir, protocol.Snapshot{
		Kind: protocol.KindEdit, Path: "link.conf",
		Patch: patchReplace("old", "new"), ExpectedSHA256: hashOf("old\n"),
	}))
	if res.Code != 0 {
		t.Fatalf("edit through symlink: code=%d stderr=%q", res.Code, errOut)
	}
	fi, err := os.Lstat(filepath.Join(dir, "link.conf"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("symlink was replaced by a regular file")
	}
	data, _ := os.ReadFile(real)
	if string(data) != "new\n" {
		t.Fatalf("real file = %q", data)
	}
	info, _ := os.Stat(real)
	if info.Mode().Perm() != 0o640 {
		t.Fatalf("mode = %o, want preserved 640", info.Mode().Perm())
	}
}

// Two edits based on the same fetched content race: the lock serializes
// the hash check and the write, so exactly one lands and the other sees
// a hash mismatch instead of silently overwriting.
func TestConcurrentEditsOnlyOneLands(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.conf")
	if err := os.WriteFile(path, []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	specs := []Spec{
		localSpec(dir, protocol.Snapshot{Kind: protocol.KindEdit, Path: "app.conf", Patch: patchReplace("base", "one"), ExpectedSHA256: hashOf("base\n")}),
		localSpec(dir, protocol.Snapshot{Kind: protocol.KindEdit, Path: "app.conf", Patch: patchReplace("base", "two"), ExpectedSHA256: hashOf("base\n")}),
	}
	type outcome struct {
		code   int
		stderr string
	}
	results := make(chan outcome, len(specs))
	for _, spec := range specs {
		go func(spec Spec) {
			h, err := Start(spec)
			if err != nil {
				results <- outcome{code: -1, stderr: err.Error()}
				return
			}
			var stderr strings.Builder
			for ev := range h.Output() {
				if ev.Stream == executor.StreamStderr {
					stderr.Write(ev.Data)
				}
			}
			<-h.Done()
			results <- outcome{code: h.Result().Code, stderr: stderr.String()}
		}(spec)
	}
	successes := 0
	for range specs {
		o := <-results
		if o.code == 0 {
			successes++
		} else if !strings.Contains(o.stderr, "sha256 mismatch") {
			t.Fatalf("losing edit stderr = %q", o.stderr)
		}
	}
	if successes != 1 {
		t.Fatalf("successes = %d, want exactly 1", successes)
	}
	data, _ := os.ReadFile(path)
	if string(data) != "one\n" && string(data) != "two\n" {
		t.Fatalf("final content = %q", data)
	}
}

// The ssh target runs a generated shell script on the remote. A fake
// ssh that executes its last argument locally exercises that script end
// to end, including the lock, the hash check and the no-overwrite rule.
func TestFileCommandsOverFakeSSH(t *testing.T) {
	binDir := t.TempDir()
	script := "#!/bin/sh\nfor last; do :; done\nexec /bin/sh -c \"$last\"\n"
	if err := os.WriteFile(filepath.Join(binDir, "ssh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	dir := t.TempDir()
	spec := func(snap protocol.Snapshot) Spec {
		return Spec{
			TargetName: "prod",
			Target:     config.Target{Type: "ssh", Destination: "deploy@prod.example"},
			Snapshot:   snap,
			Cwd:        dir,
			Timeout:    10 * time.Second,
		}
	}

	res, out, errOut := run(t, spec(protocol.Snapshot{
		Kind: protocol.KindCreate, Path: "app.conf", Content: "key = 1\n", Mode: 0o600,
	}))
	if res.Code != 0 {
		t.Fatalf("ssh create code=%d stderr=%q", res.Code, errOut)
	}
	if !strings.Contains(out, "created app.conf") {
		t.Fatalf("ssh create stdout = %q", out)
	}
	info, err := os.Stat(filepath.Join(dir, "app.conf"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("ssh create mode = %o, want 600", info.Mode().Perm())
	}

	res, _, errOut = run(t, spec(protocol.Snapshot{
		Kind: protocol.KindCreate, Path: "app.conf", Content: "overwrite\n", Mode: 0o644,
	}))
	if res.Code == 0 || !strings.Contains(errOut, "already exists") {
		t.Fatalf("ssh create over existing: code=%d stderr=%q", res.Code, errOut)
	}

	res, out, errOut = run(t, spec(protocol.Snapshot{Kind: protocol.KindFetch, Path: "app.conf"}))
	if res.Code != 0 || out != "key = 1\n" {
		t.Fatalf("ssh fetch code=%d out=%q stderr=%q", res.Code, out, errOut)
	}

	res, _, errOut = run(t, spec(protocol.Snapshot{
		Kind: protocol.KindEdit, Path: "app.conf",
		Patch: patchReplace("key = 1", "key = 2"), ExpectedSHA256: hashOf("stale\n"),
	}))
	if res.Code == 0 || !strings.Contains(errOut, "sha256 mismatch") {
		t.Fatalf("ssh stale edit: code=%d stderr=%q", res.Code, errOut)
	}
	data, _ := os.ReadFile(filepath.Join(dir, "app.conf"))
	if string(data) != "key = 1\n" {
		t.Fatalf("ssh stale edit changed the file: %q", data)
	}

	res, out, errOut = run(t, spec(protocol.Snapshot{
		Kind: protocol.KindEdit, Path: "app.conf",
		Patch: patchReplace("key = 1", "key = 2"), ExpectedSHA256: hashOf("key = 1\n"),
	}))
	if res.Code != 0 {
		t.Fatalf("ssh edit code=%d stderr=%q", res.Code, errOut)
	}
	data, _ = os.ReadFile(filepath.Join(dir, "app.conf"))
	if string(data) != "key = 2\n" {
		t.Fatalf("ssh edit content = %q", data)
	}
	info, _ = os.Stat(filepath.Join(dir, "app.conf"))
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("ssh edit mode = %o, want preserved 600", info.Mode().Perm())
	}

	// A path with quotes and shell metacharacters is data, not code.
	tricky := "a'b $(touch pwned).txt"
	res, _, errOut = run(t, spec(protocol.Snapshot{
		Kind: protocol.KindCreate, Path: tricky, Content: "safe\n", Mode: 0o644,
	}))
	if res.Code != 0 {
		t.Fatalf("ssh create tricky path code=%d stderr=%q", res.Code, errOut)
	}
	if _, err := os.Stat(filepath.Join(dir, "pwned")); !os.IsNotExist(err) {
		t.Fatal("path was executed as shell code")
	}
	data, err = os.ReadFile(filepath.Join(dir, tricky))
	if err != nil || string(data) != "safe\n" {
		t.Fatalf("tricky path content = %q, %v", data, err)
	}
}

func TestFetchFIFOAndEditTooLargeDoNotHang(t *testing.T) {
	dir := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(dir, "pipe"), 0o644); err != nil {
		t.Fatal(err)
	}
	spec := localSpec(dir, protocol.Snapshot{Kind: protocol.KindFetch, Path: "pipe"})
	spec.Timeout = 2 * time.Second
	res, _, errOut := run(t, spec)
	if res.Code == 0 || !strings.Contains(errOut, "not a regular file") {
		t.Fatalf("fetch fifo: code=%d stderr=%q", res.Code, errOut)
	}

	big := strings.Repeat("a", protocol.MaxFileBytes+1)
	if err := os.WriteFile(filepath.Join(dir, "big.txt"), []byte(big), 0o644); err != nil {
		t.Fatal(err)
	}
	res, _, errOut = run(t, localSpec(dir, protocol.Snapshot{
		Kind: protocol.KindEdit, Path: "big.txt",
		Patch: patchReplace("a", "small"), ExpectedSHA256: hashOf(big),
	}))
	if res.Code == 0 || !strings.Contains(errOut, "larger than") {
		t.Fatalf("edit too large: code=%d stderr=%q", res.Code, errOut)
	}
}
