//go:build !unix

package main

import "os/exec"

func ignoreDetachedSignals() func() { return func() {} }

func detachDaemonCmd(_ *exec.Cmd) {}
