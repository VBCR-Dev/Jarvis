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

// An agent may not read private state through a junction, which any program can
// make.
func TestAgentPathLooksThroughJunctions(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".local", "inputs"), 0o700); err != nil {
		t.Fatal(err)
	}
	linkFolder(t, filepath.Join(root, ".local"), filepath.Join(root, "open"))
	a := &App{cfg: Config{Root: root}}
	for _, path := range []string{`open\inputs`, "open/inputs", `.LOCAL\inputs`, `.local.\inputs`} {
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
