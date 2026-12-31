//go:build !windows

package realpath

import "path/filepath"

// Resolve is path with its links followed. The path has to exist.
func Resolve(path string) (string, error) { return filepath.EvalSymlinks(path) }
