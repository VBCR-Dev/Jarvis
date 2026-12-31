//go:build unix

package main

import (
	"context"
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
// from closes.
func ignoreDetachedSignals() func() {
	signal.Ignore(syscall.SIGHUP, syscall.SIGPIPE)
	return func() { signal.Reset(syscall.SIGHUP, syscall.SIGPIPE) }
}

// detachDaemonCmd gives the daemon a session of its own: neither an interrupt in
// the terminal nor its closing reaches it.
func detachDaemonCmd(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}
