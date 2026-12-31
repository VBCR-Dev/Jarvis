//go:build !windows

package app

import "path/filepath"

// hostPaths is what a program started in dir may open when it is given path.
func hostPaths(dir, path string) []string {
	if !filepath.IsAbs(path) {
		path = filepath.Join(dir, path)
	}
	return []string{path}
}

// platformArgumentPaths is what argumentPaths has to add on this platform.
func platformArgumentPaths(string) []string { return nil }

// restOfURL reports the "//host/x" of a URL, which would read as a share.
func restOfURL(string, string) bool { return false }

// nativeSegment is the file name the system reads in one part of a path.
func nativeSegment(seg string) string { return seg }

// onForeignShare reports a path on a file server, where nothing tells which
// local folder it is.
func onForeignShare(string, []string) bool { return false }
