package console

import (
	"context"
	"io"
	"os/exec"
	"time"
)

// RunNotify runs the configured notification command directly (no shell) with
// a 5 second timeout. The command, explanation, and request text are not passed.
func RunNotify(args []string) error {
	if len(args) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Stdin = nil
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	cmd.WaitDelay = time.Second
	return cmd.Run()
}
