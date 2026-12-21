package protocol

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
)

// Events are the NDJSON response records sent to the agent.

type PendingEvent struct {
	Event     string `json:"event"`
	ID        string `json:"id"`
	ExpiresAt string `json:"expires_at"`
	Guide     string `json:"guide"`
}

type ApprovedEvent struct {
	Event string `json:"event"`
	ID    string `json:"id"`
}

type DeniedEvent struct {
	Event string `json:"event"`
	ID    string `json:"id"`
	// Reason is kept on the wire for compatibility with older agents
	// and is always empty. User text is sent only through QuestionEvent.
	Reason string `json:"reason"`
}

type QuestionEvent struct {
	Event    string `json:"event"`
	ID       string `json:"id"`
	Question string `json:"question"`
}

type TimeoutEvent struct {
	Event string `json:"event"`
	ID    string `json:"id"`
	Phase string `json:"phase"`
}

type DataEvent struct {
	Event string `json:"event"`
	Data  string `json:"data"`
}

type ExitEvent struct {
	Event    string `json:"event"`
	Code     int    `json:"code"`
	TimedOut bool   `json:"timed_out"`
}

type ErrorEvent struct {
	Event   string `json:"event"`
	Code    string `json:"code"`
	Message string `json:"message"`
	Guide   string `json:"guide"`
}

func NewPending(id, expiresAt string) PendingEvent {
	return PendingEvent{Event: "pending", ID: id, ExpiresAt: expiresAt, Guide: ShortGuide}
}

func NewApproved(id string) ApprovedEvent {
	return ApprovedEvent{Event: "approved", ID: id}
}

func NewDenied(id string) DeniedEvent {
	return DeniedEvent{Event: "denied", ID: id}
}

func NewQuestion(id, question string) QuestionEvent {
	return QuestionEvent{Event: "question", ID: id, Question: question}
}

func NewTimeout(id string) TimeoutEvent {
	return TimeoutEvent{Event: "timeout", ID: id, Phase: "approval"}
}

func NewData(event string, data []byte) DataEvent {
	return DataEvent{Event: event, Data: base64.StdEncoding.EncodeToString(data)}
}

func NewExit(code int, timedOut bool) ExitEvent {
	return ExitEvent{Event: "exit", Code: code, TimedOut: timedOut}
}

func NewError(code, message string) ErrorEvent {
	return ErrorEvent{Event: "error", Code: code, Message: message, Guide: ShortGuide}
}

// EncodeEvent encodes one event as a single NDJSON line without HTML escaping.
func EncodeEvent(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// WriteEvent encodes and writes one event to w.
func WriteEvent(w io.Writer, v any) error {
	b, err := EncodeEvent(v)
	if err != nil {
		return err
	}
	for len(b) > 0 {
		n, err := w.Write(b)
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("short write")
		}
		b = b[n:]
	}
	return nil
}
