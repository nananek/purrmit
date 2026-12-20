package protocol

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

func defaultOpts() Options {
	return Options{
		DefaultExecTimeoutSec: 300,
		MaxExecTimeoutSec:     3600,
		TargetExists: func(name string) bool {
			return name == "local" || name == "prod"
		},
	}
}

func TestValidateValidMinimalAndFull(t *testing.T) {
	res, perr := Validate([]byte(`{"explanation":"echo を実行します","target":"local","command":"echo hi"}`), defaultOpts())
	if perr != nil {
		t.Fatalf("unexpected error: %v", perr)
	}
	if len(res.ID) != 32 {
		t.Fatalf("id length = %d, want 32", len(res.ID))
	}
	if res.Snapshot.TimeoutSec != 300 {
		t.Fatalf("timeout = %d, want 300", res.Snapshot.TimeoutSec)
	}
	if res.Snapshot.Cwd != "" {
		t.Fatalf("cwd = %q, want empty", res.Snapshot.Cwd)
	}
	if len(res.Digest) != 64 {
		t.Fatalf("digest length = %d, want 64", len(res.Digest))
	}

	full := `{
		"explanation":"prod の状態を確認します\n2 行目",
		"target":"prod",
		"command":"systemctl status app && echo 'ok'",
		"cwd":"/srv/app",
		"timeout_sec":120
	}`
	res2, perr := Validate([]byte(full), defaultOpts())
	if perr != nil {
		t.Fatalf("unexpected error: %v", perr)
	}
	if res2.Snapshot.Cwd != "/srv/app" || res2.Snapshot.TimeoutSec != 120 {
		t.Fatalf("unexpected snapshot: %+v", res2.Snapshot)
	}
	if res.ID == res2.ID {
		t.Fatalf("request ids should be random")
	}
	// Digest must be deterministic for the same normalized snapshot.
	if res2.Digest != Digest(res2.Snapshot) {
		t.Fatalf("digest mismatch")
	}
	if res2.Digest == Digest(res.Snapshot) {
		t.Fatalf("different requests must have different digests")
	}
}

func TestValidateTableErrors(t *testing.T) {
	cases := []struct {
		name string
		body string
		code string
	}{
		{"empty", "", CodeInvalidRequest},
		{"whitespace", "  \n", CodeInvalidRequest},
		{"bad json", `{"explanation":`, CodeInvalidRequest},
		{"array", `[]`, CodeInvalidRequest},
		{"null", `null`, CodeInvalidRequest},
		{"multiple values", `{"explanation":"a","target":"local","command":"b"} {"x":1}`, CodeInvalidRequest},
		{"unknown field", `{"explanation":"a","target":"local","command":"b","extra":1}`, CodeInvalidRequest},
		{"duplicate field", `{"explanation":"a","explanation":"b","target":"local","command":"c"}`, CodeInvalidRequest},
		{"missing explanation", `{"target":"local","command":"c"}`, CodeInvalidRequest},
		{"blank explanation", `{"explanation":"   \t","target":"local","command":"c"}`, CodeInvalidRequest},
		{"explanation too long", `{"explanation":"` + strings.Repeat("a", 4097) + `","target":"local","command":"c"}`, CodeInvalidRequest},
		{"explanation NUL", `{"explanation":"a\u0000b","target":"local","command":"c"}`, CodeInvalidRequest},
		{"explanation null", `{"explanation":null,"target":"local","command":"c"}`, CodeInvalidRequest},
		{"explanation number", `{"explanation":1,"target":"local","command":"c"}`, CodeInvalidRequest},
		{"missing target", `{"explanation":"a","command":"c"}`, CodeInvalidRequest},
		{"empty target", `{"explanation":"a","target":"","command":"c"}`, CodeInvalidRequest},
		{"unknown target", `{"explanation":"a","target":"nope","command":"c"}`, CodeUnknownTarget},
		{"missing command", `{"explanation":"a","target":"local"}`, CodeInvalidRequest},
		{"empty command", `{"explanation":"a","target":"local","command":""}`, CodeInvalidRequest},
		{"command too long", `{"explanation":"a","target":"local","command":"` + strings.Repeat("a", 32769) + `"}`, CodeInvalidRequest},
		{"command NUL", `{"explanation":"a","target":"local","command":"a\u0000b"}`, CodeInvalidRequest},
		{"cwd null", `{"explanation":"a","target":"local","command":"c","cwd":null}`, CodeInvalidRequest},
		{"cwd empty", `{"explanation":"a","target":"local","command":"c","cwd":""}`, CodeInvalidRequest},
		{"cwd relative", `{"explanation":"a","target":"local","command":"c","cwd":"tmp"}`, CodeInvalidRequest},
		{"cwd control", `{"explanation":"a","target":"local","command":"c","cwd":"/tmp/\u0001"}`, CodeInvalidRequest},
		{"cwd newline", `{"explanation":"a","target":"local","command":"c","cwd":"/tmp/\n"}`, CodeInvalidRequest},
		{"cwd too long", `{"explanation":"a","target":"local","command":"c","cwd":"/` + strings.Repeat("a", 4096) + `"}`, CodeInvalidRequest},
		{"timeout zero", `{"explanation":"a","target":"local","command":"c","timeout_sec":0}`, CodeInvalidRequest},
		{"timeout negative", `{"explanation":"a","target":"local","command":"c","timeout_sec":-1}`, CodeInvalidRequest},
		{"timeout too large", `{"explanation":"a","target":"local","command":"c","timeout_sec":3601}`, CodeInvalidRequest},
		{"timeout float", `{"explanation":"a","target":"local","command":"c","timeout_sec":1.5}`, CodeInvalidRequest},
		{"timeout string", `{"explanation":"a","target":"local","command":"c","timeout_sec":"10"}`, CodeInvalidRequest},
		{"timeout null", `{"explanation":"a","target":"local","command":"c","timeout_sec":null}`, CodeInvalidRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, perr := Validate([]byte(tc.body), defaultOpts())
			if perr == nil {
				t.Fatalf("expected error")
			}
			if perr.Code != tc.code {
				t.Fatalf("code = %q, want %q (%s)", perr.Code, tc.code, perr.Message)
			}
		})
	}
}

func TestValidateBoundaries(t *testing.T) {
	body := `{"explanation":"` + strings.Repeat("あ", 4096/3) + `","target":"local","command":"` + strings.Repeat("c", 32768) + `","cwd":"/` + strings.Repeat("p", 4095) + `","timeout_sec":3600}`
	if len(body) > MaxRequestBytes {
		t.Fatalf("test body is unexpectedly large: %d", len(body))
	}
	res, perr := Validate([]byte(body), defaultOpts())
	if perr != nil {
		t.Fatalf("unexpected error: %v", perr)
	}
	if res.Snapshot.TimeoutSec != 3600 {
		t.Fatalf("timeout = %d", res.Snapshot.TimeoutSec)
	}
}

func TestReadAndValidateLimit(t *testing.T) {
	valid := `{"explanation":"a","target":"local","command":"b"}`
	if len(valid) >= MaxRequestBytes {
		t.Fatal("bad fixture")
	}
	_, perr := ReadAndValidate(strings.NewReader(valid), defaultOpts())
	if perr != nil {
		t.Fatalf("unexpected error: %v", perr)
	}
	over := valid + strings.Repeat(" ", MaxRequestBytes-len(valid)+1)
	_, perr = ReadAndValidate(strings.NewReader(over), defaultOpts())
	if perr == nil || perr.Code != CodeInvalidRequest {
		t.Fatalf("expected invalid_request for over-limit input, got %v", perr)
	}
}

func TestEventEncoding(t *testing.T) {
	cases := []struct {
		name string
		v    any
		want map[string]any
	}{
		{"pending", NewPending("abc", "2026-12-19T10:30:00Z"), map[string]any{"event": "pending", "id": "abc", "expires_at": "2026-12-19T10:30:00Z", "guide": ShortGuide}},
		{"approved", NewApproved("abc"), map[string]any{"event": "approved", "id": "abc"}},
		{"denied", NewDenied("abc", "理由"), map[string]any{"event": "denied", "id": "abc", "reason": "理由"}},
		{"question", NewQuestion("abc", "なぜ？"), map[string]any{"event": "question", "id": "abc", "question": "なぜ？"}},
		{"timeout", NewTimeout("abc"), map[string]any{"event": "timeout", "id": "abc", "phase": "approval"}},
		{"stdout", NewData("stdout", []byte("hello\n")), map[string]any{"event": "stdout", "data": base64.StdEncoding.EncodeToString([]byte("hello\n"))}},
		{"stderr", NewData("stderr", []byte("err")), map[string]any{"event": "stderr", "data": base64.StdEncoding.EncodeToString([]byte("err"))}},
		{"exit", NewExit(3, true), map[string]any{"event": "exit", "code": float64(3), "timed_out": true}},
		{"error", NewError(CodeBusy, "too many"), map[string]any{"event": "error", "code": "busy", "message": "too many", "guide": ShortGuide}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b, err := EncodeEvent(tc.v)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.HasSuffix(b, []byte("\n")) {
				t.Fatalf("encoded event must end with newline")
			}
			var got map[string]any
			if err := json.Unmarshal(b, &got); err != nil {
				t.Fatal(err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			for k, v := range tc.want {
				if got[k] != v {
					t.Fatalf("%s = %v, want %v", k, got[k], v)
				}
			}
		})
	}
	var buf bytes.Buffer
	if err := WriteEvent(&buf, NewApproved("x")); err != nil {
		t.Fatal(err)
	}
	if buf.Len() == 0 || !bytes.HasSuffix(buf.Bytes(), []byte("\n")) {
		t.Fatalf("WriteEvent output = %q", buf.String())
	}
}

func TestHelloEventEncoding(t *testing.T) {
	targets := []HelloTarget{
		{Name: "local", Type: "local"},
		{Name: "prod", Type: "ssh", Cwd: "/srv/app"},
	}
	ev := NewHello("ガイド本文", targets, HelloLimits{DefaultExecTimeoutSec: 300, MaxExecTimeoutSec: 3600})
	b, err := EncodeEvent(ev)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got["event"] != "hello" || got["guide"] != "ガイド本文" {
		t.Fatalf("hello event = %v", got)
	}
	limits, ok := got["limits"].(map[string]any)
	if !ok || limits["default_exec_timeout_sec"] != float64(300) || limits["max_exec_timeout_sec"] != float64(3600) {
		t.Fatalf("limits = %v", got["limits"])
	}
	gotTargets, ok := got["targets"].([]any)
	if !ok || len(gotTargets) != 2 {
		t.Fatalf("targets = %v", got["targets"])
	}
	first, _ := gotTargets[0].(map[string]any)
	if first["name"] != "local" || first["type"] != "local" {
		t.Fatalf("first target = %v", gotTargets[0])
	}
	if _, has := first["cwd"]; has {
		t.Fatalf("target without cwd must omit the field: %v", first)
	}
	second, _ := gotTargets[1].(map[string]any)
	if second["name"] != "prod" || second["type"] != "ssh" || second["cwd"] != "/srv/app" {
		t.Fatalf("second target = %v", gotTargets[1])
	}
	if _, has := second["destination"]; has {
		t.Fatalf("hello targets must not expose destinations: %v", second)
	}
	if _, has := second["port"]; has {
		t.Fatalf("hello targets must not expose ports: %v", second)
	}
}

func TestHelloGuideMentionsEssentials(t *testing.T) {
	for _, want := range []string{
		"hello", "request", "fetch", "create", "edit",
		"explanation", "target", "cwd", "timeout_sec",
		"command", "path", "content", "mode", "patch", "expected_sha256",
		"sed", "redirection", "approval", "docs/cloud-agent.md",
	} {
		if !strings.Contains(HelloGuide, want) {
			t.Fatalf("guide does not mention %q", want)
		}
	}
	if strings.TrimSpace(ShortGuide) == "" {
		t.Fatal("short guide must not be blank")
	}
}

func TestQuestionAndReasonValidation(t *testing.T) {
	if err := ValidateQuestionText(""); err == nil {
		t.Fatal("blank question must be rejected")
	}
	if err := ValidateQuestionText(" \t"); err == nil {
		t.Fatal("whitespace question must be rejected")
	}
	if err := ValidateQuestionText("a\nb"); err == nil {
		t.Fatal("multiline question must be rejected")
	}
	if err := ValidateQuestionText(strings.Repeat("a", 4097)); err == nil {
		t.Fatal("long question must be rejected")
	}
	if err := ValidateQuestionText("理由を教えてください"); err != nil {
		t.Fatalf("valid question rejected: %v", err)
	}
	if err := ValidateReasonText(""); err != nil {
		t.Fatalf("empty reason must be allowed: %v", err)
	}
	if err := ValidateReasonText("a\r\nb"); err == nil {
		t.Fatal("multiline reason must be rejected")
	}
	if err := ValidateReasonText(strings.Repeat("a", 4097)); err == nil {
		t.Fatal("long reason must be rejected")
	}
}

func TestValidateFileKinds(t *testing.T) {

	res, perr := ValidateKind([]byte(`{"explanation":"設定を読む","target":"local","path":"app.conf"}`), KindFetch, defaultOpts())
	if perr != nil {
		t.Fatalf("fetch: %v", perr)
	}
	if res.Snapshot.Kind != KindFetch || res.Snapshot.Path != "app.conf" {
		t.Fatalf("fetch snapshot = %+v", res.Snapshot)
	}

	res, perr = ValidateKind([]byte(`{"explanation":"作る","target":"local","path":"/tmp/new.conf","content":"a\nb\n"}`), KindCreate, defaultOpts())
	if perr != nil {
		t.Fatalf("create: %v", perr)
	}
	if res.Snapshot.Mode != DefaultCreateMode {
		t.Fatalf("create mode = %o, want %o", res.Snapshot.Mode, DefaultCreateMode)
	}
	if res.Snapshot.ContentSHA256() == "" || len(res.Snapshot.ContentSHA256()) != 64 {
		t.Fatalf("content hash = %q", res.Snapshot.ContentSHA256())
	}

	res, perr = ValidateKind([]byte(`{"explanation":"作る","target":"local","path":"x","content":"","mode":"0600"}`), KindCreate, defaultOpts())
	if perr != nil {
		t.Fatalf("create empty with mode: %v", perr)
	}
	if res.Snapshot.Mode != 0o600 || res.Snapshot.Content != "" {
		t.Fatalf("create snapshot = %+v", res.Snapshot)
	}

	res, perr = ValidateKind([]byte(`{"explanation":"直す","target":"prod","path":"/srv/app.conf","patch":"@@ -1 +1 @@\n-old\n+new\n","expected_sha256":"01d09d19c2139a46aebfb577780d123d7396e97201bc7ead210a2ebff8239dee"}`), KindEdit, defaultOpts())
	if perr != nil {
		t.Fatalf("edit: %v", perr)
	}
	if res.Snapshot.ExpectedSHA256 != "01d09d19c2139a46aebfb577780d123d7396e97201bc7ead210a2ebff8239dee" || res.Snapshot.Patch != "@@ -1 +1 @@\n-old\n+new\n" {
		t.Fatalf("edit snapshot = %+v", res.Snapshot)
	}
}

func TestValidateFileKindErrors(t *testing.T) {
	hash := strings.Repeat("a", 64)
	cases := []struct {
		name string
		kind string
		body string
	}{
		{"fetch missing path", KindFetch, `{"explanation":"a","target":"local"}`},
		{"fetch with content", KindFetch, `{"explanation":"a","target":"local","path":"x","content":"y"}`},
		{"fetch with command", KindFetch, `{"explanation":"a","target":"local","path":"x","command":"cat x"}`},
		{"create missing content", KindCreate, `{"explanation":"a","target":"local","path":"x"}`},
		{"create with expected hash", KindCreate, `{"explanation":"a","target":"local","path":"x","content":"y","expected_sha256":"` + hash + `"}`},
		{"create bad mode text", KindCreate, `{"explanation":"a","target":"local","path":"x","content":"y","mode":"rwx"}`},
		{"create mode setuid", KindCreate, `{"explanation":"a","target":"local","path":"x","content":"y","mode":"4755"}`},
		{"create mode number", KindCreate, `{"explanation":"a","target":"local","path":"x","content":"y","mode":420}`},
		{"edit missing hash", KindEdit, `{"explanation":"a","target":"local","path":"x","patch":"@@ -1 +1 @@\n-a\n+b\n"}`},
		{"edit short hash", KindEdit, `{"explanation":"a","target":"local","path":"x","patch":"@@ -1 +1 @@\n-a\n+b\n","expected_sha256":"abc"}`},
		{"edit uppercase hash", KindEdit, `{"explanation":"a","target":"local","path":"x","patch":"@@ -1 +1 @@\n-a\n+b\n","expected_sha256":"` + strings.Repeat("A", 64) + `"}`},
		{"edit with mode", KindEdit, `{"explanation":"a","target":"local","path":"x","patch":"@@ -1 +1 @@\n-a\n+b\n","expected_sha256":"` + hash + `","mode":"0644"}`},
		{"edit missing patch", KindEdit, `{"explanation":"a","target":"local","path":"x","expected_sha256":"` + hash + `"}`},
		{"edit invalid patch", KindEdit, `{"explanation":"a","target":"local","path":"x","patch":"not a patch\n","expected_sha256":"` + hash + `"}`},
		{"edit with content", KindEdit, `{"explanation":"a","target":"local","path":"x","content":"y","patch":"@@ -1 +1 @@\n-a\n+b\n","expected_sha256":"` + hash + `"}`},
		{"create with patch", KindCreate, `{"explanation":"a","target":"local","path":"x","content":"y","patch":"@@ -1 +1 @@\n-a\n+b\n"}`},
		{"path directory", KindFetch, `{"explanation":"a","target":"local","path":"/tmp/"}`},
		{"path root", KindFetch, `{"explanation":"a","target":"local","path":"/"}`},
		{"path dotdot", KindFetch, `{"explanation":"a","target":"local","path":".."}`},
		{"path control", KindFetch, "{\"explanation\":\"a\",\"target\":\"local\",\"path\":\"x\\u0001y\"}"},
		{"content NUL", KindCreate, "{\"explanation\":\"a\",\"target\":\"local\",\"path\":\"x\",\"content\":\"a\\u0000b\"}"},
		{"content too large", KindCreate, `{"explanation":"a","target":"local","path":"x","content":"` + strings.Repeat("a", MaxFileBytes+1) + `"}`},
		{"command kind with path", KindCommand, `{"explanation":"a","target":"local","command":"ls","path":"x"}`},
		{"unknown kind", "delete", `{"explanation":"a","target":"local","path":"x"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, perr := ValidateKind([]byte(tc.body), tc.kind, defaultOpts())
			if perr == nil || perr.Code != CodeInvalidRequest {
				t.Fatalf("expected invalid_request, got %v", perr)
			}
		})
	}
	const unknownKindMsg = "unknown request kind: use request, fetch, create, or edit"
	if _, perr := ValidateKind([]byte(`{"explanation":"a","target":"local","path":"x"}`), "delete", defaultOpts()); perr == nil || perr.Code != CodeInvalidRequest || perr.Message != unknownKindMsg {
		t.Fatalf("ValidateKind unknown kind = %v", perr)
	}
	if _, perr := ReadAndValidateKind(strings.NewReader(`{"explanation":"a","target":"local","path":"x"}`), "delete", defaultOpts()); perr == nil || perr.Code != CodeInvalidRequest || perr.Message != unknownKindMsg {
		t.Fatalf("ReadAndValidateKind unknown kind = %v", perr)
	}
}

func TestFileRequestSizeLimit(t *testing.T) {
	// Content at the limit fits in a file request even though it is far
	// beyond the shell command request limit.
	body := `{"explanation":"a","target":"local","path":"x","content":"` + strings.Repeat("a", MaxFileBytes) + `"}`
	if len(body) <= MaxRequestBytes {
		t.Fatal("bad fixture")
	}
	if _, perr := ReadAndValidateKind(strings.NewReader(body), KindCreate, defaultOpts()); perr != nil {
		t.Fatalf("create at content limit: %v", perr)
	}
	over := body + strings.Repeat(" ", MaxFileRequestBytes)
	if _, perr := ReadAndValidateKind(strings.NewReader(over), KindCreate, defaultOpts()); perr == nil {
		t.Fatal("expected over-limit file request to be rejected")
	}
}
