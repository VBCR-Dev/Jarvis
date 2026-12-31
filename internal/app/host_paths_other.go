//go:build !windows

package app

import "path/filepath"

// wildcards are the characters with which a program finds names itself. No shell
// stands between a step and its program, so here none are.
const wildcards = ""

// readings is what a program started in dir may open when it is given path.
func readings(dir, path string) []hostPath {
	if filepath.IsAbs(path) {
		dir = "/"
	}
	return []hostPath{{start: dir, below: path}}
}

// hostPaths is readings as text.
func hostPaths(dir, path string) []string { return []string{readings(dir, path)[0].named()} }

func parentFolder(path string, _ bool) string { return filepath.Dir(path) }

func childPath(dir, seg string) string { return filepath.Join(dir, seg) }

// shellOnly reports a path that only the Unix tools of Windows know.
func shellOnly(string) (refused, ok bool) { return false, false }

// argumentWords is what the program's own startup may turn arg into.
func argumentWords(arg string) []string { return []string{arg} }

// platformArgumentPaths is what argumentPaths has to add on this platform.
func platformArgumentPaths(string) []string { return nil }

// restOfURL reports the "//host/x" of a URL, which would read as a share.
func restOfURL(string, string) bool { return false }

// nativeSegment is the file name the system reads in one part of a path.
func nativeSegment(seg string) string { return seg }

// plainSegment is nativeSegment for a part that can also be "." or "..".
func plainSegment(seg string) string { return seg }

// onForeignShare reports a path on a file server, where nothing tells which
// local folder it is.
func onForeignShare(string, []string) bool { return false }
