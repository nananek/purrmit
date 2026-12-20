package protocol

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/nananek/purrmit/internal/unidiff"
)

// Exec command strings. "hello" returns the agent guide without a request.
// The request kinds are "request", which runs a shell command, and the file
// commands "fetch", "create" and "edit".
// Keeping the file commands separate from "request" means a file operation
// never has to be expressed as a shell command, and its constraints (edit
// requires the current content hash, create never overwrites) can be
// enforced by purrmit itself instead of by the agent's shell script.
const (
	KindHello   = "hello"
	KindCommand = "request"
	KindFetch   = "fetch"
	KindCreate  = "create"
	KindEdit    = "edit"
)

// IsKind reports whether s is a known request kind.
func IsKind(s string) bool {
	switch s {
	case KindCommand, KindFetch, KindCreate, KindEdit:
		return true
	}
	return false
}

// IsFileKind reports whether the kind is one of the file commands.
func IsFileKind(s string) bool {
	switch s {
	case KindFetch, KindCreate, KindEdit:
		return true
	}
	return false
}

const (
	// MaxRequestBytes bounds a shell command request.
	MaxRequestBytes = 64 * 1024
	// MaxFileRequestBytes bounds a file command request. It is larger
	// because create and edit carry the whole new file content, and JSON
	// string escaping can expand that content.
	MaxFileRequestBytes = 2 * 1024 * 1024
	MaxExplanationLen   = 4096
	MaxCommandLen       = 32768
	MaxCwdLen           = 4096
	MaxPathLen          = 4096
	// MaxFileBytes bounds the content fetch returns and create/edit
	// accept. Larger files stay reachable through a shell command
	// request, where the user approves the exact command.
	MaxFileBytes = 256 * 1024
	// DefaultCreateMode is the permission mode of a file made by create
	// when the request does not specify one.
	DefaultCreateMode = 0o644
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
// Command is set for KindCommand; Path, Content, Patch,
// ExpectedSHA256 and Mode are set for the file kinds as applicable.
type Snapshot struct {
	Kind        string `json:"kind"`
	Explanation string `json:"explanation"`
	Target      string `json:"target"`
	Command     string `json:"command,omitempty"`
	Path        string `json:"path,omitempty"`
	Content     string `json:"content,omitempty"`
	// Patch is the unified diff an edit applies. ExpectedSHA256 is
	// the hash of the content the patch was made against, as fetched
	// and hashed by the agent; the patch is applied only after the
	// current file hashes to the same value.
	Patch          string `json:"patch,omitempty"`
	ExpectedSHA256 string `json:"expected_sha256,omitempty"`
	Mode           int    `json:"mode,omitempty"`
	Cwd            string `json:"cwd"`
	TimeoutSec     int    `json:"timeout_sec"`
}

// ContentSHA256 returns the SHA-256 hex digest of the new content carried
// by a create request, or "" for other kinds.
func (s Snapshot) ContentSHA256() string {
	if s.Kind != KindCreate {
		return ""
	}
	sum := sha256.Sum256([]byte(s.Content))
	return hex.EncodeToString(sum[:])
}

// PatchSHA256 returns the SHA-256 hex digest of the patch carried by an
// edit request, or "" for other kinds.
func (s Snapshot) PatchSHA256() string {
	if s.Kind != KindEdit {
		return ""
	}
	sum := sha256.Sum256([]byte(s.Patch))
	return hex.EncodeToString(sum[:])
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

func maxRequestBytes(kind string) int {
	if IsFileKind(kind) {
		return MaxFileRequestBytes
	}
	return MaxRequestBytes
}

// ReadAndValidate reads one JSON shell command request from r and
// validates it.
func ReadAndValidate(r io.Reader, opts Options) (*Validated, *Error) {
	return ReadAndValidateKind(r, KindCommand, opts)
}

// ReadAndValidateKind reads one JSON request of the given kind from r and
// validates it.
func ReadAndValidateKind(r io.Reader, kind string, opts Options) (*Validated, *Error) {
	if !IsKind(kind) {
		return nil, invalid("unknown request kind: use request, fetch, create, or edit")
	}
	limit := maxRequestBytes(kind)
	data, err := io.ReadAll(io.LimitReader(r, int64(limit)+1))
	if err != nil {
		return nil, &Error{Code: CodeInvalidRequest, Message: "failed to read request"}
	}
	if len(data) > limit {
		return nil, &Error{Code: CodeInvalidRequest, Message: fmt.Sprintf("request exceeds %d KiB", limit/1024)}
	}
	return ValidateKind(data, kind, opts)
}

// Validate validates one JSON shell command request from data.
func Validate(data []byte, opts Options) (*Validated, *Error) {
	return ValidateKind(data, KindCommand, opts)
}

// ValidateKind validates one JSON request of the given kind from data.
func ValidateKind(data []byte, kind string, opts Options) (*Validated, *Error) {
	if !IsKind(kind) {
		return nil, invalid("unknown request kind: use request, fetch, create, or edit")
	}
	if limit := maxRequestBytes(kind); len(data) > limit {
		return nil, &Error{Code: CodeInvalidRequest, Message: fmt.Sprintf("request exceeds %d KiB", limit/1024)}
	}
	fields, ierr := scanObject(data, allowedFields(kind))
	if ierr != nil {
		return nil, ierr
	}

	explanation, ok, err := stringField(fields, "explanation")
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

	target, ok, err := stringField(fields, "target")
	if err != nil {
		return nil, err
	}
	if !ok || target == "" {
		return nil, invalid("target is required")
	}

	snap := Snapshot{Kind: kind, Explanation: explanation, Target: target}

	switch kind {
	case KindCommand:
		command, ok, err := stringField(fields, "command")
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
		snap.Command = command
	case KindFetch, KindCreate, KindEdit:
		if perr := validateFileFields(fields, &snap); perr != nil {
			return nil, perr
		}
	}

	cwd, cwdPresent, err := stringField(fields, "cwd")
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
	snap.Cwd = cwd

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
	snap.TimeoutSec = timeoutSec

	if opts.TargetExists == nil || !opts.TargetExists(target) {
		return nil, &Error{Code: CodeUnknownTarget, Message: fmt.Sprintf("unknown target: %s", target)}
	}

	id, randErr := newID()
	if randErr != nil {
		return nil, &Error{Code: CodeInternal, Message: "failed to generate request id"}
	}
	return &Validated{ID: id, Snapshot: snap, Digest: Digest(snap)}, nil
}

func allowedFields(kind string) map[string]bool {
	fields := map[string]bool{
		"explanation": true,
		"target":      true,
		"cwd":         true,
		"timeout_sec": true,
	}
	switch kind {
	case KindCommand:
		fields["command"] = true
	case KindFetch:
		fields["path"] = true
	case KindCreate:
		fields["path"] = true
		fields["content"] = true
		fields["mode"] = true
	case KindEdit:
		fields["path"] = true
		fields["patch"] = true
		fields["expected_sha256"] = true
	}
	return fields
}

// validateFileFields fills the file-specific fields of snap. The checks
// that need the actual file (edit's hash verification, create's
// no-overwrite rule) deliberately do not happen here: nothing may touch
// the file before the user approves the request, so those checks run at
// execution time, under the file lock.
func validateFileFields(fields map[string]json.RawMessage, snap *Snapshot) *Error {
	path, ok, err := stringField(fields, "path")
	if err != nil {
		return err
	}
	if !ok {
		return invalid("path is required")
	}
	if len(path) < 1 || len(path) > MaxPathLen {
		return invalid("path must be 1 to 4096 bytes")
	}
	if !utf8.ValidString(path) {
		return invalid("path contains invalid characters")
	}
	for _, r := range path {
		if r == 0 || unicode.IsControl(r) {
			return invalid("path contains control characters")
		}
	}
	if path == "/" || strings.HasSuffix(path, "/") {
		return invalid("path must name a file, not a directory")
	}
	if base := path[strings.LastIndexByte(path, '/')+1:]; base == "." || base == ".." {
		return invalid("path must name a file, not a directory")
	}
	snap.Path = path

	switch snap.Kind {
	case KindFetch:
		return nil
	case KindCreate:
		content, ok, err := stringField(fields, "content")
		if err != nil {
			return err
		}
		if !ok {
			return invalid("content is required")
		}
		if len(content) > MaxFileBytes {
			return invalid(fmt.Sprintf("content must be at most %d bytes", MaxFileBytes))
		}
		if !utf8.ValidString(content) || strings.IndexByte(content, 0) >= 0 {
			return invalid("content must be UTF-8 text without NUL")
		}
		snap.Content = content
		snap.Mode = DefaultCreateMode
		if raw, present := fields["mode"]; present {
			mode, perr := parseMode(raw)
			if perr != nil {
				return perr
			}
			snap.Mode = mode
		}
	case KindEdit:
		expected, ok, err := stringField(fields, "expected_sha256")
		if err != nil {
			return err
		}
		if !ok {
			return invalid("expected_sha256 is required for edit; fetch the file first and hash its content")
		}
		if !isSHA256Hex(expected) {
			return invalid("expected_sha256 must be 64 lowercase hex characters")
		}
		snap.ExpectedSHA256 = expected
		patch, ok, err := stringField(fields, "patch")
		if err != nil {
			return err
		}
		if !ok {
			return invalid("patch is required for edit")
		}
		if len(patch) > MaxFileBytes {
			return invalid(fmt.Sprintf("patch must be at most %d bytes", MaxFileBytes))
		}
		if !utf8.ValidString(patch) || strings.IndexByte(patch, 0) >= 0 {
			return invalid("patch must be UTF-8 text without NUL")
		}
		if _, err := unidiff.Parse(patch); err != nil {
			return invalid("patch is not a valid single-file unified diff: " + err.Error())
		}
		snap.Patch = patch
	}
	return nil
}

// parseMode parses an octal permission mode such as "0644". Only the
// permission bits are accepted; setuid, setgid and sticky bits are not.
func parseMode(raw json.RawMessage) (int, *Error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return 0, invalid(`mode must be an octal string such as "0644"`)
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return 0, invalid(`mode must be an octal string such as "0644"`)
	}
	if len(s) < 3 || len(s) > 4 {
		return 0, invalid(`mode must be an octal string such as "0644"`)
	}
	n, err := strconv.ParseUint(s, 8, 32)
	if err != nil || n > 0o777 {
		return 0, invalid("mode must be between 0000 and 0777")
	}
	return int(n), nil
}

func isSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, r := range s {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')) {
			return false
		}
	}
	return true
}

func scanObject(data []byte, allowed map[string]bool) (map[string]json.RawMessage, *Error) {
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
		if !allowed[key] {
			return nil, invalid(fmt.Sprintf("unknown field: %s", key))
		}
		fields[key] = append(json.RawMessage(nil), raw...)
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

func stringField(fields map[string]json.RawMessage, name string) (string, bool, *Error) {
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
		Kind           string `json:"kind"`
		Explanation    string `json:"explanation"`
		Target         string `json:"target"`
		Command        string `json:"command"`
		Path           string `json:"path"`
		Content        string `json:"content"`
		Patch          string `json:"patch"`
		ExpectedSHA256 string `json:"expected_sha256"`
		Mode           int    `json:"mode"`
		Cwd            string `json:"cwd"`
		TimeoutSec     int    `json:"timeout_sec"`
	}{
		Kind:           s.Kind,
		Explanation:    s.Explanation,
		Target:         s.Target,
		Command:        s.Command,
		Path:           s.Path,
		Content:        s.Content,
		Patch:          s.Patch,
		ExpectedSHA256: s.ExpectedSHA256,
		Mode:           s.Mode,
		Cwd:            s.Cwd,
		TimeoutSec:     s.TimeoutSec,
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
