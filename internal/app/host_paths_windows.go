//go:build windows

package app

import (
	"path/filepath"
	"slices"
	"strings"
)

// hostPaths is what a program started in dir may open when it is given path. On
// Windows that is more than one place:
//
//   - "/" and "\x" are on the drive of dir, though filepath.IsAbs denies them;
//   - "D:x" is in a folder of D: that only the program's environment knows, so
//     the whole drive stands for it;
//   - "/c/x" and "/cygdrive/c/x" are C:\x to the tools that Git for Windows
//     brings;
//   - "x*" is every name the program finds, since no shell expands it first;
//   - "\\?\C:\x" is C:\x.
//
// A device path that names no drive has no folder to compare. It comes back as
// it is, and onForeignShare refuses it.
func hostPaths(dir, path string) []string {
	path = filepath.FromSlash(path)
	for _, prefix := range []string{`\\?\`, `\\.\`, `\??\`} {
		rest, ok := strings.CutPrefix(path, prefix)
		if !ok {
			continue
		}
		if len(rest) >= 4 && strings.EqualFold(rest[:4], `UNC\`) {
			path = `\\` + rest[4:]
		} else if _, ok := driveOf(rest); ok {
			path = rest
			if len(rest) == 2 || rest[2] != '\\' {
				path = rest[:2] + `\` // the volume itself
			}
		} else {
			return []string{path}
		}
		break
	}
	dirDrive, _ := driveOf(dir)
	var out []string
	switch drive, ok := driveOf(path); {
	case ok && len(path) > 2 && path[2] == '\\':
		out = []string{path}
	case ok && strings.EqualFold(drive, dirDrive):
		out = []string{filepath.Join(dir, path[2:])}
	case ok:
		out = []string{drive + `\`, drive + `\` + path[2:]}
	case strings.HasPrefix(path, `\\`) && len(path) > 2:
		out = []string{path}
	case strings.HasPrefix(path, `\`):
		out = []string{filepath.VolumeName(dir) + `\` + strings.TrimLeft(path, `\`)}
		rest := strings.TrimLeft(path, `\`)
		for _, mount := range []string{"", `cygdrive\`, `proc\cygdrive\`, `mnt\`} {
			if len(rest) <= len(mount) || !strings.EqualFold(rest[:len(mount)], mount) {
				continue
			}
			letter, below, _ := strings.Cut(rest[len(mount):], `\`)
			if drive, ok := driveOf(letter + ":"); ok && len(letter) == 1 {
				out = append(out, drive+`\`+below)
			}
		}
	default:
		out = []string{filepath.Join(dir, path)}
	}
	for i, p := range out {
		out[i] = beforeWildcard(p)
	}
	return out
}

// driveOf is the "C:" that path starts with.
func driveOf(path string) (string, bool) {
	if len(path) < 2 || path[1] != ':' || (path[0]|0x20) < 'a' || (path[0]|0x20) > 'z' {
		return "", false
	}
	return path[:2], true
}

// beforeWildcard is the folder in which a program looks for a name with a
// wildcard, or path when it has none.
func beforeWildcard(path string) string {
	i := strings.IndexAny(path, "*?[")
	if i < 0 {
		return path
	}
	return path[:strings.LastIndex(path[:i], `\`)+1]
}

// platformArgumentPaths adds the path of an option that Windows programs write
// with a colon ("/s:C:\x"), one that starts at a backslash, and a drive path
// right behind an option's letters ("-rfC:\x").
func platformArgumentPaths(arg string) []string {
	var out []string
	if before, value, ok := strings.Cut(arg, ":"); ok && !restOfURL(before+":", value) {
		out = append(out, value)
	}
	if strings.HasPrefix(arg, "-") || strings.HasPrefix(arg, "/") {
		if i := strings.IndexByte(arg, '\\'); i > 0 {
			out = append(out, arg[i:])
		}
		for i := 2; i+1 < len(arg); i++ {
			if arg[i] == ':' && (arg[i+1] == '\\' || arg[i+1] == '/') {
				if _, ok := driveOf(arg[i-1:]); ok {
					out = append(out, arg[i-1:])
					break
				}
			}
		}
	}
	return out
}

// restOfURL reports the "//host/x" of a URL, which would read as a share. A
// file URL does name a file.
func restOfURL(before, rest string) bool {
	return strings.HasPrefix(rest, "//") && strings.HasSuffix(before, ":") && !strings.HasSuffix(strings.ToLower(before), "file:")
}

// nativeSegment is the file name the system reads in one part of a path: it
// drops the dots and spaces at the end and the name of a stream.
func nativeSegment(seg string) string {
	seg, _, _ = strings.Cut(seg, ":")
	return strings.TrimRight(seg, ". ")
}

// onForeignShare reports a path on a file server or a device that holds none of
// the private places. A share can lead back to a folder of this computer
// (\\localhost\C$), and its name does not say so.
func onForeignShare(path string, private []string) bool {
	volume := filepath.VolumeName(path)
	return strings.HasPrefix(volume, `\\`) && !slices.ContainsFunc(private, func(place string) bool {
		return strings.EqualFold(filepath.VolumeName(place), volume)
	})
}
