//go:build windows

package app

import (
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// wildcards are the characters with which a program finds names itself, since
// no shell does it first. The last three are how the system's own search spells
// some of them.
const wildcards = `*?[<>"`

// readings is what a program started in dir may open when it is given path. On
// Windows that is more than one place:
//
//   - "/" and "\x" are on the drive of dir, though filepath.IsAbs denies them;
//   - "D:x" is in a folder of D: that only the program's environment knows, so
//     the whole drive stands for it;
//   - "\\?\C:\x" is C:\x, and "/C:/x" or "/C|/x" is what is left of a file URL;
//   - the tools that Git for Windows brings see the drives as folders of one
//     tree, so "/c/x", "/cygdrive/c/x" and "../../c/x" can be C:\x, and their
//     startup code turns "~" into the home folder.
//
// A device path that names no drive has no folder to compare. It comes back as
// it is, and onForeignShare refuses it.
func readings(dir, path string) []hostPath {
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
			return []hostPath{{start: path}}
		}
		break
	}
	dirDrive, _ := driveOf(dir)
	switch drive, ok := driveOf(path); {
	case ok && len(path) > 2 && path[2] == '\\':
		return []hostPath{{start: drive + `\`, below: path[3:]}}
	case ok && strings.EqualFold(drive, dirDrive):
		return []hostPath{{start: dir, below: path[2:]}}
	case ok:
		return []hostPath{{start: drive + `\`}, {start: drive + `\`, below: path[2:]}}
	case strings.HasPrefix(path, `\\`) && len(path) > 2:
		volume := filepath.VolumeName(path)
		return []hostPath{{start: volume + `\`, below: path[len(volume):]}}
	case strings.HasPrefix(path, `\`):
		rest := strings.TrimLeft(path, `\`)
		out := []hostPath{{start: filepath.VolumeName(dir) + `\`, below: rest}, {start: "/", below: rest, shell: true}, asShellText("/", rest)}
		if drive, ok := driveOf(strings.Replace(rest, "|", ":", 1)); ok {
			out = append(out, hostPath{start: drive + `\`, below: rest[2:]})
		}
		return out
	}
	out := []hostPath{{start: dir, below: path}, {start: dir, below: path, shell: true}}
	if dirDrive != "" {
		out = append(out, asShellText("/"+dirDrive[:1]+dir[2:], path))
	}
	if user, below, _ := strings.Cut(path, `\`); user == "~" {
		for _, home := range homeFolders() {
			out = append(out, hostPath{start: home, below: below, shell: true})
		}
	} else if strings.HasPrefix(user, "~") {
		out = append(out, hostPath{start: refusedTree}) // another account's home
	}
	return out
}

// asShellText is path below dir in the shell's tree with ".." taken as text
// first, since "/tmp/.." is "/" there and not the parent of the temporary folder.
func asShellText(dir, below string) hostPath {
	return hostPath{start: "/", below: path.Clean("/" + filepath.ToSlash(dir+"/"+below)), shell: true}
}

// homeFolders are the places that "~" can stand for, or refusedTree when that
// is not known.
func homeFolders() []string {
	var out []string
	if home, err := os.UserHomeDir(); err == nil && filepath.IsAbs(home) {
		out = append(out, home)
	}
	if home := os.Getenv("HOME"); home != "" {
		if !filepath.IsAbs(home) {
			return []string{refusedTree}
		}
		out = append(out, home)
	}
	if len(out) == 0 {
		return []string{refusedTree}
	}
	return out
}

// hostPaths is readings as text, up to the first wildcard.
func hostPaths(dir, path string) []string {
	var out []string
	for _, h := range readings(dir, path) {
		p := h.named()
		if _, ok := shellOnly(p); ok {
			continue
		}
		if p = beforeWildcard(p); !h.shell || !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

// refusedTree is a device path, which onForeignShare refuses. It stands for a
// place that can be anywhere, and nothing leads out of it.
const refusedTree = `\\.\unknown`

// driveFolders are the folders of the shell's tree whose one-letter names are
// drives.
var driveFolders = []string{"/", "/cygdrive", "/mnt", "/proc/cygdrive"}

// shellOnly reports a path of the shell's own tree, written with "/" at its
// start, that is no Windows folder known here. It is refused when it holds the
// drives, the processes with their open files, or the devices; the rest is the
// folder in which the shell's tools are installed.
func shellOnly(path string) (refused, ok bool) {
	if !strings.HasPrefix(path, "/") {
		return false, false
	}
	return slices.ContainsFunc(append([]string{"/proc", "/dev"}, driveFolders...), func(p string) bool { return strings.EqualFold(p, path) }), true
}

func parentFolder(p string, shell bool) string {
	if _, ok := shellOnly(p); ok {
		return path.Dir(p)
	}
	parent := filepath.Dir(p)
	if !shell || p != parent {
		return parent
	}
	if _, ok := driveOf(p); ok {
		return "/" // the drives are folders there
	}
	return refusedTree // the server of a share, or a device
}

func childPath(dir, seg string) string {
	if _, ok := shellOnly(dir); !ok {
		return filepath.Join(dir, seg)
	}
	below := path.Join(dir, seg)
	holds := func(p string) bool { return strings.EqualFold(p, dir) }
	switch {
	case len(seg) == 1 && slices.ContainsFunc(driveFolders, holds):
		if drive, ok := driveOf(seg + ":"); ok {
			return drive + `\`
		}
	case strings.EqualFold(below, "/tmp"):
		return os.TempDir()
	case holds("/proc") && !strings.EqualFold(seg, "cygdrive"),
		holds("/dev") && !slices.Contains([]string{"null", "zero", "full", "random", "urandom", "tty", "stdin", "stdout", "stderr"}, seg):
		return refusedTree
	}
	return below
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
	i := strings.IndexAny(path[len(filepath.VolumeName(path)):], wildcards) // `\\?\` is no wildcard
	if i < 0 {
		return path
	}
	i += len(filepath.VolumeName(path))
	return path[:strings.LastIndex(path[:i], `\`)+1]
}

// argumentWords is arg and what the startup code of the tools that Git for
// Windows brings makes of it, when a program that is not one of them starts
// them: it takes quotes away, splits at line breaks and expands braces.
func argumentWords(arg string) []string {
	out := []string{arg}
	bare := strings.NewReplacer(`"`, "", "'", "").Replace(arg)
	for _, word := range strings.FieldsFunc(bare, func(r rune) bool { return strings.ContainsRune("\n\r\v\f", r) }) {
		left := 1 << 10
		for _, word := range braced(word, &left) {
			if word != arg {
				out = append(out, word)
			}
		}
		if left < 0 {
			return []string{"/"} // too many to look at, so refused
		}
	}
	return out
}

// braced expands "a{b,c}" to "ab" and "ac".
func braced(word string, left *int) []string {
	depth, open, from := 0, -1, 0
	var parts []string
	for i := 0; i < len(word); i++ {
		switch c := word[i]; {
		case c == '{':
			if depth++; depth == 1 {
				open, from, parts = i, i+1, nil
			}
		case c == ',' && depth == 1:
			parts, from = append(parts, word[from:i]), i+1
		case c == '}' && depth > 0:
			if depth--; depth > 0 || i == open+1 {
				continue // "{}" stands for itself
			}
			var out []string
			for _, part := range append(parts, word[from:i]) {
				if *left < 0 {
					return out
				}
				out = append(out, braced(word[:open]+part+word[i+1:], left)...)
			}
			return out
		}
	}
	*left--
	return []string{word}
}

// platformArgumentPaths adds what Windows programs read as a path in an option:
// what follows a colon ("/s:C:\x"), what starts at a separator or a dot, what
// follows the option's letter ("/fC:\x", "/f../x"), and a drive path right
// behind several letters ("-rfC:\x").
func platformArgumentPaths(arg string) []string {
	var out []string
	for i := 0; i < len(arg); i++ {
		if arg[i] != ':' {
			continue
		}
		if restOfURL(arg[:i+1], arg[i+1:]) {
			break // the rest belongs to the URL
		}
		out = append(out, arg[i+1:])
	}
	if strings.HasPrefix(arg, "-") || strings.HasPrefix(arg, "/") {
		if i := strings.IndexByte(arg, '\\'); i > 0 {
			out = append(out, arg[i:])
		}
		if arg[0] == '/' && len(arg) > 2 {
			out = append(out, arg[2:])
			if i := strings.IndexAny(arg[1:], "./"); i >= 0 && !restOfURL(arg[:i+1], arg[i+1:]) {
				out = append(out, arg[i+1:])
			}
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

var urlScheme = regexp.MustCompile(`^[a-z][a-z0-9+.]+$`)

// restOfURL reports the "//host/x" of a URL, which would read as a share. The
// text before it has to end in a scheme: "/g://host/x" is an option with a
// share. A file or smb URL does name a file.
func restOfURL(before, rest string) bool {
	scheme, ok := strings.CutSuffix(strings.ToLower(before), ":")
	if !ok || !strings.HasPrefix(rest, "//") {
		return false
	}
	scheme = scheme[strings.LastIndexAny(scheme, "=@'\"{,(:")+1:]
	if strings.HasPrefix(scheme, "-") { // "-uhttps://host/x"
		return strings.HasSuffix(scheme, "http") || strings.HasSuffix(scheme, "https")
	}
	for _, names := range []string{"file", "smb", "smbs", "cifs"} {
		if strings.HasSuffix(scheme, names) {
			return false
		}
	}
	return urlScheme.MatchString(scheme)
}

// nativeSegment is the file name the system reads in one part of a path: it
// drops the dots and spaces at the end and the name of a stream.
func nativeSegment(seg string) string {
	seg, _, _ = strings.Cut(seg, ":")
	return strings.TrimRight(seg, ". ")
}

// plainSegment is nativeSegment for a part that can also be "." or "..".
func plainSegment(seg string) string {
	if t := strings.TrimRight(seg, " "); t == "." || t == ".." {
		return t
	}
	return nativeSegment(seg)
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
