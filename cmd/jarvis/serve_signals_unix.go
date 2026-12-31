//go:build unix

package main

import (
	"os"
	"os/exec"
	"os/signal"
	"syscall"
)

func ignoreDetachedSignals() func() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGHUP, syscall.SIGPIPE)
	return func() { signal.Stop(ch) }
}

func detachDaemonCmd(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}
