package discord

import (
	"context"
	"errors"
	"io"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/nananek/purrmit/internal/approval"
)

const customIDPrefix = "purrmit:v1:"

// Decider is the part of the approval queue the service calls when a user
// presses a button or submits a modal.
type Decider interface {
	Decide(id string, decision approval.Decision, text string) error
}

type requestState struct {
	entry       approval.Entry
	messageID   string
	resolved    bool
	resolution  approval.Resolution
	editStarted bool
}

// Service mirrors approval requests to a Discord channel and routes button
// and modal interactions back into the approval queue.
type Service struct {
	client          *Client
	channelID       string
	queue           Decider
	splitLongBlocks bool
	logger          *log.Logger
	gateway         *Gateway

	mu     sync.Mutex
	states map[string]*requestState
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	closed bool
}

func NewService(client *Client, channelID string, queue Decider, splitLongBlocks bool, logger *log.Logger) *Service {
	if logger == nil {
		logger = log.New(io.Discard, "", 0)
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Service{
		client:          client,
		channelID:       channelID,
		queue:           queue,
		splitLongBlocks: splitLongBlocks,
		logger:          logger,
		states:          make(map[string]*requestState),
		ctx:             ctx,
		cancel:          cancel,
	}
}

// Start begins receiving Gateway interactions in the background. Approval
// notifications posted through OnPending use the same context.
func (s *Service) Start(parent context.Context) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	oldCancel := s.cancel
	ctx, cancel := context.WithCancel(parent)
	s.ctx = ctx
	s.cancel = cancel
	s.gateway = NewGateway(s.client, s.handleInteraction, s.logger)
	s.mu.Unlock()
	if oldCancel != nil {
		oldCancel()
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.gateway.Run(ctx)
	}()
}

// Close stops the Gateway loop and waits briefly for in-flight work.
func (s *Service) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	cancel := s.cancel
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
}

func (s *Service) context() context.Context {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ctx
}

func (s *Service) logf(format string, args ...any) {
	if s.logger != nil {
		s.logger.Printf(format, args...)
	}
}

// OnPending posts a new approval request to the configured channel.
func (s *Service) OnPending(e approval.Entry) {
	if e.ID == "" || s.channelID == "" {
		return
	}
	st := &requestState{entry: e}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.states[e.ID] = st
	ctx := s.ctx
	s.mu.Unlock()

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.publish(ctx, e.ID, st)
	}()
}

func (s *Service) publish(ctx context.Context, id string, st *requestState) {
	req := MessageRequest{
		Embeds:     []Embed{buildEmbed(st.entry, nil, s.splitLongBlocks)},
		Components: pendingComponents(id),
	}
	msg, err := s.client.CreateMessage(ctx, s.channelID, req)
	if err != nil {
		if ctx.Err() == nil {
			s.logf("post approval request %s: %v", shortID(id), err)
		}
		s.mu.Lock()
		if s.states[id] == st {
			delete(s.states, id)
		}
		s.mu.Unlock()
		return
	}
	s.mu.Lock()
	st.messageID = msg.ID
	resolved := st.resolved && !st.editStarted
	var res approval.Resolution
	if resolved {
		st.editStarted = true
		res = st.resolution
	}
	s.mu.Unlock()
	if resolved {
		s.editFinal(ctx, id, st, res)
	}
}

// OnResolved updates the posted message after a request leaves the queue.
func (s *Service) OnResolved(e approval.Entry, res approval.Resolution) {
	s.mu.Lock()
	st := s.states[e.ID]
	if st == nil || st.resolved {
		s.mu.Unlock()
		return
	}
	st.resolved = true
	st.resolution = res
	messageID := st.messageID
	startEdit := messageID != "" && !st.editStarted
	if startEdit {
		st.editStarted = true
	}
	ctx := s.ctx
	s.mu.Unlock()

	if !startEdit {
		// The initial post is still in flight; publish will edit it once
		// the message ID is known.
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.editFinal(ctx, e.ID, st, res)
	}()
}

func (s *Service) editFinal(ctx context.Context, id string, st *requestState, res approval.Resolution) {
	edit := MessageEdit{
		Embeds:     []Embed{buildEmbed(st.entry, &res, s.splitLongBlocks)},
		Components: []Component{},
	}
	if _, err := s.client.EditMessage(ctx, s.channelID, st.messageID, edit); err != nil {
		if ctx.Err() == nil {
			s.logf("edit approval request %s: %v", shortID(id), err)
		}
	}
	s.mu.Lock()
	if s.states[id] == st {
		delete(s.states, id)
	}
	s.mu.Unlock()
}

func shortID(id string) string {
	if len(id) <= 8 {
		return id
	}
	return id[:8]
}

func customID(action, id string) string {
	return customIDPrefix + action + ":" + id
}

func parseCustomID(value string) (action, id string, ok bool) {
	if len(value) > 100 || !strings.HasPrefix(value, customIDPrefix) {
		return "", "", false
	}
	rest := strings.TrimPrefix(value, customIDPrefix)
	parts := strings.SplitN(rest, ":", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", false
	}
	return parts[0], parts[1], true
}

// interactionBinding says whether an interaction refers to a request this
// process posted and, if so, whether that request is still open.
type interactionBinding int

const (
	// bindingForeign means the interaction is not tied to a request this
	// process posted (unknown request ID, wrong channel, or wrong message).
	// Such interactions are ignored without any response.
	bindingForeign interactionBinding = iota
	// bindingResolved means the interaction belongs to a request this
	// process posted that has already been decided.
	bindingResolved
	// bindingPending means the interaction belongs to an open request this
	// process posted.
	bindingPending
)

// bindInteraction decides, from the Service state and the interaction alone,
// whether the interaction may act on the approval queue. Component
// interactions must come from the configured channel and point at the message
// this process posted for the request. Modal submissions carry no message, so
// only the request state and the channel are checked.
func (s *Service) bindInteraction(inter Interaction, id string) interactionBinding {
	s.mu.Lock()
	st := s.states[id]
	if st == nil {
		s.mu.Unlock()
		return bindingForeign
	}
	messageID, resolved := st.messageID, st.resolved
	s.mu.Unlock()

	if inter.ChannelID == "" || inter.ChannelID != s.channelID {
		return bindingForeign
	}
	switch inter.Type {
	case InteractionTypeMessageComponent:
		if messageID == "" || inter.Message == nil || inter.Message.ID != messageID {
			return bindingForeign
		}
	case InteractionTypeModalSubmit:
	default:
		return bindingForeign
	}
	if resolved {
		return bindingResolved
	}
	return bindingPending
}

func (s *Service) pendingEntry(id string) (approval.Entry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.states[id]
	if st == nil || st.resolved {
		return approval.Entry{}, false
	}
	return st.entry, true
}

func (s *Service) handleInteraction(ctx context.Context, inter Interaction) {
	switch inter.Type {
	case InteractionTypePing:
		s.respond(ctx, inter, ResponsePong, nil)
		return
	case InteractionTypeMessageComponent, InteractionTypeModalSubmit:
	default:
		return
	}
	action, id, ok := parseCustomID(inter.Data.CustomID)
	if !ok {
		s.respondEphemeral(ctx, inter, "不明な操作です")
		return
	}
	switch action {
	case "approve", "deny":
		if inter.Type != InteractionTypeMessageComponent {
			s.respondEphemeral(ctx, inter, "不明な操作です")
			return
		}
		decision := approval.DecisionAllow
		if action == "deny" {
			decision = approval.DecisionDeny
		}
		s.handleDecision(ctx, inter, id, decision)
	case "question":
		if inter.Type != InteractionTypeMessageComponent {
			s.respondEphemeral(ctx, inter, "不明な操作です")
			return
		}
		s.handleQuestionButton(ctx, inter, id)
	case "modal":
		if inter.Type != InteractionTypeModalSubmit {
			s.respondEphemeral(ctx, inter, "不明な操作です")
			return
		}
		s.handleModalSubmit(ctx, inter, id)
	default:
		s.respondEphemeral(ctx, inter, "不明な操作です")
	}
}

func (s *Service) handleDecision(ctx context.Context, inter Interaction, id string, decision approval.Decision) {
	switch s.bindInteraction(inter, id) {
	case bindingForeign:
		return
	case bindingResolved:
		s.respondEphemeral(ctx, inter, "この依頼はすでに終了しています")
		return
	}
	if err := s.queue.Decide(id, decision, ""); err != nil {
		if errors.Is(err, approval.ErrNotPending) {
			s.respondEphemeral(ctx, inter, "この依頼はすでに終了しています")
			return
		}
		s.logf("decide %s: %v", shortID(id), err)
		s.respondEphemeral(ctx, inter, "この依頼を処理できませんでした")
		return
	}
	// The original message is edited by OnResolved via the REST API. A
	// deferred update acknowledges the interaction immediately.
	if err := s.respond(ctx, inter, ResponseDeferredUpdateMessage, nil); err != nil && ctx.Err() == nil {
		s.logf("ack interaction: %v", err)
	}
}

func (s *Service) handleQuestionButton(ctx context.Context, inter Interaction, id string) {
	switch s.bindInteraction(inter, id) {
	case bindingForeign:
		return
	case bindingResolved:
		s.respondEphemeral(ctx, inter, "この依頼はすでに終了しています")
		return
	}
	if _, ok := s.pendingEntry(id); !ok {
		s.respondEphemeral(ctx, inter, "この依頼はすでに終了しています")
		return
	}
	required := true
	modal := ModalData{
		CustomID: customID("modal", id),
		Title:    "質問を入力",
		Components: []Component{{
			Type: ComponentActionRow,
			Components: []Component{{
				Type:      ComponentTextInput,
				CustomID:  "question",
				Label:     "質問内容",
				Style:     1, // short text input
				Required:  &required,
				MaxLength: 4000,
			}},
		}},
	}
	if err := s.respond(ctx, inter, ResponseModal, modal); err != nil && ctx.Err() == nil {
		s.logf("open modal: %v", err)
	}
}

func (s *Service) handleModalSubmit(ctx context.Context, inter Interaction, id string) {
	switch s.bindInteraction(inter, id) {
	case bindingForeign:
		return
	case bindingResolved:
		s.respondEphemeral(ctx, inter, "この依頼はすでに終了しています")
		return
	}
	entry, ok := s.pendingEntry(id)
	if !ok {
		s.respondEphemeral(ctx, inter, "この依頼はすでに終了しています")
		return
	}
	value, ok := modalTextValue(inter.Data.Components)
	if !ok || strings.TrimSpace(value) == "" {
		s.respondEphemeral(ctx, inter, "回答を入力してください")
		return
	}
	if err := s.queue.Decide(id, approval.DecisionQuestion, value); err != nil {
		if errors.Is(err, approval.ErrNotPending) {
			s.respondEphemeral(ctx, inter, "この依頼はすでに終了しています")
			return
		}
		s.logf("question %s: %v", shortID(id), err)
		s.respondEphemeral(ctx, inter, "回答を送信できませんでした")
		return
	}
	res := approval.Resolution{Kind: approval.OutcomeQuestion, Question: value, At: time.Now().UTC()}
	data := InteractionMessageData{
		Embeds:     []Embed{buildEmbed(entry, &res, s.splitLongBlocks)},
		Components: []Component{},
	}
	if err := s.respond(ctx, inter, ResponseUpdateMessage, data); err != nil && ctx.Err() == nil {
		s.logf("update after modal submit: %v", err)
	}
}

func modalTextValue(rows []Component) (string, bool) {
	for _, row := range rows {
		components := row.Components
		if row.Type == ComponentTextInput {
			components = []Component{row}
		}
		for _, c := range components {
			if c.Type != ComponentTextInput {
				continue
			}
			if c.CustomID == "question" {
				return c.Value, true
			}
			if c.Value != "" {
				return c.Value, true
			}
		}
	}
	return "", false
}

func (s *Service) respond(ctx context.Context, inter Interaction, typ int, data any) error {
	return s.client.InteractionCallback(ctx, inter.ID, inter.Token, InteractionResponse{Type: typ, Data: data})
}

func (s *Service) respondEphemeral(ctx context.Context, inter Interaction, text string) {
	data := InteractionMessageData{Content: text, Components: []Component{}, Flags: MessageFlagEphemeral}
	if err := s.respond(ctx, inter, ResponseChannelMessage, data); err != nil && ctx.Err() == nil {
		s.logf("respond interaction %s: %v", shortID(inter.ID), err)
	}
}
