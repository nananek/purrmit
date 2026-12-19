package sshserver

import (
	"bytes"
	"fmt"
	"os"
	"strings"

	"golang.org/x/crypto/ssh"
)

type AuthorizedKey struct {
	Key     ssh.PublicKey
	Comment string
}

func LoadAuthorizedKeys(path string) ([]AuthorizedKey, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read authorized keys: %w", err)
	}
	lines := strings.Split(string(data), "\n")
	var keys []AuthorizedKey
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		pub, comment, _, _, err := ssh.ParseAuthorizedKey([]byte(trimmed))
		if err != nil {
			return nil, fmt.Errorf("authorized keys line %d: invalid key", i+1)
		}
		keys = append(keys, AuthorizedKey{Key: pub, Comment: comment})
	}
	if len(keys) == 0 {
		return nil, fmt.Errorf("authorized keys file contains no keys")
	}
	return keys, nil
}

func matchAuthorizedKey(keys []AuthorizedKey, key ssh.PublicKey) (AuthorizedKey, bool) {
	if key == nil {
		return AuthorizedKey{}, false
	}
	marshaled := key.Marshal()
	for _, k := range keys {
		if bytes.Equal(k.Key.Marshal(), marshaled) {
			return k, true
		}
	}
	return AuthorizedKey{}, false
}
