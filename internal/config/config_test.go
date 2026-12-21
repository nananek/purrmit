package config

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func writeAuthKey(t *testing.T, dir string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(dir, "tailscale-authkey")
	if err := os.WriteFile(p, []byte("tskey-auth-test\n"), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	return p
}

func baseJSON(authPath string) string {
	return fmt.Sprintf(`{
  "tailscale": {
    "hostname": "purrmit",
    "auth_key_file": %q,
    "tags": ["tag:muse-use"],
    "allowed_tags": ["tag:muse-agent"],
    "listen_port": 22
  },
  "ssh_user": "agent",
  "targets": {
    "local": {"type": "local"},
    "prod": {"type": "ssh", "destination": "deploy@prod.example"}
  }
}`, authPath)
}

func TestParseDefaultsAndPaths(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_STATE_HOME", "")

	cfgDir := filepath.Join(home, ".config", "purrmit")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	authPath := writeAuthKey(t, cfgDir, 0o600)

	cfg, err := Parse([]byte(baseJSON(authPath)))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.ApprovalTimeoutSec != 600 || cfg.DefaultExecTimeoutSec != 300 || cfg.MaxExecTimeoutSec != 3600 {
		t.Fatalf("unexpected timeout defaults: %+v", cfg)
	}
	if cfg.MaxConnections != 16 || cfg.MaxPending != 32 || cfg.SSHUser != "agent" {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	if cfg.Tailscale.Hostname != "purrmit" {
		t.Fatalf("explicit hostname = %q, want purrmit", cfg.Tailscale.Hostname)
	}
	if cfg.AuthorizedKeysFile != filepath.Join(cfgDir, "authorized_keys") {
		t.Fatalf("authorized_keys_file = %q", cfg.AuthorizedKeysFile)
	}
	if cfg.StateDir != filepath.Join(home, ".local", "state", "purrmit") {
		t.Fatalf("state_dir = %q", cfg.StateDir)
	}
	if cfg.Targets["prod"].Destination != "deploy@prod.example" || cfg.Targets["prod"].Port != 0 {
		t.Fatalf("target prod = %+v", cfg.Targets["prod"])
	}
	if cfg.Discord.SplitLongBlocks {
		t.Fatalf("default discord.split_long_blocks = true, want false")
	}
}

func TestDiscordSplitLongBlocksConfig(t *testing.T) {
	dir := t.TempDir()
	authPath := writeAuthKey(t, dir, 0o600)
	raw := strings.Replace(baseJSON(authPath), `"ssh_user": "agent",`, `"ssh_user": "agent", "discord": {"split_long_blocks": true},`, 1)
	cfg, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if !cfg.Discord.SplitLongBlocks {
		t.Fatalf("discord.split_long_blocks = false, want true")
	}
}

func TestDefaultListenPortIs22(t *testing.T) {
	dir := t.TempDir()
	authPath := writeAuthKey(t, dir, 0o600)
	raw := fmt.Sprintf(`{
  "tailscale": {
    "auth_key_file": %q,
    "allowed_tags": ["tag:muse-agent"]
  },
  "targets": {"local": {"type": "local"}}
}`, authPath)
	cfg, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.Tailscale.ListenPort != 22 {
		t.Fatalf("default listen_port = %d, want 22", cfg.Tailscale.ListenPort)
	}
	if !regexp.MustCompile(`^purrmit-[0-9a-f]{5}$`).MatchString(cfg.Tailscale.Hostname) {
		t.Fatalf("default hostname = %q, want purrmit-<5 hex>", cfg.Tailscale.Hostname)
	}
}

func TestXDGPathsAndTilde(t *testing.T) {
	home := t.TempDir()
	xdgConfig := t.TempDir()
	xdgState := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", xdgConfig)
	t.Setenv("XDG_STATE_HOME", xdgState)

	authPath := filepath.Join(xdgConfig, "purrmit", "tailscale-authkey")
	if err := os.MkdirAll(filepath.Dir(authPath), 0o700); err != nil {
		t.Fatal(err)
	}
	writeAuthKey(t, filepath.Dir(authPath), 0o600)

	cfg, err := Parse([]byte(baseJSON(authPath)))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Tailscale.AuthKeyFile != authPath {
		t.Fatalf("auth key path = %q", cfg.Tailscale.AuthKeyFile)
	}
	if cfg.AuthorizedKeysFile != filepath.Join(xdgConfig, "purrmit", "authorized_keys") {
		t.Fatalf("authorized_keys_file = %q", cfg.AuthorizedKeysFile)
	}
	if cfg.StateDir != filepath.Join(xdgState, "purrmit") {
		t.Fatalf("state_dir = %q", cfg.StateDir)
	}
	def, err := DefaultConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	if def != filepath.Join(xdgConfig, "purrmit", "config.json") {
		t.Fatalf("DefaultConfigPath = %q", def)
	}

	// Tilde expansion in path fields.
	raw := strings.Replace(baseJSON(authPath), `"ssh_user": "agent"`, `"ssh_user": "agent", "state_dir": "~/state/p"`, 1)
	cfg2, err := Parse([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if cfg2.StateDir != filepath.Join(home, "state", "p") {
		t.Fatalf("tilde state_dir = %q", cfg2.StateDir)
	}
}

func TestParseRejectsUnknownAndInvalid(t *testing.T) {
	dir := t.TempDir()
	authPath := writeAuthKey(t, dir, 0o600)
	valid := baseJSON(authPath)

	cases := []struct {
		name string
		body string
	}{
		{"unknown top", strings.Replace(valid, `"ssh_user": "agent",`, `"ssh_user": "agent", "extra": 1,`, 1)},
		{"unknown tailscale", strings.Replace(valid, `"listen_port": 22`, `"listen_port": 22, "x": 1`, 1)},
		{"unknown target", strings.Replace(valid, `"destination": "deploy@prod.example"`, `"destination": "deploy@prod.example", "x": 1`, 1)},
		{"multiple json", valid + `{}`},
		{"missing targets", `{"tailscale":{"auth_key_file":` + fmt.Sprintf("%q", authPath) + `,"allowed_tags":["tag:a"]}}`},
		{"empty allowed tags", strings.Replace(valid, `["tag:muse-agent"]`, `[]`, 1)},
		{"invalid listen port", strings.Replace(valid, `"listen_port": 22`, `"listen_port": 70000`, 1)},
		{"invalid target name", strings.Replace(valid, `"prod":`, `"-bad":`, 1)},
		{"local with destination", strings.Replace(valid, `"local": {"type": "local"}`, `"local": {"type": "local", "destination": "x"}`, 1)},
		{"ssh missing destination", strings.Replace(valid, `"prod": {"type": "ssh", "destination": "deploy@prod.example"}`, `"prod": {"type": "ssh"}`, 1)},
		{"ssh destination dash", strings.Replace(valid, `"deploy@prod.example"`, `"-oProxyCommand=x"`, 1)},
		{"ssh destination space", strings.Replace(valid, `"deploy@prod.example"`, `"deploy @prod"`, 1)},
		{"ssh bad port", strings.Replace(valid, `"destination": "deploy@prod.example"`, `"destination": "deploy@prod.example", "port": 0`, 1)},
		{"local relative cwd", strings.Replace(valid, `"local": {"type": "local"}`, `"local": {"type": "local", "cwd": "relative"}`, 1)},
		{"unknown type", strings.Replace(valid, `"local": {"type": "local"}`, `"local": {"type": "docker"}`, 1)},
		{"approval too small", strings.Replace(valid, `"ssh_user": "agent",`, `"ssh_user": "agent", "approval_timeout_sec": 30,`, 1)},
		{"approval too large", strings.Replace(valid, `"ssh_user": "agent",`, `"ssh_user": "agent", "approval_timeout_sec": 3601,`, 1)},
		{"default timeout > max", strings.Replace(valid, `"ssh_user": "agent",`, `"ssh_user": "agent", "default_exec_timeout_sec": 10, "max_exec_timeout_sec": 5,`, 1)},
		{"max connections zero", strings.Replace(valid, `"ssh_user": "agent",`, `"ssh_user": "agent", "max_connections": 0,`, 1)},
		{"max pending zero", strings.Replace(valid, `"ssh_user": "agent",`, `"ssh_user": "agent", "max_pending": 0,`, 1)},
		{"target port null", strings.Replace(valid, `"destination": "deploy@prod.example"`, `"destination": "deploy@prod.example", "port": null`, 1)},
		{"target port string", strings.Replace(valid, `"destination": "deploy@prod.example"`, `"destination": "deploy@prod.example", "port": "22"`, 1)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Parse([]byte(tc.body)); err == nil {
				t.Fatalf("expected error")
			}
		})
	}
}

func TestAuthKeyFileValidation(t *testing.T) {
	dir := t.TempDir()
	validPath := writeAuthKey(t, dir, 0o600)
	if _, err := Parse([]byte(baseJSON(validPath))); err != nil {
		t.Fatalf("valid 0600 rejected: %v", err)
	}
	if err := os.Chmod(validPath, 0o400); err != nil {
		t.Fatal(err)
	}
	if _, err := Parse([]byte(baseJSON(validPath))); err != nil {
		t.Fatalf("valid 0400 rejected: %v", err)
	}
	if err := os.Chmod(validPath, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Parse([]byte(baseJSON(validPath))); err == nil {
		t.Fatal("0644 auth key must be rejected")
	}
	missing := filepath.Join(dir, "missing")
	if _, err := Parse([]byte(baseJSON(missing))); err == nil {
		t.Fatal("missing auth key must be rejected")
	}
}

func TestValidateTargetCwdAndNotify(t *testing.T) {
	dir := t.TempDir()
	authPath := writeAuthKey(t, dir, 0o600)
	valid := baseJSON(authPath)
	withCwd := strings.Replace(valid, `"local": {"type": "local"}`, `"local": {"type": "local", "cwd": "/tmp"}`, 1)
	if _, err := Parse([]byte(withCwd)); err != nil {
		t.Fatalf("valid local cwd rejected: %v", err)
	}
	withNotify := strings.Replace(valid, `"ssh_user": "agent",`, `"ssh_user": "agent", "notify_command": ["notify-send", "purrmit", "hello"],`, 1)
	cfg, err := Parse([]byte(withNotify))
	if err != nil {
		t.Fatalf("valid notify command rejected: %v", err)
	}
	if len(cfg.NotifyCommand) != 3 {
		t.Fatalf("notify command = %v", cfg.NotifyCommand)
	}
	badNotify := strings.Replace(valid, `"ssh_user": "agent",`, `"ssh_user": "agent", "notify_command": ["notify\u0000send"],`, 1)
	if _, err := Parse([]byte(badNotify)); err == nil {
		t.Fatal("NUL in notify_command must be rejected")
	}
}
