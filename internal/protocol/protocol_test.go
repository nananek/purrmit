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
		{"pending", NewPending("abc", "2026-12-19T10:30:00Z"), map[string]any{"event": "pending", "id": "abc", "expires_at": "2026-12-19T10:30:00Z"}},
		{"approved", NewApproved("abc"), map[string]any{"event": "approved", "id": "abc"}},
		{"denied", NewDenied("abc", "理由"), map[string]any{"event": "denied", "id": "abc", "reason": "理由"}},
		{"question", NewQuestion("abc", "なぜ？"), map[string]any{"event": "question", "id": "abc", "question": "なぜ？"}},
		{"timeout", NewTimeout("abc"), map[string]any{"event": "timeout", "id": "abc", "phase": "approval"}},
		{"stdout", NewData("stdout", []byte("hello\n")), map[string]any{"event": "stdout", "data": base64.StdEncoding.EncodeToString([]byte("hello\n"))}},
		{"stderr", NewData("stderr", []byte("err")), map[string]any{"event": "stderr", "data": base64.StdEncoding.EncodeToString([]byte("err"))}},
		{"exit", NewExit(3, true), map[string]any{"event": "exit", "code": float64(3), "timed_out": true}},
		{"error", NewError(CodeBusy, "too many"), map[string]any{"event": "error", "code": "busy", "message": "too many"}},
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
