package tailnet

import (
	"context"
	"fmt"
	"net"
	"os"
	"strings"
	"syscall"

	"tailscale.com/client/tailscale/apitype"
)

// Define interface alias so tests can use a fake without depending on tsnet.
type WhoIsClient interface {
	WhoIs(ctx context.Context, remoteAddr string) (*apitype.WhoIsResponse, error)
}

type PeerInfo struct {
	NodeName string
	Tags     []string
	IP       string
}

type Verifier interface {
	Verify(ctx context.Context, addr net.Addr) (PeerInfo, error)
}

func TagsAllowed(tags, allowed []string) bool {
	if len(tags) == 0 || len(allowed) == 0 {
		return false
	}
	set := make(map[string]struct{}, len(allowed))
	for _, t := range allowed {
		set[t] = struct{}{}
	}
	for _, t := range tags {
		if _, ok := set[t]; ok {
			return true
		}
	}
	return false
}

// VerifyPeer checks that the peer has at least one allowed node tag.
func VerifyPeer(info PeerInfo, allowed []string) error {
	if info.NodeName == "" {
		return fmt.Errorf("peer node name is empty")
	}
	if !TagsAllowed(info.Tags, allowed) {
		return fmt.Errorf("peer tags are not allowed")
	}
	return nil
}

type WhoIsVerifier struct {
	Client      WhoIsClient
	AllowedTags []string
}

func (v *WhoIsVerifier) Verify(ctx context.Context, addr net.Addr) (PeerInfo, error) {
	if v.Client == nil {
		return PeerInfo{}, fmt.Errorf("whois client is not configured")
	}
	if addr == nil {
		return PeerInfo{}, fmt.Errorf("remote address is missing")
	}
	ip := addr.String()
	if host, _, err := net.SplitHostPort(addr.String()); err == nil {
		ip = host
	}
	resp, err := v.Client.WhoIs(ctx, addr.String())
	if err != nil {
		return PeerInfo{}, fmt.Errorf("whois: %w", err)
	}
	if resp == nil || resp.Node == nil {
		return PeerInfo{}, fmt.Errorf("whois returned no node")
	}
	info := PeerInfo{
		NodeName: strings.TrimSuffix(resp.Node.Name, "."),
		Tags:     append([]string(nil), resp.Node.Tags...),
		IP:       ip,
	}
	if err := VerifyPeer(info, v.AllowedTags); err != nil {
		return PeerInfo{}, err
	}
	return info, nil
}

// ReadAuthKey reads and validates the auth key file without exposing its value in errors.
func ReadAuthKey(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("read auth key: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("auth key file must be a regular file")
	}
	perm := info.Mode().Perm()
	if perm != 0o600 && perm != 0o400 {
		return "", fmt.Errorf("auth key file must have mode 0600 or 0400")
	}
	if err := checkOwner(info); err != nil {
		return "", err
	}
	if info.Size() > 4096 {
		return "", fmt.Errorf("auth key file is too large")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read auth key: %w", err)
	}
	raw := string(data)
	raw = strings.TrimSuffix(raw, "\n")
	raw = strings.TrimSuffix(raw, "\r")
	if raw == "" || strings.ContainsAny(raw, "\r\n\t ") {
		return "", fmt.Errorf("auth key file must contain exactly one key on one line")
	}
	if !strings.HasPrefix(raw, "tskey-auth-") {
		return "", fmt.Errorf("auth key file does not contain a valid auth key")
	}
	return raw, nil
}

func checkOwner(info os.FileInfo) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("cannot determine auth key file owner")
	}
	if int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("auth key file must be owned by the current user")
	}
	return nil
}
