package sshserver

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"sync"
	"time"

	"github.com/nananek/purrmit/internal/approval"
	"github.com/nananek/purrmit/internal/config"
	"github.com/nananek/purrmit/internal/executor"
	"github.com/nananek/purrmit/internal/protocol"
	"github.com/nananek/purrmit/internal/tailnet"
	"golang.org/x/crypto/ssh"
)

const (
	DefaultAuthTimeout    = 10 * time.Second
	DefaultRequestTimeout = 30 * time.Second
)

// unknownExecMessage is returned for an exec command that is neither
// hello nor a known request kind. It lists the usable kinds and does not
// echo the input command.
const unknownExecMessage = "unknown exec command: use hello, request, fetch, create, or edit"

type Config struct {
	Listener              net.Listener
	Verifier              tailnet.Verifier
	HostKey               ssh.Signer
	AuthorizedKeys        []AuthorizedKey
	SSHUser               string
	MaxConnections        int
	Targets               map[string]config.Target
	DefaultExecTimeoutSec int
	MaxExecTimeoutSec     int
	Queue                 *approval.Queue
	AuthTimeout           time.Duration
	RequestTimeout        time.Duration
}

type Server struct {
	cfg    Config
	sem    chan struct{}
	mu     sync.Mutex
	conns  map[net.Conn]struct{}
	closed bool
	wg     sync.WaitGroup
}

func New(cfg Config) (*Server, error) {
	if cfg.Listener == nil {
		return nil, fmt.Errorf("listener is required")
	}
	if cfg.Verifier == nil {
		return nil, fmt.Errorf("peer verifier is required")
	}
	if cfg.HostKey == nil {
		return nil, fmt.Errorf("host key is required")
	}
	if len(cfg.AuthorizedKeys) == 0 {
		return nil, fmt.Errorf("authorized keys are required")
	}
	if cfg.SSHUser == "" {
		return nil, fmt.Errorf("ssh user is required")
	}
	if cfg.MaxConnections < 1 {
		return nil, fmt.Errorf("max connections must be positive")
	}
	if cfg.Queue == nil {
		return nil, fmt.Errorf("approval queue is required")
	}
	if cfg.AuthTimeout <= 0 {
		cfg.AuthTimeout = DefaultAuthTimeout
	}
	if cfg.RequestTimeout <= 0 {
		cfg.RequestTimeout = DefaultRequestTimeout
	}
	return &Server{
		cfg:   cfg,
		sem:   make(chan struct{}, cfg.MaxConnections),
		conns: make(map[net.Conn]struct{}),
	}, nil
}

func (s *Server) Serve(ctx context.Context) error {
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = s.Close()
		case <-done:
		}
	}()

	for {
		conn, err := s.cfg.Listener.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			select {
			case <-ctx.Done():
				return nil
			default:
			}
			return err
		}
		select {
		case s.sem <- struct{}{}:
		default:
			_ = conn.Close()
			continue
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			<-s.sem
			_ = conn.Close()
			return nil
		}
		s.conns[conn] = struct{}{}
		s.wg.Add(1)
		s.mu.Unlock()
		go s.handleConn(ctx, conn)
	}
}

func (s *Server) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	listener := s.cfg.Listener
	conns := make([]net.Conn, 0, len(s.conns))
	for c := range s.conns {
		conns = append(conns, c)
	}
	s.mu.Unlock()

	var firstErr error
	if listener != nil {
		if err := listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) && firstErr == nil {
			firstErr = err
		}
	}
	for _, c := range conns {
		_ = c.Close()
	}
	s.wg.Wait()
	return firstErr
}

func (s *Server) handleConn(ctx context.Context, raw net.Conn) {
	defer func() {
		_ = raw.Close()
		s.mu.Lock()
		delete(s.conns, raw)
		s.mu.Unlock()
		<-s.sem
		s.wg.Done()
	}()

	verifyCtx, verifyCancel := context.WithTimeout(ctx, 5*time.Second)
	peer, err := s.cfg.Verifier.Verify(verifyCtx, raw.RemoteAddr())
	verifyCancel()
	if err != nil {
		return
	}

	_ = raw.SetDeadline(time.Now().Add(s.cfg.AuthTimeout))
	var usedKey AuthorizedKey
	var usedKeyMu sync.Mutex
	serverCfg := &ssh.ServerConfig{
		ServerVersion: "SSH-2.0-purrmit",
		PublicKeyCallback: func(meta ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if meta.User() != s.cfg.SSHUser {
				return nil, fmt.Errorf("unauthorized user")
			}
			ak, ok := matchAuthorizedKey(s.cfg.AuthorizedKeys, key)
			if !ok {
				return nil, fmt.Errorf("unauthorized key")
			}
			usedKeyMu.Lock()
			usedKey = ak
			usedKeyMu.Unlock()
			return &ssh.Permissions{}, nil
		},
	}
	serverCfg.AddHostKey(s.cfg.HostKey)

	sshConn, chans, reqs, err := ssh.NewServerConn(raw, serverCfg)
	if err != nil {
		return
	}
	defer sshConn.Close()
	_ = raw.SetDeadline(time.Time{})
	_ = raw.SetReadDeadline(time.Now().Add(s.cfg.RequestTimeout))

	usedKeyMu.Lock()
	keyInfo := usedKey
	usedKeyMu.Unlock()
	if keyInfo.Key == nil {
		return
	}
	appPeer := approval.PeerInfo{
		NodeName:       peer.NodeName,
		Tags:           append([]string(nil), peer.Tags...),
		IP:             peer.IP,
		KeyFingerprint: ssh.FingerprintSHA256(keyInfo.Key),
		KeyComment:     keyInfo.Comment,
	}

	connClosed := make(chan struct{})
	go func() {
		_ = sshConn.Wait()
		close(connClosed)
	}()
	go func() {
		for req := range reqs {
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		}
	}()

	timer := time.NewTimer(s.cfg.RequestTimeout)
	defer timer.Stop()

	for {
		select {
		case <-connClosed:
			return
		case <-timer.C:
			return
		case newCh, ok := <-chans:
			if !ok {
				return
			}
			if newCh.ChannelType() != "session" {
				_ = newCh.Reject(ssh.UnknownChannelType, "only session channels are allowed")
				continue
			}
			session, sessionReqs, err := newCh.Accept()
			if err != nil {
				return
			}
			s.handleSession(session, sessionReqs, sshConn, raw, connClosed, timer, appPeer)
			return
		}
	}
}

func (s *Server) handleSession(session ssh.Channel, requests <-chan *ssh.Request, sshConn *ssh.ServerConn, raw net.Conn, connClosed <-chan struct{}, timer *time.Timer, peer approval.PeerInfo) {
	defer session.Close()
	for {
		select {
		case <-connClosed:
			return
		case <-timer.C:
			return
		case req, ok := <-requests:
			if !ok {
				return
			}
			if req.Type != "exec" {
				if req.WantReply {
					_ = req.Reply(false, nil)
				}
				continue
			}
			var payload struct {
				Command string
			}
			if err := ssh.Unmarshal(req.Payload, &payload); err != nil {
				if req.WantReply {
					_ = req.Reply(false, nil)
				}
				return
			}
			if req.WantReply {
				if err := req.Reply(true, nil); err != nil {
					return
				}
			}
			switch {
			case payload.Command == protocol.KindHello:
				// hello needs no approval and reads no stdin: it only
				// returns the guide, the targets and the limits.
				_ = writeEvent(session, s.helloEvent())
				sendExitStatus(session, 0)
			case protocol.IsKind(payload.Command):
				s.processRequest(session, raw, connClosed, timer, peer, payload.Command)
			default:
				_ = writeEvent(session, protocol.NewError(protocol.CodeInvalidRequest, unknownExecMessage))
				sendExitStatus(session, 1)
			}
			return
		}
	}
}

// helloEvent builds the response to exec hello. Target names are sorted,
// and SSH destinations and ports are not included: the agent does not
// need them.
func (s *Server) helloEvent() protocol.HelloEvent {
	names := make([]string, 0, len(s.cfg.Targets))
	for name := range s.cfg.Targets {
		names = append(names, name)
	}
	sort.Strings(names)
	targets := make([]protocol.HelloTarget, 0, len(names))
	for _, name := range names {
		target := s.cfg.Targets[name]
		targets = append(targets, protocol.HelloTarget{
			Name: name,
			Type: target.Type,
			Cwd:  target.Cwd,
		})
	}
	return protocol.NewHello(protocol.HelloGuide, targets, protocol.HelloLimits{
		DefaultExecTimeoutSec: s.cfg.DefaultExecTimeoutSec,
		MaxExecTimeoutSec:     s.cfg.MaxExecTimeoutSec,
	})
}

type readResult struct {
	validated *protocol.Validated
	err       *protocol.Error
}

func (s *Server) processRequest(session ssh.Channel, raw net.Conn, connClosed <-chan struct{}, timer *time.Timer, peer approval.PeerInfo, kind string) {
	reqCh := make(chan readResult, 1)
	opts := protocol.Options{
		DefaultExecTimeoutSec: s.cfg.DefaultExecTimeoutSec,
		MaxExecTimeoutSec:     s.cfg.MaxExecTimeoutSec,
		TargetExists: func(name string) bool {
			_, ok := s.cfg.Targets[name]
			return ok
		},
	}
	go func() {
		v, perr := protocol.ReadAndValidateKind(session, kind, opts)
		reqCh <- readResult{validated: v, err: perr}
	}()

	var res readResult
	select {
	case res = <-reqCh:
	case <-connClosed:
		return
	case <-timer.C:
		_ = raw.Close()
		return
	}
	timer.Stop()
	_ = raw.SetReadDeadline(time.Time{})

	if res.err != nil || res.validated == nil {
		perr := res.err
		if perr == nil {
			perr = &protocol.Error{Code: protocol.CodeInvalidRequest, Message: "invalid request"}
		}
		_ = writeEvent(session, protocol.NewError(perr.Code, perr.Message))
		sendExitStatus(session, 1)
		return
	}
	val := res.validated
	target, ok := s.cfg.Targets[val.Snapshot.Target]
	if !ok {
		_ = writeEvent(session, protocol.NewError(protocol.CodeUnknownTarget, "unknown target"))
		sendExitStatus(session, 1)
		return
	}

	var effectiveCwd, execCommand string
	if target.Type == "local" {
		cwd, err := executor.ResolveLocalCwd(target, val.Snapshot.Cwd)
		if err != nil {
			_ = writeEvent(session, protocol.NewError(protocol.CodeInternal, "failed to resolve working directory"))
			sendExitStatus(session, 1)
			return
		}
		effectiveCwd = cwd
		execCommand = val.Snapshot.Command
	} else {
		cwd := executor.ResolveSSHCwd(target, val.Snapshot.Cwd)
		effectiveCwd = cwd
		execCommand = executor.RemoteCommand(val.Snapshot.Command, cwd)
	}
	if protocol.IsFileKind(kind) {
		// File commands have no shell command. The summary is what
		// the running list shows; the detail view shows the path,
		// the hashes and the full new content from the snapshot.
		execCommand = kind + " " + val.Snapshot.Path
	}

	sub := approval.Submission{
		ID:           val.ID,
		Snapshot:     val.Snapshot,
		Digest:       val.Digest,
		Peer:         peer,
		Target:       target,
		EffectiveCwd: effectiveCwd,
		ExecCommand:  execCommand,
	}
	pending, err := s.cfg.Queue.Submit(sub)
	if err != nil {
		code := protocol.CodeInternal
		msg := "failed to enqueue request"
		if errors.Is(err, approval.ErrBusy) || errors.Is(err, approval.ErrClosed) {
			code = protocol.CodeBusy
			msg = "too many pending requests"
		}
		_ = writeEvent(session, protocol.NewError(code, msg))
		sendExitStatus(session, 1)
		return
	}

	monitorStop := make(chan struct{})
	go func() {
		select {
		case <-connClosed:
			s.cfg.Queue.Cancel(pending.ID)
		case <-monitorStop:
		}
	}()
	defer close(monitorStop)

	if err := writeEvent(session, protocol.NewPending(pending.ID, pending.ExpiresAt.UTC().Format(time.RFC3339))); err != nil {
		s.cfg.Queue.Cancel(pending.ID)
		return
	}

	var outcome approval.Outcome
	select {
	case outcome = <-pending.Outcome:
	case <-connClosed:
		s.cfg.Queue.Cancel(pending.ID)
		outcome = <-pending.Outcome
	}

	switch outcome.Kind {
	case approval.OutcomeDeny:
		_ = writeEvent(session, protocol.NewDenied(outcome.ID, outcome.Reason))
		sendExitStatus(session, 1)
	case approval.OutcomeQuestion:
		_ = writeEvent(session, protocol.NewQuestion(outcome.ID, outcome.Question))
		sendExitStatus(session, 1)
	case approval.OutcomeTimeout:
		_ = writeEvent(session, protocol.NewTimeout(outcome.ID))
		sendExitStatus(session, 1)
	case approval.OutcomeStartError:
		msg := "failed to start command"
		if outcome.Err != nil {
			msg = outcome.Err.Error()
		}
		_ = writeEvent(session, protocol.NewError(protocol.CodeInternal, msg))
		sendExitStatus(session, 1)
	case approval.OutcomeCanceled:
		return
	case approval.OutcomeAllow:
		s.streamExecution(session, outcome.ID, outcome.Handle, connClosed)
	}
}

func (s *Server) streamExecution(session ssh.Channel, id string, handle executor.Handle, connClosed <-chan struct{}) {
	canWrite := true
	if err := writeEvent(session, protocol.NewApproved(id)); err != nil {
		canWrite = false
	}
	for ev := range handle.Output() {
		if !canWrite {
			continue
		}
		eventName := "stdout"
		if ev.Stream == executor.StreamStderr {
			eventName = "stderr"
		}
		if err := writeEvent(session, protocol.NewData(eventName, ev.Data)); err != nil {
			canWrite = false
		}
	}
	res := handle.Result()
	if !canWrite {
		return
	}
	_ = writeEvent(session, protocol.NewExit(res.Code, res.TimedOut))
	sendExitStatus(session, uint32(res.Code))
}

func writeEvent(session ssh.Channel, event any) error {
	data, err := protocol.EncodeEvent(event)
	if err != nil {
		return err
	}
	for len(data) > 0 {
		n, err := session.Write(data)
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("short write")
		}
		data = data[n:]
	}
	return nil
}

func sendExitStatus(session ssh.Channel, code uint32) {
	_, _ = session.SendRequest("exit-status", false, ssh.Marshal(struct {
		Status uint32
	}{Status: code}))
}
