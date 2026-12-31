//go:build !unix && !windows

package main

import (
	"errors"
	"os/exec"
)

// processTree cannot reach a command's descendants here: stopping kills the
// direct child only.
type processTree struct{ cmd *exec.Cmd }

func ownTree(cmd *exec.Cmd) (*processTree, error) { return &processTree{cmd}, nil }
func (t *processTree) adopt() error               { return nil }
func (t *processTree) stop() error                { return t.cmd.Process.Kill() }
func (t *processTree) release()                   {}

func (t *processTree) processes() (string, error) {
	return "", errors.New("not supported on this platform")
}
