package protocol

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	MaxRequestBytes   = 64 * 1024
	MaxExplanationLen = 4096
	MaxCommandLen     = 32768
	MaxCwdLen         = 4096
)

const (
	CodeInvalidRequest = "invalid_request"
	CodeUnknownTarget  = "unknown_target"
	CodeBusy           = "busy"
	CodeInternal       = "internal"
)

// Error is a request-level error returned to the agent as an error event.
type Error struct {
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Message }

// Snapshot is the normalized, immutable form of a validated request.
type Snapshot struct {
	Explanation string `json:"explanation"`
	Target      string `json:"target"`
	Command     string `json:"command"`
	Cwd         string `json:"cwd"`
	TimeoutSec  int    `json:"timeout_sec"`
}

// Validated is a request that passed validation and received an ID.
type Validated struct {
	ID       string
	Snapshot Snapshot
	Digest   string
}

// Options configures request validation.
type Options struct {
	DefaultExecTimeoutSec int
	MaxExecTimeoutSec     int
	TargetExists          func(name string) bool
}

// ReadAndValidate reads one JSON request from r and validates it.
func ReadAndValidate(r io.Reader, opts Options) (*Validated, *Error) {
	data, err := io.ReadAll(io.LimitReader(r, MaxRequestBytes+1))
	if err != nil {
		return nil, &Error{Code: CodeInvalidRequest, Message: "failed to read request"}
	}
	if len(data) > MaxRequestBytes {
		return nil, &Error{Code: CodeInvalidRequest, Message: "request exceeds 64 KiB"}
	}
	return Validate(data, opts)
}

// Validate validates one JSON document from data.
func Validate(data []byte, opts Options) (*Validated, *Error) {
	if len(data) > MaxRequestBytes {
		return nil, &Error{Code: CodeInvalidRequest, Message: "request exceeds 64 KiB"}
	}
	fields, ierr := scanObject(data)
	if ierr != nil {
		return nil, ierr
	}

	explanation, ok, err := stringField(fields, "explanation", true)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, invalid("explanation is required")
	}
	if len(explanation) < 1 || len(explanation) > MaxExplanationLen {
		return nil, invalid("explanation must be 1 to 4096 bytes")
	}
	if strings.TrimSpace(explanation) == "" {
		return nil, invalid("explanation must not be blank")
	}
	if !utf8.ValidString(explanation) || strings.IndexByte(explanation, 0) >= 0 {
		return nil, invalid("explanation contains invalid characters")
	}

	target, ok, err := stringField(fields, "target", true)
	if err != nil {
		return nil, err
	}
	if !ok || target == "" {
		return nil, invalid("target is required")
	}

	command, ok, err := stringField(fields, "command", true)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, invalid("command is required")
	}
	if len(command) < 1 || len(command) > MaxCommandLen {
		return nil, invalid("command must be 1 to 32768 bytes")
	}
	if !utf8.ValidString(command) || strings.IndexByte(command, 0) >= 0 {
		return nil, invalid("command contains invalid characters")
	}

	cwd, cwdPresent, err := stringField(fields, "cwd", false)
	if err != nil {
		return nil, err
	}
	if cwdPresent {
		if len(cwd) < 1 || len(cwd) > MaxCwdLen {
			return nil, invalid("cwd must be 1 to 4096 bytes")
		}
		if cwd[0] != '/' {
			return nil, invalid("cwd must be an absolute path")
		}
		if !utf8.ValidString(cwd) {
			return nil, invalid("cwd contains invalid characters")
		}
		for _, r := range cwd {
			if r == 0 || unicode.IsControl(r) {
				return nil, invalid("cwd contains control characters")
			}
		}
	}

	timeoutSec := opts.DefaultExecTimeoutSec
	if raw, present := fields["timeout_sec"]; present {
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return nil, invalid("timeout_sec must be an integer")
		}
		var n int
		if err := json.Unmarshal(raw, &n); err != nil {
			return nil, invalid("timeout_sec must be an integer")
		}
		if n < 1 || n > opts.MaxExecTimeoutSec {
			return nil, invalid("timeout_sec is out of range")
		}
		timeoutSec = n
	} else if timeoutSec < 1 || (opts.MaxExecTimeoutSec > 0 && timeoutSec > opts.MaxExecTimeoutSec) {
		return nil, &Error{Code: CodeInternal, Message: "invalid timeout configuration"}
	}

	if opts.TargetExists == nil || !opts.TargetExists(target) {
		return nil, &Error{Code: CodeUnknownTarget, Message: fmt.Sprintf("unknown target: %s", target)}
	}

	snap := Snapshot{
		Explanation: explanation,
		Target:      target,
		Command:     command,
		Cwd:         cwd,
		TimeoutSec:  timeoutSec,
	}
	id, randErr := newID()
	if randErr != nil {
		return nil, &Error{Code: CodeInternal, Message: "failed to generate request id"}
	}
	return &Validated{ID: id, Snapshot: snap, Digest: Digest(snap)}, nil
}

func scanObject(data []byte) (map[string]json.RawMessage, *Error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, invalid("request body is empty")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	tok, err := dec.Token()
	if err != nil {
		return nil, invalid("request is not valid JSON")
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return nil, invalid("request must be a JSON object")
	}
	fields := make(map[string]json.RawMessage)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, invalid("request is not valid JSON")
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, invalid("request is not valid JSON")
		}
		if _, dup := fields[key]; dup {
			return nil, invalid(fmt.Sprintf("duplicate field: %s", key))
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, invalid("request is not valid JSON")
		}
		switch key {
		case "explanation", "target", "command", "cwd", "timeout_sec":
			fields[key] = append(json.RawMessage(nil), raw...)
		default:
			return nil, invalid(fmt.Sprintf("unknown field: %s", key))
		}
	}
	endTok, err := dec.Token()
	if err != nil {
		return nil, invalid("request is not valid JSON")
	}
	if endDelim, ok := endTok.(json.Delim); !ok || endDelim != '}' {
		return nil, invalid("request must be a JSON object")
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, invalid("request must contain exactly one JSON value")
	}
	return fields, nil
}

func stringField(fields map[string]json.RawMessage, name string, required bool) (string, bool, *Error) {
	raw, present := fields[name]
	if !present {
		return "", false, nil
	}
	trimmed := bytes.TrimSpace(raw)
	if bytes.Equal(trimmed, []byte("null")) || len(trimmed) == 0 || trimmed[0] != '"' {
		return "", true, invalid(name + " must be a string")
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", true, invalid(name + " must be a string")
	}
	return s, true, nil
}

func invalid(msg string) *Error {
	return &Error{Code: CodeInvalidRequest, Message: msg}
}

func newID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// CanonicalJSON returns the normalized JSON representation used for digests.
func CanonicalJSON(s Snapshot) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(struct {
		Explanation string `json:"explanation"`
		Target      string `json:"target"`
		Command     string `json:"command"`
		Cwd         string `json:"cwd"`
		TimeoutSec  int    `json:"timeout_sec"`
	}{
		Explanation: s.Explanation,
		Target:      s.Target,
		Command:     s.Command,
		Cwd:         s.Cwd,
		TimeoutSec:  s.TimeoutSec,
	})
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
}

// Digest returns the SHA-256 hex digest of the normalized request.
func Digest(s Snapshot) string {
	sum := sha256.Sum256(CanonicalJSON(s))
	return hex.EncodeToString(sum[:])
}

// ValidateQuestionText validates a single-line question text from the console.
func ValidateQuestionText(text string) error {
	if len(text) > MaxExplanationLen {
		return fmt.Errorf("question exceeds 4096 bytes")
	}
	if strings.TrimSpace(text) == "" {
		return fmt.Errorf("question must not be blank")
	}
	return validateSingleLine(text)
}

// ValidateReasonText validates a single-line denial reason from the console.
func ValidateReasonText(text string) error {
	if len(text) > MaxExplanationLen {
		return fmt.Errorf("reason exceeds 4096 bytes")
	}
	return validateSingleLine(text)
}

func validateSingleLine(text string) error {
	if !utf8.ValidString(text) {
		return fmt.Errorf("text is not valid UTF-8")
	}
	for _, r := range text {
		if r == 0 || unicode.IsControl(r) {
			return fmt.Errorf("text must be a single line without control characters")
		}
	}
	return nil
}
