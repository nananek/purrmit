package tailnet

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"tailscale.com/tsnet"
)

type ServerConfig struct {
	Hostname    string
	AuthKey     string
	Tags        []string
	AllowedTags []string
	ListenPort  int
}

// Server wraps an ephemeral tsnet node and its listener.
type Server struct {
	ts       *tsnet.Server
	listener net.Listener
	verifier Verifier
	dir      string
	dnsName  string
	mu       sync.Mutex
	closed   bool
}

func Start(ctx context.Context, cfg ServerConfig) (*Server, error) {
	if cfg.AuthKey == "" {
		return nil, fmt.Errorf("auth key is required")
	}
	dir, err := newTempStateDir()
	if err != nil {
		return nil, fmt.Errorf("create tsnet state directory: %w", err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(dir)
		}
	}()

	ts := &tsnet.Server{
		Hostname:      cfg.Hostname,
		Dir:           dir,
		AuthKey:       cfg.AuthKey,
		Ephemeral:     true,
		AdvertiseTags: cfg.Tags,
		UserLogf:      func(string, ...any) {},
		Logf:          func(string, ...any) {},
	}
	if _, err := ts.Up(ctx); err != nil {
		_ = ts.Close()
		return nil, fmt.Errorf("connect to tailnet: %w", err)
	}
	ln, err := ts.Listen("tcp", fmt.Sprintf(":%d", cfg.ListenPort))
	if err != nil {
		_ = ts.Close()
		return nil, fmt.Errorf("listen on tailnet: %w", err)
	}
	lc, err := ts.LocalClient()
	if err != nil {
		_ = ln.Close()
		_ = ts.Close()
		return nil, fmt.Errorf("local tailscale client: %w", err)
	}
	v := &WhoIsVerifier{Client: lc, AllowedTags: cfg.AllowedTags}
	dnsName := strings.TrimSuffix(cfg.Hostname, ".")
	statusCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if st, err := lc.Status(statusCtx); err == nil && st.Self != nil && st.Self.DNSName != "" {
		dnsName = strings.TrimSuffix(st.Self.DNSName, ".")
	}
	cleanup = false
	return &Server{ts: ts, listener: ln, verifier: v, dir: dir, dnsName: dnsName}, nil
}

func (s *Server) Listener() net.Listener { return s.listener }
func (s *Server) Verifier() Verifier     { return s.verifier }
func (s *Server) StateDir() string       { return s.dir }
func (s *Server) DNSName() string        { return s.dnsName }

func (s *Server) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.mu.Unlock()

	var firstErr error
	if s.listener != nil {
		if err := s.listener.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if s.ts != nil {
		if err := s.ts.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if s.dir != "" {
		if err := os.RemoveAll(s.dir); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func newTempStateDir() (string, error) {
	if runtimeDir := os.Getenv("XDG_RUNTIME_DIR"); runtimeDir != "" {
		base := filepath.Join(runtimeDir, "purrmit")
		if err := os.MkdirAll(base, 0o700); err == nil {
			if info, err := os.Stat(base); err == nil && info.IsDir() {
				if dir, err := os.MkdirTemp(base, "tsnet-*"); err == nil {
					_ = os.Chmod(dir, 0o700)
					return dir, nil
				}
			}
		}
	}
	dir, err := os.MkdirTemp("", "purrmit-tsnet-*")
	if err != nil {
		return "", err
	}
	_ = os.Chmod(dir, 0o700)
	return dir, nil
}
