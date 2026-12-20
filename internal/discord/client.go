package discord

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
)

const (
	// DefaultBaseURL is the REST API base URL for the official Discord API.
	DefaultBaseURL = "https://discord.com/api/v10"
	userAgent      = "DiscordBot (https://github.com/nananek/purrmit, 1.0)"
	maxResponse    = 1 << 20
)

// APIError is returned when Discord responds with a non-2xx status. The
// request URL is deliberately not included because interaction callback
// URLs contain a short-lived interaction token.
type APIError struct {
	Op      string
	Status  int
	Message string
	Code    int
}

func (e *APIError) Error() string {
	msg := sanitizeErrorText(e.Message)
	if msg == "" {
		return fmt.Sprintf("discord %s failed: HTTP %d", e.Op, e.Status)
	}
	if e.Code != 0 {
		return fmt.Sprintf("discord %s failed: HTTP %d: %s (code %d)", e.Op, e.Status, msg, e.Code)
	}
	return fmt.Sprintf("discord %s failed: HTTP %d: %s", e.Op, e.Status, msg)
}

func sanitizeErrorText(s string) string {
	s = strings.TrimSpace(s)
	var b strings.Builder
	n := 0
	for _, r := range s {
		if unicode.IsControl(r) {
			r = ' '
		}
		b.WriteRune(r)
		n++
		if n >= 200 {
			break
		}
	}
	return strings.TrimSpace(b.String())
}

// NormalizeBaseURL validates a Discord-compatible REST base URL. When the URL
// has no path (for example https://noticord.example.ts.net), /api/v10 is
// appended so both official Discord and origin-style compatible services work.
func NormalizeBaseURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return DefaultBaseURL, nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid discord base URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("discord base URL must use http or https")
	}
	if u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("discord base URL must be an http(s) URL without userinfo, query or fragment")
	}
	path := strings.TrimRight(u.EscapedPath(), "/")
	if path == "" {
		u.Path = "/api/v10"
		u.RawPath = ""
	} else {
		u.Path = path
		u.RawPath = ""
	}
	return strings.TrimRight(u.String(), "/"), nil
}

// Client is a thin Discord REST client using only the standard library.
type Client struct {
	baseURL    string
	token      string
	httpClient *http.Client
}

func NewClient(baseURL, token string) (*Client, error) {
	base, err := NormalizeBaseURL(baseURL)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(token) == "" {
		return nil, fmt.Errorf("discord bot token is empty")
	}
	return &Client{
		baseURL: base,
		token:   token,
		httpClient: &http.Client{
			Timeout: 30 * time.Second,
		},
	}, nil
}

func (c *Client) BaseURL() string { return c.baseURL }

func (c *Client) request(ctx context.Context, op, method, path string, body any, auth bool) ([]byte, error) {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("discord %s: encode request: %w", op, err)
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reader)
	if err != nil {
		return nil, fmt.Errorf("discord %s: create request: %w", op, err)
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if auth {
		req.Header.Set("Authorization", "Bot "+c.token)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, fmt.Errorf("discord %s: %w", op, err)
	}
	defer resp.Body.Close()
	data, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
	if readErr != nil {
		return nil, fmt.Errorf("discord %s: read response: %w", op, readErr)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var apiErr struct {
			Message string `json:"message"`
			Code    int    `json:"code"`
		}
		_ = json.Unmarshal(data, &apiErr)
		if apiErr.Message == "" {
			apiErr.Message = http.StatusText(resp.StatusCode)
		}
		return nil, &APIError{Op: op, Status: resp.StatusCode, Message: apiErr.Message, Code: apiErr.Code}
	}
	return data, nil
}

func (c *Client) CreateMessage(ctx context.Context, channelID string, msg MessageRequest) (*Message, error) {
	if msg.Components == nil {
		msg.Components = []Component{}
	}
	data, err := c.request(ctx, "create message", http.MethodPost, "/channels/"+url.PathEscape(channelID)+"/messages", msg, true)
	if err != nil {
		return nil, err
	}
	var out Message
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("discord create message: decode response: %w", err)
	}
	if out.ID == "" {
		return nil, fmt.Errorf("discord create message: response has no message id")
	}
	return &out, nil
}

func (c *Client) EditMessage(ctx context.Context, channelID, messageID string, edit MessageEdit) (*Message, error) {
	if edit.Components == nil {
		edit.Components = []Component{}
	}
	path := "/channels/" + url.PathEscape(channelID) + "/messages/" + url.PathEscape(messageID)
	data, err := c.request(ctx, "edit message", http.MethodPatch, path, edit, true)
	if err != nil {
		return nil, err
	}
	var out Message
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("discord edit message: decode response: %w", err)
	}
	return &out, nil
}

func (c *Client) GetGatewayURL(ctx context.Context) (string, error) {
	data, err := c.request(ctx, "get gateway", http.MethodGet, "/gateway", nil, true)
	if err != nil {
		return "", err
	}
	var out struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return "", fmt.Errorf("discord get gateway: decode response: %w", err)
	}
	if out.URL == "" {
		return "", fmt.Errorf("discord get gateway: response has no url")
	}
	return out.URL, nil
}

func (c *Client) InteractionCallback(ctx context.Context, interactionID, token string, resp InteractionResponse) error {
	path := "/interactions/" + url.PathEscape(interactionID) + "/" + url.PathEscape(token) + "/callback"
	_, err := c.request(ctx, "interaction callback", http.MethodPost, path, resp, false)
	return err
}
