package discord

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"sync"
	"time"
)

const (
	gatewayOpDispatch       = 0
	gatewayOpHeartbeat      = 1
	gatewayOpIdentify       = 2
	gatewayOpResume         = 6
	gatewayOpReconnect      = 7
	gatewayOpInvalidSession = 9
	gatewayOpHello          = 10
	gatewayOpHeartbeatAck   = 11
)

const (
	// defaultHeartbeatIntervalMillis is used when a gateway Hello carries a
	// heartbeat_interval outside the accepted range.
	defaultHeartbeatIntervalMillis = 41250
	minHeartbeatIntervalMillis     = 100
	maxHeartbeatIntervalMillis     = 300000
)

// heartbeatIntervalFromMillis converts a gateway Hello heartbeat_interval
// (milliseconds) to a duration, falling back to the default when the value is
// out of range. Validating before the conversion keeps the multiplication from
// overflowing, so time.NewTicker never receives a non-positive interval.
func heartbeatIntervalFromMillis(ms int) time.Duration {
	if ms < minHeartbeatIntervalMillis || ms > maxHeartbeatIntervalMillis {
		ms = defaultHeartbeatIntervalMillis
	}
	return time.Duration(ms) * time.Millisecond
}

type gatewayEnvelope struct {
	Op int             `json:"op"`
	D  json.RawMessage `json:"d,omitempty"`
	S  *int64          `json:"s,omitempty"`
	T  string          `json:"t,omitempty"`
}

// Gateway receives INTERACTION_CREATE events over the Discord Gateway.
type Gateway struct {
	client  *Client
	handler func(context.Context, Interaction)
	logger  *log.Logger

	mu        sync.Mutex
	sessionID string
	resumeURL string
	seq       int64
}

func NewGateway(client *Client, handler func(context.Context, Interaction), logger *log.Logger) *Gateway {
	if logger == nil {
		logger = log.New(discardWriter{}, "", 0)
	}
	return &Gateway{client: client, handler: handler, logger: logger}
}

type discardWriter struct{}

func (discardWriter) Write(p []byte) (int, error) { return len(p), nil }

func (g *Gateway) Run(ctx context.Context) {
	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		start := time.Now()
		err := g.runOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			g.logger.Printf("gateway: %v", err)
		}
		if time.Since(start) > 30*time.Second {
			backoff = time.Second
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
}

func (g *Gateway) session() (string, string, int64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.sessionID, g.resumeURL, g.seq
}

func (g *Gateway) setSession(id, resumeURL string) {
	g.mu.Lock()
	g.sessionID = id
	g.resumeURL = resumeURL
	g.mu.Unlock()
}

func (g *Gateway) clearSession() {
	g.mu.Lock()
	g.sessionID = ""
	g.resumeURL = ""
	g.seq = 0
	g.mu.Unlock()
}

func (g *Gateway) setSeq(seq int64) {
	g.mu.Lock()
	g.seq = seq
	g.mu.Unlock()
}

func (g *Gateway) currentSeq() int64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.seq
}

func gatewayConnectURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("parse gateway url: %w", err)
	}
	if u.Scheme != "ws" && u.Scheme != "wss" {
		return "", fmt.Errorf("gateway url scheme must be ws or wss")
	}
	q := u.Query()
	q.Set("v", "10")
	q.Set("encoding", "json")
	u.RawQuery = q.Encode()
	return u.String(), nil
}

var errGatewayReconnect = errors.New("gateway requested reconnect")
var errGatewayInvalidSession = errors.New("gateway invalid session")

func (g *Gateway) runOnce(ctx context.Context) error {
	_, resumeURL, _ := g.session()
	connectURL := resumeURL
	if connectURL == "" {
		var err error
		connectURL, err = g.client.GetGatewayURL(ctx)
		if err != nil {
			return err
		}
	}
	connectURL, err := gatewayConnectURL(connectURL)
	if err != nil {
		return err
	}
	ws, err := dialWebSocket(ctx, connectURL)
	if err != nil {
		return err
	}

	subCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer ws.Close()
	var cancelOnce sync.Once
	stopWS := func() {
		cancelOnce.Do(func() {
			cancel()
			_ = ws.Close()
		})
	}
	go func() {
		<-subCtx.Done()
		_ = ws.Close()
	}()

	// Wait for Hello before identifying.
	_ = ws.conn.SetReadDeadline(time.Now().Add(30 * time.Second))
	helloRaw, err := ws.ReadMessage()
	if err != nil {
		return fmt.Errorf("read hello: %w", err)
	}
	_ = ws.conn.SetReadDeadline(time.Time{})
	var hello gatewayEnvelope
	if err := json.Unmarshal(helloRaw, &hello); err != nil || hello.Op != gatewayOpHello {
		return fmt.Errorf("unexpected gateway hello")
	}
	var helloData struct {
		HeartbeatInterval int `json:"heartbeat_interval"`
	}
	if err := json.Unmarshal(hello.D, &helloData); err != nil {
		helloData.HeartbeatInterval = 0
	}
	heartbeatInterval := heartbeatIntervalFromMillis(helloData.HeartbeatInterval)

	var writeMu sync.Mutex
	send := func(v any) error {
		data, err := json.Marshal(v)
		if err != nil {
			return err
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		return ws.WriteText(data)
	}

	sessionID, _, lastSeq := g.session()
	if sessionID != "" {
		var seq any
		if lastSeq > 0 {
			seq = lastSeq
		}
		err = send(map[string]any{
			"op": gatewayOpResume,
			"d": map[string]any{
				"token":      g.client.token,
				"session_id": sessionID,
				"seq":        seq,
			},
		})
	} else {
		err = send(map[string]any{
			"op": gatewayOpIdentify,
			"d": map[string]any{
				"token":   g.client.token,
				"intents": 0,
				"properties": map[string]any{
					"os":      "linux",
					"browser": "purrmit",
					"device":  "purrmit",
				},
			},
		})
	}
	if err != nil {
		return fmt.Errorf("send gateway auth: %w", err)
	}

	// Heartbeat loop. A missed ACK closes the connection so Run can reconnect.
	hbCtx, hbCancel := context.WithCancel(subCtx)
	defer hbCancel()
	hbErr := make(chan error, 1)
	ackCh := make(chan struct{}, 1)
	go func() {
		ticker := time.NewTicker(heartbeatInterval)
		defer ticker.Stop()
		awaitingAck := false
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-ackCh:
				awaitingAck = false
			case <-ticker.C:
				if awaitingAck {
					select {
					case hbErr <- fmt.Errorf("heartbeat ACK timed out"):
					default:
					}
					stopWS()
					return
				}
				awaitingAck = true
				var seq any
				if s := g.currentSeq(); s > 0 {
					seq = s
				}
				if err := send(map[string]any{"op": gatewayOpHeartbeat, "d": seq}); err != nil {
					select {
					case hbErr <- err:
					default:
					}
					stopWS()
					return
				}
			}
		}
	}()

	for {
		select {
		case <-subCtx.Done():
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return errors.New("gateway connection closed")
		case err := <-hbErr:
			return err
		default:
		}
		msg, err := ws.ReadMessage()
		if err != nil {
			var ce *wsCloseError
			if errors.As(err, &ce) && ce.Code == 4004 {
				g.clearSession()
				return fmt.Errorf("gateway authentication failed")
			}
			select {
			case herr := <-hbErr:
				return herr
			default:
			}
			return err
		}
		var env gatewayEnvelope
		if err := json.Unmarshal(msg, &env); err != nil {
			continue
		}
		switch env.Op {
		case gatewayOpDispatch:
			if env.S != nil {
				g.setSeq(*env.S)
			}
			switch env.T {
			case "READY":
				var ready struct {
					SessionID        string `json:"session_id"`
					ResumeGatewayURL string `json:"resume_gateway_url"`
				}
				if json.Unmarshal(env.D, &ready) == nil {
					g.setSession(ready.SessionID, ready.ResumeGatewayURL)
				}
			case "INTERACTION_CREATE":
				var inter Interaction
				if err := json.Unmarshal(env.D, &inter); err != nil {
					continue
				}
				if g.handler != nil {
					go g.handler(ctx, inter)
				}
			}
		case gatewayOpHeartbeat:
			var seq any
			if s := g.currentSeq(); s > 0 {
				seq = s
			}
			_ = send(map[string]any{"op": gatewayOpHeartbeat, "d": seq})
		case gatewayOpHeartbeatAck:
			select {
			case ackCh <- struct{}{}:
			default:
			}
		case gatewayOpReconnect:
			return errGatewayReconnect
		case gatewayOpInvalidSession:
			g.clearSession()
			var resumable bool
			_ = json.Unmarshal(env.D, &resumable)
			if !resumable {
				return errGatewayInvalidSession
			}
			return errGatewayReconnect
		}
	}
}
