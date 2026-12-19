package audit

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoggerWritesJSONLAndPermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	l, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o, want 600", info.Mode().Perm())
	}
	rec := RequestRecord{
		Type: "request", Time: TimeString(time.Unix(100, 0)), ID: "abc",
		NodeName: "muse", NodeTags: []string{"tag:muse-agent"}, RemoteIP: "100.64.0.2",
		KeyFingerprint: "SHA256:xxxx", KeyComment: "key", Target: "local",
		Cwd: "/tmp", Command: "echo hi", Explanation: "説明", TimeoutSec: 300, Digest: "deadbeef",
	}
	if err := l.Log(rec); err != nil {
		t.Fatal(err)
	}
	if err := l.Log(DecisionRecord{Type: "decision", Time: TimeString(time.Unix(101, 0)), ID: "abc", Decision: "denied", Reason: "no"}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d lines, want 2", len(lines))
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &got); err != nil {
		t.Fatal(err)
	}
	if got["type"] != "request" || got["id"] != "abc" || got["command"] != "echo hi" || got["explanation"] != "説明" {
		t.Fatalf("unexpected record: %v", got)
	}
	if got["time"] != "1970-01-01T00:01:40Z" {
		t.Fatalf("time = %v", got["time"])
	}
	var d map[string]any
	if err := json.Unmarshal([]byte(lines[1]), &d); err != nil {
		t.Fatal(err)
	}
	if d["decision"] != "denied" || d["reason"] != "no" {
		t.Fatalf("unexpected decision: %v", d)
	}
	if _, ok := d["question"]; ok {
		t.Fatal("empty question should be omitted")
	}
}

func TestLoggerRotation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.jsonl")
	l, err := OpenWithLimits(path, 200, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	for i := 0; i < 20; i++ {
		if err := l.Log(DecisionRecord{Type: "decision", Time: TimeString(time.Unix(int64(i), 0)), ID: strings.Repeat("a", 20), Decision: "denied", Reason: "reason"}); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
		info, err := os.Stat(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode = %o, want 600", e.Name(), info.Mode().Perm())
		}
		if info.Size() > 250 {
			t.Fatalf("%s size = %d, too large", e.Name(), info.Size())
		}
	}
	if len(names) > 3 {
		t.Fatalf("too many log files: %v", names)
	}
	for _, want := range []string{"audit.jsonl", "audit.jsonl.1", "audit.jsonl.2"} {
		found := false
		for _, n := range names {
			if n == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("missing rotated file %s in %v", want, names)
		}
	}
	// Every line in every file must be valid JSON.
	for _, name := range names {
		f, err := os.Open(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			var m map[string]any
			if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
				t.Fatalf("%s contains invalid JSON: %v", name, err)
			}
		}
		_ = f.Close()
	}
}
