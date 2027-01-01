package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestParseCgoEnvKeepsOnlyTheCgoKeys(t *testing.T) {
	env, err := parseCgoEnv([]byte("CGO_ENABLED=1\nCGO_LDFLAGS=-L/x/target/release\nCGO_CFLAGS=-O2 -g -DDEVCOUNCIL_GUSSET_ENGINE_SHA256=ab\nPATH=/evil\n"))
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(env, "\n")
	if strings.Contains(joined, "PATH=") || !strings.Contains(joined, "CGO_CFLAGS=-O2 -g -DDEVCOUNCIL_GUSSET_ENGINE_SHA256=ab") {
		t.Fatalf("env = %q", env)
	}
}

func TestParseCgoEnvRefusesAPartialEnvironment(t *testing.T) {
	if _, err := parseCgoEnv([]byte("CGO_ENABLED=1\nCGO_LDFLAGS=-L/x\n")); err == nil {
		t.Fatal("an environment without the cache key was accepted")
	}
}

// Manvi's go.mod replaces gusset and DevCouncil with its own siblings. A
// gusset anywhere else would be built against one tree and reported on
// another.
func TestGussetEnvRefusesALayoutManviWouldNotResolve(t *testing.T) {
	root := t.TempDir()
	manvi := filepath.Join(root, "Manvi")
	_, err := gussetEnv(context.Background(), manvi, filepath.Join(root, "DevCouncil"), filepath.Join(root, "elsewhere", "gusset"))
	if err == nil || !strings.Contains(err.Error(), "where Manvi's go.mod replace looks") {
		t.Fatalf("got %v", err)
	}
	_, err = gussetEnv(context.Background(), manvi, filepath.Join(root, "DevCouncil"), filepath.Join(root, "gusset"))
	if err == nil || !strings.Contains(err.Error(), "gusset checkout missing") {
		t.Fatalf("got %v", err)
	}
}

// A symlinked sibling is the directory Manvi's replace resolves; a textual
// comparison refused it.
func TestGussetEnvAcceptsASymlinkedSibling(t *testing.T) {
	root := t.TempDir()
	real := filepath.Join(t.TempDir(), "gusset-real")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, filepath.Join(root, "gusset")); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
	if !sameDir(filepath.Join(root, "gusset"), real) {
		t.Fatal("a symlink and its target are not the same directory")
	}
	if sameDir(filepath.Join(root, "gusset"), root) {
		t.Fatal("different directories compared equal")
	}
}

// A lock file from before the gusset pin names what is missing.
func TestReadPinsNamesAMissingGussetPin(t *testing.T) {
	dir := t.TempDir()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(cwd) })
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	old := `{"schema_version":1,"manvi":{"url":"https://github.com/bharathvbcr/Manvi.git","revision":"af705d89137bd83fd4e8e0b7aa79eefdc340dd25"},"devcouncil":{"url":"https://github.com/bharathvbcr/DevCouncil.git","revision":"3197897490bff4fe2607d885cfe369ecc53363fb"}}`
	if err := os.WriteFile("upstream.lock.json", []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = readPins()
	if err == nil || !strings.Contains(err.Error(), "no gusset pin") {
		t.Fatalf("readPins() = %v, want a missing-gusset-pin error", err)
	}
}

// Manvi's and DevCouncil's own pins must name the revisions the lock pins;
// a lock bumped without them builds against one gusset while their CI
// proves another.
func TestUpstreamPinsMustAgree(t *testing.T) {
	root := t.TempDir()
	manvi, dc := filepath.Join(root, "Manvi"), filepath.Join(root, "DevCouncil")
	g, d := "709c2b7b85be0de7c263471d933f395bb3b1b27f", "663b998d7265ca6a14ff72492ed17064df19fe05"
	pins := lock{DevCouncil: source{Revision: d}, Gusset: source{Revision: g}}
	write := func(dir, rel, body string) {
		t.Helper()
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	modulePins := func(dcRev, gRev string) string {
		return "# pins\nDevCouncil\thttps://github.com/bharathvbcr/DevCouncil.git\t" + dcRev +
			"\ngusset\thttps://github.com/bharathvbcr/gusset.git\t" + gRev + "\n"
	}
	write(manvi, "scripts/module-pins.txt", modulePins(d, g))
	write(dc, ".github/actions/setup-gusset/action.yml", "      with:\n        ref: "+g+"\n")
	if err := checkUpstreamPinsAgree(manvi, dc, pins); err != nil {
		t.Fatalf("agreeing pins refused: %v", err)
	}
	// A Windows clone made with core.autocrlf=true ends every line in CRLF.
	write(manvi, "scripts/module-pins.txt", strings.ReplaceAll(modulePins(d, g), "\n", "\r\n"))
	write(dc, ".github/actions/setup-gusset/action.yml", "      with:\r\n        ref: "+g+"\r\n")
	if err := checkUpstreamPinsAgree(manvi, dc, pins); err != nil {
		t.Fatalf("agreeing pins with CRLF line endings refused: %v", err)
	}
	write(dc, ".github/actions/setup-gusset/action.yml", "        ref: "+g+"\n")
	stale := "b6f5200bfff4730e4e5268bead7e743d684cb67e"
	write(manvi, "scripts/module-pins.txt", modulePins(d, stale))
	if err := checkUpstreamPinsAgree(manvi, dc, pins); err == nil || !strings.Contains(err.Error(), "module-pins.txt pins gusset") {
		t.Fatalf("Manvi pinning another gusset = %v", err)
	}
	write(manvi, "scripts/module-pins.txt", modulePins(d, g))
	write(dc, ".github/actions/setup-gusset/action.yml", "        ref: "+stale+"\n")
	if err := checkUpstreamPinsAgree(manvi, dc, pins); err == nil || !strings.Contains(err.Error(), "setup-gusset") {
		t.Fatalf("DevCouncil pinning another gusset = %v", err)
	}
}

// gusset/crates/gusset/src/pool/sys.rs calls libc::F_SETNOSIGPIPE on Apple
// targets, which upstream libc introduced in 0.2.191. Because that call
// compiles out on Linux and Windows, regenerating desktop/gusset-umbrella/Cargo.lock
// on a non-macOS host can resolve an older libc 0.2.x and break macOS CI.
func TestUmbrellaLockfilePinsMinimumLibcVersion(t *testing.T) {
	lockPath := filepath.Join(repoRoot(t), "desktop", "gusset-umbrella", "Cargo.lock")
	raw, err := os.ReadFile(lockPath)
	if err != nil {
		t.Fatalf("read %s: %v", lockPath, err)
	}
	if err := checkCargoLockMinLibcVersion(raw, 0, 2, 191); err != nil {
		t.Fatalf("%s: %v", lockPath, err)
	}
}

func TestCheckCargoLockMinLibcVersion(t *testing.T) {
	makeLock := func(version string) string {
		return "version = 4\n\n[[package]]\nname = \"gusset\"\nversion = \"0.0.3\"\ndependencies = [\n \"libc\",\n]\n\n[[package]]\nname = \"libc\"\nversion = \"" + version + "\"\n"
	}

	tests := []struct {
		name    string
		content string
		wantErr string
	}{
		{
			name:    "rejects 0.2.189",
			content: makeLock("0.2.189"),
			wantErr: "below required minimum 0.2.191",
		},
		{
			name:    "rejects 0.2.190",
			content: makeLock("0.2.190"),
			wantErr: "below required minimum 0.2.191",
		},
		{
			name:    "rejects 0.1.999",
			content: makeLock("0.1.999"),
			wantErr: "below required minimum 0.2.191",
		},
		{
			name:    "rejects prerelease of minimum",
			content: makeLock("0.2.191-rc.1"),
			wantErr: "below required minimum 0.2.191",
		},
		{
			name:    "accepts exact minimum 0.2.191",
			content: makeLock("0.2.191"),
		},
		{
			name:    "accepts newer patch 0.2.192",
			content: makeLock("0.2.192"),
		},
		{
			name:    "accepts newer minor 0.3.0",
			content: makeLock("0.3.0"),
		},
		{
			name:    "accepts newer major 1.0.0",
			content: makeLock("1.0.0"),
		},
		{
			name:    "accepts CRLF line endings",
			content: strings.ReplaceAll(makeLock("0.2.191"), "\n", "\r\n"),
		},
		{
			name:    "rejects when any libc entry is below minimum",
			content: makeLock("0.2.191") + "\n[[package]]\nname = \"libc\"\nversion = \"0.2.189\"\n",
			wantErr: "below required minimum 0.2.191",
		},
		{
			name:    "rejects missing libc package",
			content: "version = 4\n\n[[package]]\nname = \"gusset\"\nversion = \"0.0.3\"\ndependencies = [\n \"libc\",\n]\n",
			wantErr: "no libc package entry found",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := checkCargoLockMinLibcVersion([]byte(tc.content), 0, 2, 191)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("got error %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func checkCargoLockMinLibcVersion(raw []byte, minMajor, minMinor, minPatch int) error {
	var versions []string
	inPackage := false
	pkgName := ""
	pkgVersion := ""

	flush := func() {
		if inPackage && pkgName == "libc" {
			versions = append(versions, pkgVersion)
		}
		pkgName = ""
		pkgVersion = ""
	}

	for _, rawLine := range strings.Split(string(raw), "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(rawLine, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			flush()
			inPackage = line == "[[package]]"
			continue
		}
		if !inPackage {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		switch key {
		case "name":
			if unquoted, err := strconv.Unquote(val); err == nil {
				pkgName = unquoted
			}
		case "version":
			if unquoted, err := strconv.Unquote(val); err == nil {
				pkgVersion = unquoted
			}
		}
	}
	flush()

	if len(versions) == 0 {
		return fmt.Errorf("no libc package entry found in Cargo.lock")
	}
	for _, v := range versions {
		ok, err := semverAtLeast(v, minMajor, minMinor, minPatch)
		if err != nil {
			return fmt.Errorf("invalid libc version %q: %w", v, err)
		}
		if !ok {
			return fmt.Errorf("libc version %s is below required minimum %d.%d.%d (needed for libc::F_SETNOSIGPIPE on Apple targets)", v, minMajor, minMinor, minPatch)
		}
	}
	return nil
}

func semverAtLeast(version string, minMajor, minMinor, minPatch int) (bool, error) {
	core, _, _ := strings.Cut(version, "+")
	core, pre, hasPre := strings.Cut(core, "-")
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return false, fmt.Errorf("expected major.minor.patch")
	}
	major, err := strconv.Atoi(parts[0])
	if err != nil {
		return false, err
	}
	minor, err := strconv.Atoi(parts[1])
	if err != nil {
		return false, err
	}
	patch, err := strconv.Atoi(parts[2])
	if err != nil {
		return false, err
	}
	if major != minMajor {
		return major > minMajor, nil
	}
	if minor != minMinor {
		return minor > minMinor, nil
	}
	if patch != minPatch {
		return patch > minPatch, nil
	}
	return !hasPre || pre == "", nil
}
