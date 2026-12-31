//go:build !unix

package voice

import "os/exec"

func ownWorkerGroup(*exec.Cmd) {}

// killWorkerGroup reaches only the direct child here.
func killWorkerGroup(cmd *exec.Cmd) error { return cmd.Process.Kill() }
