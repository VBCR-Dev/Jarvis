//go:build unix

package main

import (
	"context"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
)

// untilTerminated ends ctx on SIGTERM as well, so a service manager's stop goes
// through the same cleanup as an interrupt.
func untilTerminated(ctx context.Context) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(ctx, syscall.SIGTERM)
}

// ignoreDetachedSignals keeps a daemon alive when the terminal it was started
// from closes. The signals are caught, not ignored: a program the daemon starts
// would inherit an ignored signal.
func ignoreDetachedSignals() func() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGHUP, syscall.SIGPIPE)
	return func() { signal.Stop(ch) }
}

// detachDaemonCmd gives the daemon a session of its own: neither an interrupt in
// the terminal nor its closing reaches it.
func detachDaemonCmd(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}
