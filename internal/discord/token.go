package discord

import (
	"fmt"
	"os"
	"strings"
	"syscall"
)

// ReadBotToken reads a bot token from a private file. The file must be owned
// by the current user and have mode 0600 or 0400. Errors never include the
// token value.
func ReadBotToken(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("read discord token: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("discord token file must be a regular file")
	}
	perm := info.Mode().Perm()
	if perm != 0o600 && perm != 0o400 {
		return "", fmt.Errorf("discord token file must have mode 0600 or 0400")
	}
	if err := checkTokenOwner(info); err != nil {
		return "", err
	}
	if info.Size() > 4096 {
		return "", fmt.Errorf("discord token file is too large")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read discord token: %w", err)
	}
	raw := strings.TrimSuffix(string(data), "\n")
	raw = strings.TrimSuffix(raw, "\r")
	if raw == "" {
		return "", fmt.Errorf("discord token file must contain one non-empty token")
	}
	if strings.ContainsAny(raw, " \t\r\n") {
		return "", fmt.Errorf("discord token file must contain exactly one token on one line")
	}
	for _, r := range raw {
		if r < 0x21 || r > 0x7e {
			return "", fmt.Errorf("discord token file contains invalid characters")
		}
	}
	return raw, nil
}

func checkTokenOwner(info os.FileInfo) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("cannot determine discord token file owner")
	}
	if int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("discord token file must be owned by the current user")
	}
	return nil
}
