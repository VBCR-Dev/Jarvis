package app

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestHostPathsReadWindowsSpellings(t *testing.T) {
	const dir = `C:\work`
	for path, want := range map[string][]string{
		`notes.txt`:              {`C:\work\notes.txt`},
		`sub/notes.txt`:          {`C:\work\sub\notes.txt`},
		`..\other`:               {`C:\other`},
		`/`:                      {`C:\`},
		`\`:                      {`C:\`},
		`\Users\me`:              {`C:\Users\me`},
		`/Users/me`:              {`C:\Users\me`},
		`D:\x`:                   {`D:\x`},
		`d:/x`:                   {`d:\x`},
		`c:x`:                    {`C:\work\x`},
		`D:x`:                    {`D:\`, `D:\x`},
		`D:`:                     {`D:\`, `D:\`},
		`/d/x`:                   {`C:\d\x`, `d:\x`},
		`/cygdrive/D/x`:          {`C:\cygdrive\D\x`, `D:\x`},
		`\\?\C:\x`:               {`C:\x`},
		`//?/C:/x`:               {`C:\x`},
		`\\.\C:`:                 {`C:\`},
		`\\?\UNC\server\share\x`: {`\\server\share\x`},
		`\\?\GLOBALROOT\x`:       {`\\?\GLOBALROOT\x`},
		`//server/share/x`:       {`\\server\share\x`},
		`C:\Users\m*\x`:          {`C:\Users\`},
		`*.txt`:                  {`C:\work\`},
	} {
		if got := hostPaths(dir, path); !slices.Equal(got, want) {
			t.Errorf("hostPaths(%q) = %q, want %q", path, got, want)
		}
	}
}

// Every way Windows and its programs spell a path has to meet the same check.
func TestPrivateStateIsRefusedInEveryWindowsSpelling(t *testing.T) {
	product, work := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(product, ".local", "inputs"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "notes.txt"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	drive, below := filepath.VolumeName(product), product[len(filepath.VolumeName(product)):]
	slashed := filepath.ToSlash(below)
	private := privateLocations(product)
	for _, arg := range []string{
		product, strings.ToUpper(product), strings.ToLower(product), filepath.ToSlash(product),
		"/", `\`, drive + `\`, drive + "/", strings.ToLower(drive) + `\`, below, slashed,
		`\\?\` + product, `\\.\` + product, "//?/" + filepath.ToSlash(product), `\\.\` + drive,
		"/" + drive[:1] + slashed, "/cygdrive/" + drive[:1] + slashed,
		product[:len(product)-1] + "*", filepath.Dir(product) + `\*\x`,
		filepath.Join(product, ".LOCAL") + `.`, product + `\.local::$INDEX_ALLOCATION`, `x\.ssh.\id`,
		"/s:" + product, "-f" + product, "-xf" + product, "-xf" + below, "--dir=" + slashed, "@" + product,
		`\\localhost\` + drive[:1] + "$" + below, "//127.0.0.1/share", `\\?\GLOBALROOT\Device\HarddiskVolume1`, `\\.\PhysicalDrive0`,
		"file:///" + filepath.ToSlash(product),
	} {
		if err := refusePrivateArguments(work, []string{arg}, private); err == nil {
			t.Errorf("%q was admitted", arg)
		}
	}
	for _, arg := range []string{
		"notes.txt", "*.txt", ".", drive + "notes.txt", "-i", "/s", "HEAD:notes.txt", "a:b",
		filepath.Join(work, "notes.txt"), filepath.ToSlash(work), `\\?\` + work, "https://api.example.com/x", "--url=https://api.example.com/x",
	} {
		if err := refusePrivateArguments(work, []string{arg}, private); err != nil {
			t.Errorf("%q: %v", arg, err)
		}
	}
	for root, ok := range map[string]bool{
		work: true, product: false, drive + `\`: false, strings.ToUpper(filepath.Join(product, ".local", "inputs")): false,
		`\\localhost\` + drive[:1] + "$" + below[:strings.LastIndex(below, `\`)]: false,
	} {
		if err := (&ScriptPolicy{AllowedRoots: []string{root}}).keepsOutOfPrivateState(product); (err == nil) != ok {
			t.Errorf("allowed_roots %s: %v, want admitted=%v", root, err, ok)
		}
	}
}

// The tools that Git for Windows brings change an argument before they read it:
// the drives are folders of one tree, "~" is the home folder, quotes go away and
// braces are expanded.
func TestPrivateStateIsRefusedAsUnixToolsReadIt(t *testing.T) {
	product, work := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(product, "evidence", "private"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(product, "docs"), 0o700); err != nil {
		t.Fatal(err)
	}
	state, err := StateDir()
	if err != nil {
		t.Fatal(err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	private := privateLocations(product)
	shell := strings.ToLower(product[:1]) + filepath.ToSlash(product[2:]) // c/Users/...
	up := strings.Repeat("../", len(pathSegments(work)))                  // the drive is a folder too
	refused := []string{
		"/./" + shell, "/usr/../" + shell, "/c/../" + shell, "/cygdrive/./" + shell, "/tmp/../" + shell,
		up + shell, up + "tmp/../" + shell, "/cygdrive", "/proc/self/cwd/x", "/proc/self/cwd/../../" + shell, "/dev/sda1",
		"~", "~/", "~/.ssh/id", "~someone/x", "{/" + shell + ",x}", "{~,x}", "/{x,./" + shell + "}", "'/" + shell + "'", "x\n/" + shell,
		strings.Repeat("{a,b}", 12),
	}
	if rel, err := filepath.Rel(home, state); err == nil && !strings.HasPrefix(rel, "..") {
		refused = append(refused, "~/"+filepath.ToSlash(rel)+"/mcp-1.token")
	}
	for _, arg := range refused {
		if err := refusePrivateArguments(work, []string{arg}, private); err == nil {
			t.Errorf("%q was admitted", arg)
		}
	}
	for _, arg := range []string{
		"/" + shell + "/docs", up + shell + "/docs", "/dev/null", "/usr/share/x", "HEAD~1", "notes~", "a{b,c}", "{}",
		`{"a":"b","u":"https://api.example.com/y"}`,
	} {
		if err := refusePrivateArguments(work, []string{arg}, private); err != nil {
			t.Errorf("%q: %v", arg, err)
		}
	}
}

// An option, a URL and a stream name are other ways to write the same path.
func TestPrivateStateIsRefusedInOptionsURLsAndStreams(t *testing.T) {
	product, work := t.TempDir(), t.TempDir()
	private := filepath.Join(product, "evidence", "private")
	if err := os.MkdirAll(private, 0o700); err != nil {
		t.Fatal(err)
	}
	slashed := filepath.ToSlash(private)
	share := "//localhost/" + private[:1] + "$" + slashed[2:]
	rel, err := filepath.Rel(work, private)
	if err != nil {
		t.Fatal(err)
	}
	for _, arg := range []string{
		"/g:" + share, "/g:" + filepath.FromSlash(share), "-g:" + share, "/log:" + share, "/g://?/" + slashed, "smb:" + share,
		"file:/" + slashed, "file:" + slashed, "FILE:/" + slashed, "file:/" + strings.Replace(slashed, ":", "|", 1),
		"file:/" + strings.Replace(slashed, "private", "%70rivate", 1), "--url=file:/" + slashed, "jar:file:///" + slashed,
		"/f" + rel, "/f" + filepath.ToSlash(rel), "/log" + filepath.ToSlash(rel), "/fog" + slashed,
		private + "::$INDEX_ALLOCATION", private + ":$I30:$INDEX_ALLOCATION",
		product + `::$INDEX_ALLOCATION\evidence`, product + `\evidence::$INDEX_ALLOCATION\private`,
	} {
		if err := refusePrivateArguments(work, []string{arg}, privateLocations(product)); err == nil {
			t.Errorf("%q was admitted", arg)
		}
	}
	for _, arg := range []string{
		"/g:notes.txt", "/fnotes.txt", "/f./notes.txt", "file:notes.txt", "-uhttps://api.example.com/x", "u:https://api.example.com/x",
		"HTTPS://api.example.com:8443/x", `--dir=C:\Users\RUNNER~1\notes`, `-IC:\PROGRA~1\x`, "12:30:00", "notes.txt:note",
	} {
		if err := refusePrivateArguments(work, []string{arg}, privateLocations(product)); err != nil {
			t.Errorf("%q: %v", arg, err)
		}
	}
}

// A program that expands a wildcard itself also finds the junctions in the
// folder.
func TestWildcardsDoNotLeadThroughJunctions(t *testing.T) {
	product, work := t.TempDir(), t.TempDir()
	private := filepath.Join(product, "evidence", "private")
	for _, dir := range []string{private, filepath.Join(work, "deep", "a"), filepath.Join(work, "clean", "b")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := refusePrivateArguments(work, []string{"*", "*/*/x", ".*x", "[c]*/b"}, privateLocations(product)); err != nil {
		t.Fatal(err)
	}
	if err := refusePrivateArguments(filepath.Join(product, "evidence", "x"), []string{".*"}, privateLocations(product)); err == nil {
		t.Error(`".*" names the parent folder too and was admitted`)
	}
	linkFolder(t, private, filepath.Join(work, "deep", "a", "link"))
	for _, arg := range []string{"deep/a/lin*/k.txt", `deep\a\LIN*`, "deep/*/link", "*/a/?ink/k.txt", "deep/a/<", "/s:deep/a/*"} {
		if err := refusePrivateArguments(work, []string{arg}, privateLocations(product)); err == nil {
			t.Errorf("%q was admitted", arg)
		}
	}
	if err := refusePrivateArguments(work, []string{"clean/*", "clean/*/x"}, privateLocations(product)); err != nil {
		t.Error(err)
	}
}

// An agent may not read private state through a junction, which any program can
// make.
func TestAgentPathLooksThroughJunctions(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".local", "inputs"), 0o700); err != nil {
		t.Fatal(err)
	}
	linkFolder(t, filepath.Join(root, ".local"), filepath.Join(root, "open"))
	// Another stream of the folder, where the file system has them.
	_ = os.WriteFile(filepath.Join(root, ".local")+":note", nil, 0o600)
	a := &App{cfg: Config{Root: root}}
	for _, path := range []string{`open\inputs`, "open/inputs", `.LOCAL\inputs`, `.local.\inputs`, `.local::$INDEX_ALLOCATION`, `.local:note`} {
		if err := a.agentPath(path); err == nil {
			t.Errorf("%s was admitted", path)
		}
	}
}

// The gateway's bearer token is private state on every platform.
func TestStateDirIsPrivate(t *testing.T) {
	state, err := StateDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := refusePrivateArguments(t.TempDir(), []string{filepath.Join(state, "mcp-1.token")}, privateLocations(t.TempDir())); err == nil {
		t.Fatalf("%s was admitted", state)
	}
}
