package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"sort"
	"syscall"
	"time"

	"github.com/nananek/purrmit/internal/approval"
	"github.com/nananek/purrmit/internal/audit"
	"github.com/nananek/purrmit/internal/config"
	"github.com/nananek/purrmit/internal/console"
	"github.com/nananek/purrmit/internal/discord"
	"github.com/nananek/purrmit/internal/executor"
	"github.com/nananek/purrmit/internal/fileop"
	"github.com/nananek/purrmit/internal/protocol"
	"github.com/nananek/purrmit/internal/sshserver"
	"github.com/nananek/purrmit/internal/tailnet"
	"golang.org/x/term"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "purrmit: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("purrmit", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	confPath := fs.String("conf", "", "設定ファイルのパス")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "使い方: purrmit [--conf PATH]")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("予期しない引数があります")
	}

	if !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
		return fmt.Errorf("端末で実行してください")
	}

	path := *confPath
	if path == "" {
		var err error
		path, err = config.DefaultConfigPath()
		if err != nil {
			return err
		}
	}
	cfg, err := config.Load(path)
	if err != nil {
		return err
	}

	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		return fmt.Errorf("create state directory: %w", err)
	}
	info, err := os.Stat(cfg.StateDir)
	if err != nil {
		return fmt.Errorf("state directory: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("state_dir is not a directory")
	}
	if err := os.Chmod(cfg.StateDir, 0o700); err != nil {
		return fmt.Errorf("chmod state directory: %w", err)
	}

	authKey, err := tailnet.ReadAuthKey(cfg.Tailscale.AuthKeyFile)
	if err != nil {
		return err
	}

	hostKey, err := sshserver.LoadOrCreateHostKey(cfg.StateDir)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "purrmit: SSH ホスト鍵 %s\n", sshserver.HostKeyFingerprint(hostKey))

	authorizedKeys, err := sshserver.LoadAuthorizedKeys(cfg.AuthorizedKeysFile)
	if err != nil {
		return err
	}

	auditLog, err := audit.Open(filepath.Join(cfg.StateDir, "audit.jsonl"))
	if err != nil {
		return fmt.Errorf("open audit log: %w", err)
	}
	defer auditLog.Close()

	var discordClient *discord.Client
	if cfg.Discord.Enabled() {
		token, err := discord.ReadBotToken(cfg.Discord.TokenFile)
		if err != nil {
			return err
		}
		discordClient, err = discord.NewClient(cfg.Discord.BaseURL, token)
		token = ""
		if err != nil {
			return err
		}
	}

	runner := executor.NewRunner()
	var discordSvc *discord.Service
	queue := approval.New(approval.Options{
		MaxPending:      cfg.MaxPending,
		ApprovalTimeout: time.Duration(cfg.ApprovalTimeoutSec) * time.Second,
		Audit:           auditLog,
		Start: func(sub approval.Submission) (executor.Handle, error) {
			if protocol.IsFileKind(sub.Snapshot.Kind) {
				return fileop.Start(fileop.Spec{
					TargetName: sub.Snapshot.Target,
					Target:     sub.Target,
					Snapshot:   sub.Snapshot,
					Cwd:        sub.EffectiveCwd,
					Timeout:    time.Duration(sub.Snapshot.TimeoutSec) * time.Second,
				})
			}
			return runner.Start(executor.Spec{
				TargetName: sub.Snapshot.Target,
				Target:     sub.Target,
				Command:    sub.ExecCommand,
				Cwd:        sub.EffectiveCwd,
				Timeout:    time.Duration(sub.Snapshot.TimeoutSec) * time.Second,
			})
		},
		OnNewPending: func(entry approval.Entry) {
			if len(cfg.NotifyCommand) > 0 {
				args := append([]string(nil), cfg.NotifyCommand...)
				go func() {
					_ = console.RunNotify(args)
				}()
			}
			if discordSvc != nil {
				discordSvc.OnPending(entry)
			}
		},
		OnResolved: func(entry approval.Entry, res approval.Resolution) {
			if discordSvc != nil {
				discordSvc.OnResolved(entry, res)
			}
		},
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if discordClient != nil {
		discordSvc = discord.NewService(discordClient, cfg.Discord.ChannelID, queue, cfg.Discord.SplitLongBlocks, log.New(os.Stderr, "purrmit: discord: ", log.LstdFlags))
		discordSvc.Start(ctx)
		defer discordSvc.Close()
	}
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigCh)
	go func() {
		select {
		case <-sigCh:
			cancel()
		case <-ctx.Done():
		}
	}()

	expiryDone := make(chan struct{})
	go func() {
		defer close(expiryDone)
		t := time.NewTicker(100 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				queue.Expire()
			}
		}
	}()

	tailCtx, tailCancel := context.WithTimeout(ctx, 2*time.Minute)
	tn, err := tailnet.Start(tailCtx, tailnet.ServerConfig{
		Hostname:    cfg.Tailscale.Hostname,
		AuthKey:     authKey,
		Tags:        cfg.Tailscale.Tags,
		AllowedTags: cfg.Tailscale.AllowedTags,
		ListenPort:  cfg.Tailscale.ListenPort,
	})
	tailCancel()
	authKey = ""
	if err != nil {
		return err
	}

	sshSrv, err := sshserver.New(sshserver.Config{
		Listener:              tn.Listener(),
		Verifier:              tn.Verifier(),
		HostKey:               hostKey,
		AuthorizedKeys:        authorizedKeys,
		SSHUser:               cfg.SSHUser,
		MaxConnections:        cfg.MaxConnections,
		Targets:               cfg.Targets,
		DefaultExecTimeoutSec: cfg.DefaultExecTimeoutSec,
		MaxExecTimeoutSec:     cfg.MaxExecTimeoutSec,
		Queue:                 queue,
	})
	if err != nil {
		_ = tn.Close()
		return err
	}

	serveErrCh := make(chan error, 1)
	go func() {
		err := sshSrv.Serve(context.Background())
		if err != nil {
			cancel()
		}
		serveErrCh <- err
	}()

	consoleErr := console.RunWithConnection(ctx, queue, connectionInfoFor(cfg, tn.DNSName()))
	cancel()
	queue.Shutdown(5 * time.Second)
	_ = sshSrv.Close()
	_ = tn.Close()
	<-expiryDone

	var serveErr error
	select {
	case serveErr = <-serveErrCh:
	default:
	}
	if consoleErr != nil {
		return consoleErr
	}
	if serveErr != nil {
		return fmt.Errorf("SSH サーバー: %w", serveErr)
	}
	return nil
}

func connectionInfoFor(cfg *config.Config, hostname string) console.ConnectionInfo {
	home, _ := os.UserHomeDir()
	var localNames []string
	for name, target := range cfg.Targets {
		if target.Type == "local" {
			localNames = append(localNames, name)
		}
	}
	sort.Strings(localNames)
	cwd := ""
	if len(localNames) > 0 {
		name := localNames[0]
		if _, ok := cfg.Targets["local"]; ok && cfg.Targets["local"].Type == "local" {
			name = "local"
		}
		if resolved, err := executor.ResolveLocalCwd(cfg.Targets[name], ""); err == nil {
			cwd = resolved
		}
	}
	return console.ConnectionInfo{
		ExecutionHost: executionHostLabel(),
		SSHHostname:   hostname,
		SSHUser:       cfg.SSHUser,
		SSHPort:       cfg.Tailscale.ListenPort,
		LocalCwd:      cwd,
		HomeDir:       home,
	}
}

func executionHostLabel() string {
	username := ""
	if u, err := user.Current(); err == nil {
		username = u.Username
	}
	hostname, _ := os.Hostname()
	switch {
	case username == "":
		return hostname
	case hostname == "":
		return username
	default:
		return username + "@" + hostname
	}
}
