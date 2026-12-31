//go:build !unix

package main

import (
	"context"
	"os/exec"
)

func untilTerminated(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithCancel(ctx)
}

func ignoreDetachedSignals() func() { return func() {} }

func detachDaemonCmd(*exec.Cmd) {}
