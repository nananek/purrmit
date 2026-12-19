package executor

import (
	"fmt"
	"os"
	"strings"

	"github.com/nananek/purrmit/internal/config"
)

// ResolveLocalCwd returns the working directory for a local command.
func ResolveLocalCwd(target config.Target, requestCwd string) (string, error) {
	if requestCwd != "" {
		return requestCwd, nil
	}
	if target.Cwd != "" {
		return target.Cwd, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return home, nil
}

// ResolveSSHCwd returns the working directory to cd into before a remote
// command. It returns "" when no cwd was specified.
func ResolveSSHCwd(target config.Target, requestCwd string) string {
	if requestCwd != "" {
		return requestCwd
	}
	return target.Cwd
}

// QuoteSingle quotes s for a POSIX shell using single quotes.
func QuoteSingle(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// RemoteCommand assembles the remote shell command, including cd when cwd is set.
func RemoteCommand(command, cwd string) string {
	if cwd == "" {
		return command
	}
	return "cd -- " + QuoteSingle(cwd) + " && " + command
}

// SSHArgs builds the argument array for the system ssh client.
func SSHArgs(target config.Target, remoteCommand string) []string {
	args := []string{
		"-T",
		"-o", "BatchMode=yes",
		"-o", "ForwardAgent=no",
		"-o", "ForwardX11=no",
		"-o", "ClearAllForwardings=yes",
		"-o", "ConnectTimeout=10",
	}
	if target.Port != 0 {
		args = append(args, "-p", fmt.Sprint(target.Port))
	}
	args = append(args, target.Destination, remoteCommand)
	return args
}
