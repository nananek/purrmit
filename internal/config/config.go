package config

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"
)

const (
	DefaultHostnamePrefix     = "purrmit"
	DefaultHostnameHexDigits  = 5
	DefaultListenPort         = 22
	DefaultSSHUser            = "agent"
	DefaultApprovalTimeoutSec = 600
	DefaultExecTimeoutSec     = 300
	DefaultMaxExecTimeoutSec  = 3600
	DefaultMaxConnections     = 16
	DefaultMaxPending         = 32
	MinApprovalTimeoutSec     = 60
	MaxApprovalTimeoutSec     = 3600
	DefaultDiscordBaseURL     = "https://discord.com/api/v10"
)

type Config struct {
	Tailscale             TailscaleConfig   `json:"tailscale"`
	SSHUser               string            `json:"ssh_user"`
	AuthorizedKeysFile    string            `json:"authorized_keys_file"`
	StateDir              string            `json:"state_dir"`
	ApprovalTimeoutSec    int               `json:"approval_timeout_sec"`
	DefaultExecTimeoutSec int               `json:"default_exec_timeout_sec"`
	MaxExecTimeoutSec     int               `json:"max_exec_timeout_sec"`
	MaxConnections        int               `json:"max_connections"`
	MaxPending            int               `json:"max_pending"`
	NotifyCommand         []string          `json:"notify_command"`
	Discord               DiscordConfig     `json:"discord"`
	Targets               map[string]Target `json:"targets"`
}

// DiscordConfig configures optional approval notifications on Discord or a
// Discord-compatible service. BaseURL is the REST API base URL including the
// version segment (for example https://discord.com/api/v10). Leaving either
// TokenFile or ChannelID empty disables the integration.
type DiscordConfig struct {
	BaseURL         string `json:"base_url"`
	TokenFile       string `json:"token_file"`
	ChannelID       string `json:"channel_id"`
	SplitLongBlocks bool   `json:"split_long_blocks"`
}

// Enabled reports whether the Discord integration is configured.
func (d DiscordConfig) Enabled() bool {
	return d.TokenFile != "" || d.ChannelID != ""
}

type TailscaleConfig struct {
	Hostname    string   `json:"hostname"`
	AuthKeyFile string   `json:"auth_key_file"`
	Tags        []string `json:"tags"`
	AllowedTags []string `json:"allowed_tags"`
	ListenPort  int      `json:"listen_port"`
}

type Target struct {
	Type        string `json:"type"`
	Destination string `json:"destination,omitempty"`
	Port        int    `json:"port,omitempty"`
	Cwd         string `json:"cwd,omitempty"`

	destinationSet bool
	portSet        bool
	cwdSet         bool
}

func (t *Target) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&raw); err != nil {
		return err
	}
	if raw == nil {
		return fmt.Errorf("target must be an object")
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); err != io.EOF {
		return fmt.Errorf("target must contain exactly one JSON value")
	}
	allowed := map[string]bool{"type": true, "destination": true, "port": true, "cwd": true}
	for k := range raw {
		if !allowed[k] {
			return fmt.Errorf("json: unknown field %q", k)
		}
	}
	var out Target
	typ, ok := raw["type"]
	if !ok {
		return fmt.Errorf("target type is required")
	}
	if err := decodeStrictString(typ, &out.Type); err != nil {
		return fmt.Errorf("target type: %w", err)
	}
	if v, ok := raw["destination"]; ok {
		out.destinationSet = true
		if err := decodeStrictString(v, &out.Destination); err != nil {
			return fmt.Errorf("target destination: %w", err)
		}
	}
	if v, ok := raw["port"]; ok {
		out.portSet = true
		if bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
			return fmt.Errorf("target port must be an integer")
		}
		var p int
		if err := json.Unmarshal(v, &p); err != nil {
			return fmt.Errorf("target port must be an integer")
		}
		out.Port = p
	}
	if v, ok := raw["cwd"]; ok {
		out.cwdSet = true
		if err := decodeStrictString(v, &out.Cwd); err != nil {
			return fmt.Errorf("target cwd: %w", err)
		}
	}
	*t = out
	return nil
}

func decodeStrictString(raw json.RawMessage, dst *string) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return fmt.Errorf("must be a string")
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return fmt.Errorf("must be a string")
	}
	*dst = s
	return nil
}

// ConfigDir returns $XDG_CONFIG_HOME/purrmit, or ~/.config/purrmit when unset/empty.
func ConfigDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return configDirFor(os.Getenv("XDG_CONFIG_HOME"), home), nil
}

func configDirFor(xdgConfigHome, home string) string {
	if xdgConfigHome == "" {
		return filepath.Join(home, ".config", "purrmit")
	}
	return filepath.Join(xdgConfigHome, "purrmit")
}

// DefaultConfigPath returns the default config file path.
func DefaultConfigPath() (string, error) {
	dir, err := ConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "config.json"), nil
}

// DefaultStateDir returns $XDG_STATE_HOME/purrmit, or ~/.local/state/purrmit.
func DefaultStateDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	if xdg := os.Getenv("XDG_STATE_HOME"); xdg != "" {
		return filepath.Join(xdg, "purrmit"), nil
	}
	return filepath.Join(home, ".local", "state", "purrmit"), nil
}

func defaultAuthKeyPath(home, xdgConfig string) string {
	return filepath.Join(configDirFor(xdgConfig, home), "tailscale-authkey")
}

func defaultAuthorizedKeysPath(home, xdgConfig string) string {
	return filepath.Join(configDirFor(xdgConfig, home), "authorized_keys")
}

func defaults(home string) *Config {
	xdgConfig := os.Getenv("XDG_CONFIG_HOME")
	stateDir := filepath.Join(home, ".local", "state", "purrmit")
	if xdgState := os.Getenv("XDG_STATE_HOME"); xdgState != "" {
		stateDir = filepath.Join(xdgState, "purrmit")
	}
	return &Config{
		Tailscale: TailscaleConfig{
			AuthKeyFile: defaultAuthKeyPath(home, xdgConfig),
			Tags:        []string{},
			ListenPort:  DefaultListenPort,
		},
		SSHUser:               DefaultSSHUser,
		AuthorizedKeysFile:    defaultAuthorizedKeysPath(home, xdgConfig),
		StateDir:              stateDir,
		ApprovalTimeoutSec:    DefaultApprovalTimeoutSec,
		DefaultExecTimeoutSec: DefaultExecTimeoutSec,
		MaxExecTimeoutSec:     DefaultMaxExecTimeoutSec,
		MaxConnections:        DefaultMaxConnections,
		MaxPending:            DefaultMaxPending,
		Discord: DiscordConfig{
			BaseURL: DefaultDiscordBaseURL,
		},
	}
}

// Load reads and validates the config file at path.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	cfg, err := Parse(data)
	if err != nil {
		return nil, err
	}
	return cfg, nil
}

// Parse parses strict JSON config data, applies defaults, and validates it.
func Parse(data []byte) (*Config, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("resolve home directory: %w", err)
	}
	cfg := defaults(home)
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(cfg); err != nil {
		return nil, fmt.Errorf("invalid config: %w", err)
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("invalid config: must contain exactly one JSON value")
	}
	if cfg.Tailscale.Hostname == "" {
		hostname, err := randomHostname()
		if err != nil {
			return nil, fmt.Errorf("generate hostname: %w", err)
		}
		cfg.Tailscale.Hostname = hostname
	}
	cfg.expandPaths(home)
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (c *Config) expandPaths(home string) {
	c.Tailscale.AuthKeyFile = expandHome(c.Tailscale.AuthKeyFile, home)
	c.AuthorizedKeysFile = expandHome(c.AuthorizedKeysFile, home)
	c.StateDir = expandHome(c.StateDir, home)
	c.Discord.TokenFile = expandHome(c.Discord.TokenFile, home)
	for name, t := range c.Targets {
		t.Cwd = expandHome(t.Cwd, home)
		c.Targets[name] = t
	}
}

func expandHome(p, home string) string {
	if p == "~" {
		return home
	}
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(home, p[2:])
	}
	return p
}

func randomHostname() (string, error) {
	var buf [DefaultHostnameHexDigits]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	const digits = "0123456789abcdef"
	out := make([]byte, len(buf))
	for i, b := range buf {
		out[i] = digits[b&0x0f]
	}
	return DefaultHostnamePrefix + "-" + string(out), nil
}

// Validate checks the configuration invariants including the auth key file metadata.
func (c *Config) Validate() error {
	ts := &c.Tailscale
	if ts.Hostname == "" || !utf8.ValidString(ts.Hostname) || strings.ContainsAny(ts.Hostname, " \t\r\n") {
		return fmt.Errorf("tailscale.hostname must be a non-empty name")
	}
	if ts.AuthKeyFile == "" {
		return fmt.Errorf("tailscale.auth_key_file must not be empty")
	}
	if ts.ListenPort < 1 || ts.ListenPort > 65535 {
		return fmt.Errorf("tailscale.listen_port must be 1 to 65535")
	}
	for _, tag := range ts.Tags {
		if tag == "" || strings.ContainsAny(tag, " \t\r\n") {
			return fmt.Errorf("tailscale.tags must contain non-empty tag names")
		}
	}
	if len(ts.AllowedTags) == 0 {
		return fmt.Errorf("tailscale.allowed_tags must contain at least one tag")
	}
	for _, tag := range ts.AllowedTags {
		if tag == "" || strings.ContainsAny(tag, " \t\r\n") {
			return fmt.Errorf("tailscale.allowed_tags must contain non-empty tag names")
		}
	}

	if c.SSHUser == "" || strings.ContainsAny(c.SSHUser, " \t\r\n") {
		return fmt.Errorf("ssh_user must be a non-empty name without whitespace")
	}
	if c.AuthorizedKeysFile == "" {
		return fmt.Errorf("authorized_keys_file must not be empty")
	}
	if c.StateDir == "" {
		return fmt.Errorf("state_dir must not be empty")
	}
	if c.ApprovalTimeoutSec < MinApprovalTimeoutSec || c.ApprovalTimeoutSec > MaxApprovalTimeoutSec {
		return fmt.Errorf("approval_timeout_sec must be %d to %d", MinApprovalTimeoutSec, MaxApprovalTimeoutSec)
	}
	if c.MaxExecTimeoutSec < 1 {
		return fmt.Errorf("max_exec_timeout_sec must be positive")
	}
	if c.DefaultExecTimeoutSec < 1 || c.DefaultExecTimeoutSec > c.MaxExecTimeoutSec {
		return fmt.Errorf("default_exec_timeout_sec must be positive and at most max_exec_timeout_sec")
	}
	if c.MaxConnections < 1 {
		return fmt.Errorf("max_connections must be positive")
	}
	if c.MaxPending < 1 {
		return fmt.Errorf("max_pending must be positive")
	}
	if len(c.NotifyCommand) > 0 {
		if c.NotifyCommand[0] == "" {
			return fmt.Errorf("notify_command must not start with an empty argument")
		}
		for _, arg := range c.NotifyCommand {
			if strings.IndexByte(arg, 0) >= 0 {
				return fmt.Errorf("notify_command must not contain NUL")
			}
		}
	}
	if err := validateDiscord(c.Discord); err != nil {
		return err
	}
	if len(c.Targets) < 1 {
		return fmt.Errorf("targets must contain at least one target")
	}
	for name, t := range c.Targets {
		if !validTargetName(name) {
			return fmt.Errorf("invalid target name: %q", name)
		}
		if err := validateTarget(name, t); err != nil {
			return err
		}
	}

	if err := validateAuthKeyFile(ts.AuthKeyFile); err != nil {
		return err
	}
	return nil
}

func validTargetName(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		if i == 0 {
			if !((r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')) {
				return false
			}
			continue
		}
		if !((r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

func validateTarget(name string, t Target) error {
	validateCwd := func(cwd string) error {
		if len(cwd) > 4096 {
			return fmt.Errorf("target %q cwd is too long", name)
		}
		if cwd == "" || cwd[0] != '/' {
			return fmt.Errorf("target %q cwd must be an absolute path", name)
		}
		if !utf8.ValidString(cwd) {
			return fmt.Errorf("target %q cwd is not valid UTF-8", name)
		}
		for _, r := range cwd {
			if r == 0 || unicode.IsControl(r) {
				return fmt.Errorf("target %q cwd contains control characters", name)
			}
		}
		return nil
	}

	switch t.Type {
	case "local":
		if t.destinationSet || t.Destination != "" {
			return fmt.Errorf("target %q: destination is only valid for ssh targets", name)
		}
		if t.portSet || t.Port != 0 {
			return fmt.Errorf("target %q: port is only valid for ssh targets", name)
		}
		if t.cwdSet || t.Cwd != "" {
			if err := validateCwd(t.Cwd); err != nil {
				return err
			}
		}
	case "ssh":
		if t.Destination == "" {
			return fmt.Errorf("target %q: destination is required", name)
		}
		if strings.HasPrefix(t.Destination, "-") {
			return fmt.Errorf("target %q: destination must not start with '-'", name)
		}
		if !utf8.ValidString(t.Destination) {
			return fmt.Errorf("target %q: destination is not valid UTF-8", name)
		}
		for _, r := range t.Destination {
			if r == 0 || unicode.IsControl(r) || unicode.IsSpace(r) {
				return fmt.Errorf("target %q: destination contains invalid characters", name)
			}
		}
		if t.destinationSet && t.Destination == "" {
			return fmt.Errorf("target %q: destination is required", name)
		}
		if t.portSet {
			if t.Port < 1 || t.Port > 65535 {
				return fmt.Errorf("target %q: port must be 1 to 65535", name)
			}
		} else if t.Port != 0 && (t.Port < 1 || t.Port > 65535) {
			return fmt.Errorf("target %q: port must be 1 to 65535", name)
		}
		if t.cwdSet || t.Cwd != "" {
			if err := validateCwd(t.Cwd); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("target %q: unknown type %q", name, t.Type)
	}
	return nil
}

func validateDiscord(d DiscordConfig) error {
	if d.BaseURL == "" {
		return fmt.Errorf("discord.base_url must not be empty")
	}
	u, err := url.Parse(d.BaseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("discord.base_url must be an http(s) URL without query or fragment")
	}
	if d.TokenFile == "" && d.ChannelID == "" {
		return nil
	}
	if d.TokenFile == "" || d.ChannelID == "" {
		return fmt.Errorf("discord.token_file and discord.channel_id must both be set")
	}
	if len(d.ChannelID) > 128 || strings.ContainsAny(d.ChannelID, " \t\r\n") || !utf8.ValidString(d.ChannelID) {
		return fmt.Errorf("discord.channel_id must be a non-empty ID without whitespace")
	}
	info, err := os.Stat(d.TokenFile)
	if err != nil {
		return fmt.Errorf("discord.token_file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("discord.token_file must be a regular file")
	}
	perm := info.Mode().Perm()
	if perm != 0o600 && perm != 0o400 {
		return fmt.Errorf("discord.token_file must have mode 0600 or 0400")
	}
	if err := checkOwner(info); err != nil {
		return fmt.Errorf("discord.token_file: %w", err)
	}
	return nil
}

func validateAuthKeyFile(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("tailscale.auth_key_file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("tailscale.auth_key_file must be a regular file")
	}
	perm := info.Mode().Perm()
	if perm != 0o600 && perm != 0o400 {
		return fmt.Errorf("tailscale.auth_key_file must have mode 0600 or 0400")
	}
	if err := checkOwner(info); err != nil {
		return fmt.Errorf("tailscale.auth_key_file: %w", err)
	}
	return nil
}

func checkOwner(info os.FileInfo) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("cannot determine file owner")
	}
	if int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("file must be owned by the current user")
	}
	return nil
}

// ParseTargetPort is a small helper for callers that need a target port display.
func (t Target) PortString() string {
	if t.Port == 0 {
		return ""
	}
	return strconv.Itoa(t.Port)
}
