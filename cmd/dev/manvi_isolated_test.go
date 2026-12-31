package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// isolatedFixture is a workspace as bootstrap leaves it: go.work at the root
// and, under .local/upstream where go.work encloses them, a Manvi checkout with
// a crates link into its DevCouncil sibling. The user cache directory is moved
// to a directory of the test's own, returned as cache.
func isolatedFixture(t *testing.T, ctx context.Context) (manvi, dc, gusset, cache string) {
	t.Helper()
	cache = t.TempDir()
	key := "XDG_CACHE_HOME"
	switch runtime.GOOS {
	case "darwin":
		key = "HOME"
	case "windows":
		key = "LocalAppData"
	}
	t.Setenv(key, cache)
	root := t.TempDir()
	writeFixture(t, root, "go.mod", []byte("module example.com/host\n\ngo 1.26.6\n"))
	writeFixture(t, root, "go.work", []byte("go 1.26.6\n\nuse .\n"))
	up := filepath.Join(root, ".local", "upstream")
	manvi, dc, gusset = filepath.Join(up, "Manvi"), filepath.Join(up, "DevCouncil"), filepath.Join(up, "gusset")
	writeFixture(t, dc, "rust/dc-store/Cargo.toml", []byte("[package]\n"))
	writeFixture(t, gusset, "go.mod", []byte("module github.com/bharathvbcr/gusset\n"))
	writeFixture(t, manvi, ".gitignore", []byte("target/\n"))
	writeFixture(t, manvi, "manvi/go.mod", []byte("module example.com/manvi\n\ngo 1.26.6\n"))
	writeFixture(t, manvi, "manvi/lines.txt", []byte("a\nb\n"))
	for _, dir := range []string{dc, gusset, manvi} {
		commitFixture(t, ctx, dir)
	}
	// Staged as a link by mode, so the fixture needs no symlink privilege.
	link := fixtureGit(t, ctx, manvi, "../../DevCouncil/rust/dc-store", "hash-object", "-w", "--stdin")
	fixtureGit(t, ctx, manvi, "", "update-index", "--add", "--cacheinfo", "120000,"+link+",crates/dc-store")
	fixtureGit(t, ctx, manvi, "", "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "link")
	fixtureGit(t, ctx, manvi, "", "checkout", "-q", "--", "crates")
	return manvi, dc, gusset, cache
}

func commitFixture(t *testing.T, ctx context.Context, dir string) {
	t.Helper()
	fixtureGit(t, ctx, dir, "", "init", "-q")
	fixtureGit(t, ctx, dir, "", "add", "-A")
	fixtureGit(t, ctx, dir, "", "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "fixture")
}

func fixtureGit(t *testing.T, ctx context.Context, dir, stdin string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir, cmd.Stdin = dir, strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// isolatedRuns lists what is left under the cache's run directory.
func isolatedRuns(t *testing.T, cache string) []string {
	t.Helper()
	userCache, err := os.UserCacheDir()
	if err != nil || !strings.HasPrefix(userCache, cache) {
		t.Fatalf("user cache %q (%v) is not the test's own %q", userCache, err, cache)
	}
	runs, err := filepath.Glob(filepath.Join(userCache, "jarvis", "manvi-test", "*"))
	if err != nil {
		t.Fatal(err)
	}
	return runs
}

// The defect this exists for: a nested module created beside Manvi's sources,
// built by a child that lost GOWORK, resolves against Jarvis's go.work in the
// checkout and must not in the copy.
func TestIsolatedManviIsOutsideEveryGoWork(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	home, goCache := os.Getenv("HOME"), t.TempDir()
	manvi, dc, gusset, cache := isolatedFixture(t, ctx)
	nested := func(checkout string) error {
		dir := filepath.Join(checkout, "manvi", "nested")
		writeFixture(t, dir, "go.mod", []byte("module m\n\ngo 1.21\n"))
		writeFixture(t, dir, "a.go", []byte("package m\n"))
		defer os.RemoveAll(dir)
		cmd := exec.CommandContext(ctx, "go", "build", ".")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GOWORK=", "GOPROXY=off", "GOTOOLCHAIN=local", "GOCACHE="+goCache, "HOME="+home)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return errors.New(string(out))
		}
		return nil
	}
	if err := nested(manvi); err == nil || !strings.Contains(err.Error(), "main module") {
		t.Fatalf("nested module in the enclosed checkout = %v, want go to resolve it against the workspace's main module (the fixture no longer shows the defect)", err)
	}
	var log bytes.Buffer
	root, cleanup, err := isolateManvi(ctx, manvi, dc, gusset, &log)
	if err != nil {
		t.Fatal(err)
	}
	if err := nested(root); err != nil {
		t.Fatalf("nested module in the isolated copy: %v", err)
	}
	if got, want := fixtureGit(t, ctx, root, "", "rev-parse", "HEAD"), fixtureGit(t, ctx, manvi, "", "rev-parse", "HEAD"); got != want || !strings.Contains(log.String(), want) {
		t.Fatalf("isolated HEAD %s, checkout HEAD %s, log %q", got, want, log.String())
	}
	if raw, err := os.ReadFile(filepath.Join(root, "manvi", "lines.txt")); err != nil || string(raw) != "a\nb\n" {
		t.Fatalf("fixture bytes changed in the copy: %q %v", raw, err)
	}
	if _, err := os.Stat(filepath.Join(root, "crates", "dc-store", "Cargo.toml")); err != nil {
		t.Fatalf("the copy's crate link does not reach DevCouncil: %v", err)
	}
	if err := cleanup(); err != nil {
		t.Fatal(err)
	}
	if left := isolatedRuns(t, cache); len(left) != 0 {
		t.Fatalf("copies left behind: %v", left)
	}
	// Removing the copy must remove its links, not what they lead to.
	for _, kept := range []string{filepath.Join(dc, "rust", "dc-store", "Cargo.toml"), filepath.Join(gusset, "go.mod"), filepath.Join(manvi, "manvi", "go.mod")} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("cleanup reached through a link: %v", err)
		}
	}
	if dirty := fixtureGit(t, ctx, manvi, "", "status", "--porcelain"); dirty != "" {
		t.Fatalf("the checkout was changed: %s", dirty)
	}
}

func TestIsolateManviRefusesACheckoutWithLocalChanges(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	manvi, dc, gusset, cache := isolatedFixture(t, ctx)
	for name, change := range map[string]string{"tracked": "manvi/lines.txt", "untracked": "manvi/new.go"} {
		t.Run(name, func(t *testing.T) {
			writeFixture(t, manvi, change, []byte("changed\n"))
			_, _, err := isolateManvi(ctx, manvi, dc, gusset, io.Discard)
			if err == nil || !strings.Contains(err.Error(), "local changes") || !strings.Contains(err.Error(), filepath.Base(change)) {
				t.Fatalf("isolateManvi() = %v, want a refusal naming %s", err, change)
			}
			fixtureGit(t, ctx, manvi, "", "checkout", "-q", "--", "manvi")
			_ = os.Remove(filepath.Join(manvi, "manvi", "new.go"))
		})
	}
	if left := isolatedRuns(t, cache); len(left) != 0 {
		t.Fatalf("a refusal left %v", left)
	}
	// Ignored build output is not a change.
	writeFixture(t, manvi, "crates/target/x", []byte("x"))
	_, cleanup, err := isolateManvi(ctx, manvi, dc, gusset, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if err := cleanup(); err != nil {
		t.Fatal(err)
	}
}

// Whatever stops the copy halfway, nothing of it stays.
func TestIsolateManviRemovesAFailedCopy(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	manvi, dc, gusset, cache := isolatedFixture(t, ctx)
	if err := os.RemoveAll(dc); err != nil {
		t.Fatal(err)
	}
	if _, _, err := isolateManvi(ctx, manvi, dc, gusset, io.Discard); err == nil || !strings.Contains(err.Error(), "DevCouncil") {
		t.Fatalf("isolateManvi() without DevCouncil = %v", err)
	}
	if left := isolatedRuns(t, cache); len(left) != 0 {
		t.Fatalf("a failed copy left %v", left)
	}
}

func TestIsolateManviRefusesACacheInsideAWorkspace(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	manvi, dc, gusset, cache := isolatedFixture(t, ctx)
	writeFixture(t, cache, "go.work", []byte("go 1.26.6\n"))
	if _, _, err := isolateManvi(ctx, manvi, dc, gusset, io.Discard); err == nil || !strings.Contains(err.Error(), "go.work") {
		t.Fatalf("isolateManvi() under a go.work = %v", err)
	}
	if left := isolatedRuns(t, cache); len(left) != 0 {
		t.Fatalf("a refusal left %v", left)
	}
}

func TestModuleCheckoutNotesNameACheckoutManviDoesNotCompile(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	manvi, dc, gusset, _ := isolatedFixture(t, ctx)
	head := func(dir string) string { return fixtureGit(t, ctx, dir, "", "rev-parse", "HEAD")[:12] }
	gomod := "module example.com/manvi\n\nrequire (\n\tgithub.com/bharathvbcr/DevCouncil/backend/go_orchestrator v0.0.0-20260101000000-" + head(dc) +
		" // pinned\n)\n\nrequire github.com/bharathvbcr/gusset v0.0.1-0.20260101000000-" + head(gusset) + "\n"
	writeFixture(t, manvi, "manvi/go.mod", []byte(gomod))
	if notes := moduleCheckoutNotes(ctx, manvi, dc, gusset); len(notes) != 0 {
		t.Fatalf("matching checkouts noted: %q", notes)
	}
	writeFixture(t, dc, "rust/dc-store/Cargo.toml", []byte("[package]\n# edited\n"))
	if notes := moduleCheckoutNotes(ctx, manvi, dc, gusset); len(notes) != 1 || !strings.Contains(notes[0], "local changes") {
		t.Fatalf("edited DevCouncil checkout: %q", notes)
	}
	commitFixture(t, ctx, dc)
	if notes := moduleCheckoutNotes(ctx, manvi, dc, gusset); len(notes) != 1 || !strings.Contains(notes[0], "not the checkout at") {
		t.Fatalf("moved DevCouncil checkout: %q", notes)
	}
}
