package tailnet

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/tailcfg"
)

type fakeWhoIs struct {
	resp *apitype.WhoIsResponse
	err  error
	addr string
}

func (f *fakeWhoIs) WhoIs(_ context.Context, addr string) (*apitype.WhoIsResponse, error) {
	f.addr = addr
	return f.resp, f.err
}

func TestTagsAllowedAndVerifyPeer(t *testing.T) {
	allowed := []string{"tag:muse-agent", "tag:other"}
	if !TagsAllowed([]string{"tag:x", "tag:muse-agent"}, allowed) {
		t.Fatal("expected matching tag")
	}
	if TagsAllowed([]string{"tag:x"}, allowed) {
		t.Fatal("expected no matching tag")
	}
	if TagsAllowed(nil, allowed) {
		t.Fatal("tagless node must be rejected")
	}
	if TagsAllowed([]string{"tag:muse-agent"}, nil) {
		t.Fatal("empty allow list must reject")
	}
	if err := VerifyPeer(PeerInfo{NodeName: "muse", Tags: []string{"tag:muse-agent"}}, allowed); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := VerifyPeer(PeerInfo{NodeName: "muse"}, allowed); err == nil {
		t.Fatal("tagless peer must fail")
	}
	if err := VerifyPeer(PeerInfo{Tags: []string{"tag:muse-agent"}}, allowed); err == nil {
		t.Fatal("empty node name must fail")
	}
}

func TestWhoIsVerifier(t *testing.T) {
	addr := &net.TCPAddr{IP: net.ParseIP("100.64.0.2"), Port: 5555}
	client := &fakeWhoIs{resp: &apitype.WhoIsResponse{
		Node: &tailcfg.Node{Name: "muse.example.ts.net.", Tags: []string{"tag:muse-agent"}},
	}}
	v := &WhoIsVerifier{Client: client, AllowedTags: []string{"tag:muse-agent"}}
	info, err := v.Verify(context.Background(), addr)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if info.NodeName != "muse.example.ts.net" {
		t.Fatalf("node name = %q", info.NodeName)
	}
	if info.IP != "100.64.0.2" {
		t.Fatalf("ip = %q", info.IP)
	}
	if client.addr != "100.64.0.2:5555" {
		t.Fatalf("whois addr = %q", client.addr)
	}
	if len(info.Tags) != 1 || info.Tags[0] != "tag:muse-agent" {
		t.Fatalf("tags = %v", info.Tags)
	}

	// Disallowed tag.
	client.resp.Node.Tags = []string{"tag:unknown"}
	if _, err := v.Verify(context.Background(), addr); err == nil {
		t.Fatal("disallowed tag must fail")
	}
	// No tags.
	client.resp.Node.Tags = nil
	if _, err := v.Verify(context.Background(), addr); err == nil {
		t.Fatal("tagless node must fail")
	}
	// WhoIs error.
	client.err = errors.New("whois failed")
	client.resp = &apitype.WhoIsResponse{Node: &tailcfg.Node{Name: "x", Tags: []string{"tag:muse-agent"}}}
	if _, err := v.Verify(context.Background(), addr); err == nil {
		t.Fatal("whois error must fail closed")
	}
	// Nil node.
	client.err = nil
	client.resp = &apitype.WhoIsResponse{}
	if _, err := v.Verify(context.Background(), addr); err == nil {
		t.Fatal("nil node must fail")
	}
	// Nil client / nil addr.
	if _, err := (&WhoIsVerifier{}).Verify(context.Background(), addr); err == nil {
		t.Fatal("nil client must fail")
	}
	if _, err := v.Verify(context.Background(), nil); err == nil {
		t.Fatal("nil addr must fail")
	}
}

func TestReadAuthKey(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "tailscale-authkey")
	secret := "tskey-auth-abcdef123456"
	if err := os.WriteFile(path, []byte(secret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ReadAuthKey(path)
	if err != nil {
		t.Fatalf("ReadAuthKey: %v", err)
	}
	if got != secret {
		t.Fatalf("key mismatch")
	}
	if err := os.Chmod(path, 0o400); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadAuthKey(path); err != nil || got != secret {
		t.Fatalf("0400 key rejected: %v", err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadAuthKey(path); err == nil {
		t.Fatal("0644 key must be rejected")
	} else if strings.Contains(err.Error(), secret) {
		t.Fatal("error leaked auth key")
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"empty":      "",
		"two lines":  "tskey-auth-a\ntskey-auth-b\n",
		"bad prefix": "not-a-key\n",
		"spaces":     "tskey-auth-a b\n",
	} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadAuthKey(path); err == nil {
			t.Fatalf("%s should be rejected", name)
		}
	}
	if _, err := ReadAuthKey(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("missing file must be rejected")
	}
}

func TestTempStateDirAndCleanup(t *testing.T) {
	runtimeDir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	dir, err := newTempStateDir()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(dir, filepath.Join(runtimeDir, "purrmit", "tsnet-")) {
		t.Fatalf("unexpected dir = %q", dir)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("mode = %o, want 700", info.Mode().Perm())
	}
	if err := os.WriteFile(filepath.Join(dir, "state"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := &Server{dir: dir}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("state dir still exists after Close: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestNewTempStateDirFallback(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "")
	dir, err := newTempStateDir()
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("mode = %o, want 700", info.Mode().Perm())
	}
}
