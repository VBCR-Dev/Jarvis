//go:build !unix

package main

import "os/exec"

// ownProcessGroup does nothing here: exec's cancel kills the direct child, and
// may leave that child's own children running. The steps of a plan do not use
// it: see processTree, which on Windows is a job object.
func ownProcessGroup(*exec.Cmd) {}

// stopProcessGroup does nothing here, for the same reason.
func stopProcessGroup(*exec.Cmd) {}
