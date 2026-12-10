package jitbugs

import (
	"context"
	"os"
	"os/exec"
	"time"
)

// childLimit bounds a reproducer's child process. The children run one
// program each (jitdiff's own limit interrupts it after 10 s by default)
// or one bounded loop, so a child still alive after this is stuck: a
// region that never leaves, a collection that never ends.
const childLimit = 10 * time.Minute

// childCommand is exec.Command(os.Args[0], args...) bounded by childLimit:
// the child gets SIGQUIT at the limit (Go prints every goroutine, so the
// output says where it was stuck) and SIGKILL a minute later. Without it,
// a child whose parent died (go test's own -timeout panic, a killed
// script) runs on as an orphan, its parent and its working directory
// gone.
func childCommand(args ...string) (*exec.Cmd, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.Background(), childLimit)
	cmd := exec.CommandContext(ctx, os.Args[0], args...)
	cmd.Cancel = func() error { return cmd.Process.Signal(quitSignal) }
	cmd.WaitDelay = time.Minute
	return cmd, cancel
}
