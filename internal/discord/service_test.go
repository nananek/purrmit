package discord

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/nananek/purrmit/internal/approval"
)

type testRESTCall struct {
	Method string
	Path   string
	Body   []byte
}

// testREST is a minimal Discord-compatible REST endpoint that records every
// request so tests can assert which interactions were answered.
type testREST struct {
	mu         sync.Mutex
	calls      []testRESTCall
	messageID  string
	channelID  string
	statusCode int
}

func (f *testREST) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.calls = append(f.calls, testRESTCall{Method: r.Method, Path: r.URL.Path, Body: body})
	status := f.statusCode
	messageID := f.messageID
	channelID := f.channelID
	f.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	if status != 0 {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"message":"failed"}`))
		return
	}
	if messageID != "" {
		_, _ = w.Write([]byte(`{"id":"` + messageID + `","channel_id":"` + channelID + `"}`))
		return
	}
	_, _ = w.Write([]byte(`{}`))
}

func (f *testREST) recorded() []testRESTCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]testRESTCall, len(f.calls))
	copy(out, f.calls)
	return out
}

func (f *testREST) interactionCallbacks() []testRESTCall {
	var out []testRESTCall
	for _, c := range f.recorded() {
		if c.Method == http.MethodPost && strings.Contains(c.Path, "/interactions/") {
			out = append(out, c)
		}
	}
	return out
}

func (f *testREST) reset() {
	f.mu.Lock()
	f.calls = nil
	f.mu.Unlock()
}

type decideCall struct {
	id       string
	decision approval.Decision
	text     string
}

type decideRecorder struct {
	mu    sync.Mutex
	calls []decideCall
}

func (d *decideRecorder) Decide(id string, decision approval.Decision, text string) error {
	d.mu.Lock()
	d.calls = append(d.calls, decideCall{id: id, decision: decision, text: text})
	d.mu.Unlock()
	return nil
}

func (d *decideRecorder) recorded() []decideCall {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]decideCall, len(d.calls))
	copy(out, d.calls)
	return out
}

// newTestService builds a Service backed by a fake REST endpoint and a
// recording decider. No Gateway is started.
func newTestService(t *testing.T, channelID string) (*Service, *testREST, *decideRecorder) {
	t.Helper()
	return newTestServiceWithSplit(t, channelID, false)
}

func newTestServiceWithSplit(t *testing.T, channelID string, splitLongBlocks bool) (*Service, *testREST, *decideRecorder) {
	t.Helper()
	rest := &testREST{channelID: channelID}
	srv := httptest.NewServer(rest)
	t.Cleanup(srv.Close)
	client, err := NewClient(srv.URL, "dummy-bot-token")
	if err != nil {
		t.Fatal(err)
	}
	decider := &decideRecorder{}
	svc := NewService(client, channelID, decider, splitLongBlocks, nil)
	t.Cleanup(svc.Close)
	return svc, rest, decider
}

func (s *Service) setTestState(id string, st *requestState) {
	s.mu.Lock()
	s.states[id] = st
	s.mu.Unlock()
}

const (
	testChannelID = "111111111111111111"
	testRequestID = "0123456789abcdef0123456789abcdef"
	testMessageID = "555555555555555555"
)

func componentInteraction(action, id, channelID, messageID string) Interaction {
	inter := Interaction{
		ID:        "100000000000000001",
		Type:      InteractionTypeMessageComponent,
		Token:     "interaction-token",
		ChannelID: channelID,
		Data:      InteractionData{CustomID: customID(action, id)},
	}
	if messageID != "" {
		inter.Message = &Message{ID: messageID, ChannelID: channelID}
	}
	return inter
}

func modalInteraction(id, channelID string) Interaction {
	return Interaction{
		ID:        "100000000000000002",
		Type:      InteractionTypeModalSubmit,
		Token:     "interaction-token",
		ChannelID: channelID,
		Data: InteractionData{
			CustomID: customID("modal", id),
			Components: []Component{{
				Type:       ComponentActionRow,
				Components: []Component{{Type: ComponentTextInput, CustomID: "question", Value: "why?"}},
			}},
		},
	}
}

func TestPublishHonorsSplitLongBlocksOption(t *testing.T) {
	command := strings.Repeat("echo hello; ", 300)
	for _, split := range []bool{false, true} {
		name := "split off"
		if split {
			name = "split on"
		}
		t.Run(name, func(t *testing.T) {
			svc, rest, _ := newTestServiceWithSplit(t, testChannelID, split)
			entry := approval.Entry{
				ID:          testRequestID,
				Explanation: "目的: テストです。",
				TargetName:  "local",
				Cwd:         "/tmp",
				Command:     command,
			}
			svc.publish(context.Background(), entry.ID, &requestState{entry: entry})

			calls := rest.recorded()
			if len(calls) != 1 {
				t.Fatalf("REST calls = %d, want 1", len(calls))
			}
			var req MessageRequest
			if err := json.Unmarshal(calls[0].Body, &req); err != nil {
				t.Fatalf("decode message request: %v", err)
			}
			if len(req.Embeds) != 1 {
				t.Fatalf("embeds = %d, want 1", len(req.Embeds))
			}
			found := 0
			continuations := 0
			for _, f := range req.Embeds[0].Fields {
				if strings.HasPrefix(f.Name, "コマンド") {
					found++
				}
				if f.Name == "コマンド（続き）" {
					continuations++
				}
			}
			if split {
				if found < 2 || continuations == 0 {
					t.Fatalf("split option did not reach embed building: fields=%d continuations=%d", found, continuations)
				}
			} else if found != 1 || continuations != 0 {
				t.Fatalf("default embed should keep one command field: fields=%d continuations=%d", found, continuations)
			}
		})
	}
}

func TestBindInteraction(t *testing.T) {
	svc, _, _ := newTestService(t, testChannelID)
	svc.setTestState(testRequestID, &requestState{messageID: testMessageID})

	cases := []struct {
		name  string
		inter Interaction
		id    string
		want  interactionBinding
	}{
		{
			name:  "unknown request id",
			inter: componentInteraction("approve", "ffffffffffffffffffffffffffffffff", testChannelID, testMessageID),
			id:    "ffffffffffffffffffffffffffffffff",
			want:  bindingForeign,
		},
		{
			name:  "component with matching channel and message",
			inter: componentInteraction("approve", testRequestID, testChannelID, testMessageID),
			id:    testRequestID,
			want:  bindingPending,
		},
		{
			name:  "component from another channel",
			inter: componentInteraction("approve", testRequestID, "222222222222222222", testMessageID),
			id:    testRequestID,
			want:  bindingForeign,
		},
		{
			name:  "component for another message",
			inter: componentInteraction("approve", testRequestID, testChannelID, "999999999999999999"),
			id:    testRequestID,
			want:  bindingForeign,
		},
		{
			name:  "component without message",
			inter: componentInteraction("approve", testRequestID, testChannelID, ""),
			id:    testRequestID,
			want:  bindingForeign,
		},
		{
			name:  "modal submit without message",
			inter: modalInteraction(testRequestID, testChannelID),
			id:    testRequestID,
			want:  bindingPending,
		},
		{
			name:  "modal submit from another channel",
			inter: modalInteraction(testRequestID, "222222222222222222"),
			id:    testRequestID,
			want:  bindingForeign,
		},
		{
			name:  "modal submit for unknown request",
			inter: modalInteraction("ffffffffffffffffffffffffffffffff", testChannelID),
			id:    "ffffffffffffffffffffffffffffffff",
			want:  bindingForeign,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := svc.bindInteraction(tc.inter, tc.id); got != tc.want {
				t.Fatalf("bindInteraction = %v, want %v", got, tc.want)
			}
		})
	}

	t.Run("component while post is still in flight", func(t *testing.T) {
		svc2, _, _ := newTestService(t, testChannelID)
		svc2.setTestState(testRequestID, &requestState{})
		inter := componentInteraction("approve", testRequestID, testChannelID, testMessageID)
		if got := svc2.bindInteraction(inter, testRequestID); got != bindingForeign {
			t.Fatalf("bindInteraction = %v, want %v", got, bindingForeign)
		}
	})

	t.Run("resolved request", func(t *testing.T) {
		svc3, _, _ := newTestService(t, testChannelID)
		svc3.setTestState(testRequestID, &requestState{messageID: testMessageID, resolved: true})
		inter := componentInteraction("approve", testRequestID, testChannelID, testMessageID)
		if got := svc3.bindInteraction(inter, testRequestID); got != bindingResolved {
			t.Fatalf("bindInteraction = %v, want %v", got, bindingResolved)
		}
	})
}

func TestHandleInteractionIgnoresUnknownRequest(t *testing.T) {
	svc, rest, decider := newTestService(t, testChannelID)

	const unknownID = "ffffffffffffffffffffffffffffffff"
	for _, inter := range []Interaction{
		componentInteraction("approve", unknownID, testChannelID, testMessageID),
		componentInteraction("deny", unknownID, testChannelID, testMessageID),
		componentInteraction("question", unknownID, testChannelID, testMessageID),
		modalInteraction(unknownID, testChannelID),
	} {
		svc.handleInteraction(context.Background(), inter)
	}

	if calls := decider.recorded(); len(calls) != 0 {
		t.Fatalf("unknown request reached Decide: %+v", calls)
	}
	if callbacks := rest.interactionCallbacks(); len(callbacks) != 0 {
		t.Fatalf("unknown request was answered: %+v", callbacks)
	}
}

func TestHandleInteractionIgnoresUnboundMessageOrChannel(t *testing.T) {
	svc, rest, decider := newTestService(t, testChannelID)
	svc.setTestState(testRequestID, &requestState{messageID: testMessageID})

	for _, inter := range []Interaction{
		componentInteraction("approve", testRequestID, "222222222222222222", testMessageID),
		componentInteraction("approve", testRequestID, testChannelID, "999999999999999999"),
		componentInteraction("approve", testRequestID, testChannelID, ""),
		componentInteraction("deny", testRequestID, "222222222222222222", testMessageID),
		componentInteraction("question", testRequestID, testChannelID, "999999999999999999"),
		modalInteraction(testRequestID, "222222222222222222"),
	} {
		svc.handleInteraction(context.Background(), inter)
	}

	if calls := decider.recorded(); len(calls) != 0 {
		t.Fatalf("unbound interaction reached Decide: %+v", calls)
	}
	if callbacks := rest.interactionCallbacks(); len(callbacks) != 0 {
		t.Fatalf("unbound interaction was answered: %+v", callbacks)
	}
}

func TestHandleInteractionProcessesOwnRequest(t *testing.T) {
	t.Run("approve", func(t *testing.T) {
		svc, rest, decider := newTestService(t, testChannelID)
		svc.setTestState(testRequestID, &requestState{messageID: testMessageID})

		inter := componentInteraction("approve", testRequestID, testChannelID, testMessageID)
		svc.handleInteraction(context.Background(), inter)

		calls := decider.recorded()
		if len(calls) != 1 {
			t.Fatalf("Decide calls = %d, want 1", len(calls))
		}
		if calls[0].id != testRequestID || calls[0].decision != approval.DecisionAllow {
			t.Fatalf("unexpected Decide call: %+v", calls[0])
		}
		callbacks := rest.interactionCallbacks()
		if len(callbacks) != 1 {
			t.Fatalf("interaction callbacks = %d, want 1", len(callbacks))
		}
		var resp InteractionResponse
		if err := json.Unmarshal(callbacks[0].Body, &resp); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if resp.Type != ResponseDeferredUpdateMessage {
			t.Fatalf("response type = %d, want %d", resp.Type, ResponseDeferredUpdateMessage)
		}
	})

	t.Run("deny", func(t *testing.T) {
		svc, _, decider := newTestService(t, testChannelID)
		svc.setTestState(testRequestID, &requestState{messageID: testMessageID})

		inter := componentInteraction("deny", testRequestID, testChannelID, testMessageID)
		svc.handleInteraction(context.Background(), inter)

		calls := decider.recorded()
		if len(calls) != 1 || calls[0].decision != approval.DecisionDeny {
			t.Fatalf("unexpected Decide calls: %+v", calls)
		}
	})

	t.Run("question button opens modal", func(t *testing.T) {
		svc, rest, decider := newTestService(t, testChannelID)
		svc.setTestState(testRequestID, &requestState{messageID: testMessageID})

		inter := componentInteraction("question", testRequestID, testChannelID, testMessageID)
		svc.handleInteraction(context.Background(), inter)

		if calls := decider.recorded(); len(calls) != 0 {
			t.Fatalf("question button reached Decide: %+v", calls)
		}
		callbacks := rest.interactionCallbacks()
		if len(callbacks) != 1 {
			t.Fatalf("interaction callbacks = %d, want 1", len(callbacks))
		}
		var resp InteractionResponse
		if err := json.Unmarshal(callbacks[0].Body, &resp); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if resp.Type != ResponseModal {
			t.Fatalf("response type = %d, want %d", resp.Type, ResponseModal)
		}
	})

	t.Run("modal submit", func(t *testing.T) {
		svc, rest, decider := newTestService(t, testChannelID)
		svc.setTestState(testRequestID, &requestState{messageID: testMessageID})

		svc.handleInteraction(context.Background(), modalInteraction(testRequestID, testChannelID))

		calls := decider.recorded()
		if len(calls) != 1 {
			t.Fatalf("Decide calls = %d, want 1", len(calls))
		}
		if calls[0].decision != approval.DecisionQuestion || calls[0].text != "why?" {
			t.Fatalf("unexpected Decide call: %+v", calls[0])
		}
		callbacks := rest.interactionCallbacks()
		if len(callbacks) != 1 {
			t.Fatalf("interaction callbacks = %d, want 1", len(callbacks))
		}
		var resp InteractionResponse
		if err := json.Unmarshal(callbacks[0].Body, &resp); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if resp.Type != ResponseUpdateMessage {
			t.Fatalf("response type = %d, want %d", resp.Type, ResponseUpdateMessage)
		}
	})
}

func TestHandleInteractionResolvedRequestRespondsFinished(t *testing.T) {
	svc, rest, decider := newTestService(t, testChannelID)
	svc.setTestState(testRequestID, &requestState{messageID: testMessageID, resolved: true})

	inter := componentInteraction("approve", testRequestID, testChannelID, testMessageID)
	svc.handleInteraction(context.Background(), inter)

	if calls := decider.recorded(); len(calls) != 0 {
		t.Fatalf("resolved request reached Decide: %+v", calls)
	}
	callbacks := rest.interactionCallbacks()
	if len(callbacks) != 1 {
		t.Fatalf("interaction callbacks = %d, want 1", len(callbacks))
	}
	var resp InteractionResponse
	if err := json.Unmarshal(callbacks[0].Body, &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Type != ResponseChannelMessage {
		t.Fatalf("response type = %d, want %d", resp.Type, ResponseChannelMessage)
	}
	data, ok := resp.Data.(map[string]any)
	if !ok {
		t.Fatalf("unexpected response data: %#v", resp.Data)
	}
	if data["content"] != "この依頼はすでに終了しています" {
		t.Fatalf("response content = %v", data["content"])
	}
	if flags, _ := data["flags"].(float64); int(flags) != MessageFlagEphemeral {
		t.Fatalf("response flags = %v, want ephemeral", data["flags"])
	}
}
