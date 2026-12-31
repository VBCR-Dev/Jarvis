package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// gussetEnv returns the cgo environment for a Jarvis that links the single
// Gusset umbrella archive (R14): DevCouncil's dc-glob engine plus Jarvis's
// jarvis-safety component opcode in ONE libgusset.a staticlib. It keys Go's
// caches on the archive's SHA-256 hash: Go hashes cgo flags, not the archives
// they name, so without the key a rebuilt archive is not relinked and a cached
// "ok" is replayed against the old one.
//
// Manvi's go.mod replaces DevCouncil and gusset with the siblings of its own
// checkout. A --gusset or --devcouncil pointing anywhere else would build
// against one tree and report on another, so that layout is refused here
// rather than discovered as a confusing module error.
func gussetEnv(ctx context.Context, manvi, dc, gusset string) ([]string, error) {
	parent := filepath.Dir(manvi)
	for _, want := range []struct{ name, path string }{{"DevCouncil", dc}, {"gusset", gusset}} {
		if !sameDir(want.path, filepath.Join(parent, want.name)) {
			return nil, fmt.Errorf("%s must be checked out at %s, where Manvi's go.mod replace looks; got %s", want.name, filepath.Join(parent, want.name), want.path)
		}
	}
	if _, err := os.Stat(filepath.Join(gusset, "go.mod")); err != nil {
		return nil, fmt.Errorf("gusset checkout missing (run `go run ./cmd/dev bootstrap`): %w", err)
	}
	dcEngineDir := shippedRustWorkspaces("", manvi, dc).gussetEngine
	if _, err := os.Stat(filepath.Join(dcEngineDir, "Cargo.toml")); err != nil {
		return nil, fmt.Errorf("DevCouncil checkout missing rust/gusset-engine/Cargo.toml: %w", err)
	}

	root, err := os.Getwd()
	if err != nil {
		return nil, fmt.Errorf("resolve workspace root: %w", err)
	}
	absDC, err := filepath.Abs(dcEngineDir)
	if err != nil {
		return nil, fmt.Errorf("resolve DevCouncil gusset-engine path: %w", err)
	}
	absGusset, err := filepath.Abs(filepath.Join(gusset, "crates", "gusset"))
	if err != nil {
		return nil, fmt.Errorf("resolve gusset crate path: %w", err)
	}
	absSafety := filepath.Join(root, "desktop", "crates", "jarvis-safety")
	umbrella := shippedRustWorkspaces(root, manvi, dc).umbrella
	absUmbrellaSrc := filepath.Join(umbrella, "src", "lib.rs")
	if _, err := os.Stat(absUmbrellaSrc); err != nil {
		return nil, fmt.Errorf("missing umbrella source %s: %w", absUmbrellaSrc, err)
	}

	stageDir := filepath.Join(root, "build", "gusset-umbrella")
	if strings.Contains(stageDir, " ") {
		return nil, fmt.Errorf("umbrella stage dir %s contains a space, which cgo cannot link from", stageDir)
	}
	if err := os.MkdirAll(stageDir, 0o755); err != nil {
		return nil, fmt.Errorf("create umbrella stage dir: %w", err)
	}

	manifest := fmt.Sprintf(`[package]
name = "jarvis-gusset-umbrella"
version = "0.1.0"
edition = "2024"
rust-version = "1.100"
publish = false

[workspace]

[lib]
name = "gusset"
path = %q
crate-type = ["staticlib"]

[dependencies]
gusset_core = { package = "gusset", path = %q }
devcouncil_gusset_engine = { package = "devcouncil-gusset-engine", path = %q }
jarvis_safety = { package = "jarvis-safety", path = %q }

[profile.dev]
panic = "unwind"

[profile.release]
panic = "unwind"
codegen-units = 1
lto = "thin"
`, filepath.ToSlash(absUmbrellaSrc), filepath.ToSlash(absGusset), filepath.ToSlash(absDC), filepath.ToSlash(absSafety))

	manifestPath := filepath.Join(stageDir, "Cargo.toml")
	if prev, err := os.ReadFile(manifestPath); err != nil || string(prev) != manifest {
		if err := os.WriteFile(manifestPath, []byte(manifest), 0o600); err != nil {
			return nil, fmt.Errorf("write umbrella Cargo.toml: %w", err)
		}
	}

	// The manifest is generated because its path dependencies follow --manvi,
	// --devcouncil and --gusset; the versions it may resolve are not. The
	// checked-in lockfile is copied next to it and cargo runs --locked, so the
	// archive linked into the host is built from reviewed versions only.
	lockfile, err := os.ReadFile(filepath.Join(umbrella, "Cargo.lock"))
	if err != nil {
		return nil, fmt.Errorf("read umbrella Cargo.lock: %w", err)
	}
	if err := os.WriteFile(filepath.Join(stageDir, "Cargo.lock"), lockfile, 0o600); err != nil {
		return nil, fmt.Errorf("write umbrella Cargo.lock: %w", err)
	}

	ctx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	defer cancel()
	targetDir := filepath.Join(stageDir, "target")
	cmd := exec.CommandContext(ctx, "cargo", "build", "--release", "--locked", "--manifest-path", manifestPath, "--target-dir", targetDir)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("build gusset umbrella: %w (if its dependencies changed, run `cargo update --workspace --manifest-path %s` and copy the Cargo.lock beside it to %s)", err, manifestPath, filepath.Join(umbrella, "Cargo.lock"))
	}

	libdir := filepath.Join(targetDir, "release")
	archive := filepath.Join(libdir, "libgusset.a")
	sum, err := archiveHashPrefix(archive)
	if err != nil {
		return nil, fmt.Errorf("hash %s: %w", archive, err)
	}

	cflags := buildGussetCFlags(ctx, sum)
	raw := fmt.Sprintf("CGO_ENABLED=1\nCGO_LDFLAGS=-L%s\nCGO_CFLAGS=%s\n", libdir, cflags)
	return parseCgoEnv([]byte(raw))
}

func archiveHashPrefix(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil))[:32], nil
}

func buildGussetCFlags(ctx context.Context, sum string) string {
	current := "-O2 -g"
	if out, err := exec.CommandContext(ctx, "go", "env", "CGO_CFLAGS").Output(); err == nil {
		if trimmed := strings.TrimSpace(string(out)); trimmed != "" {
			current = trimmed
		}
	}
	var kept []string
	for _, field := range strings.Fields(current) {
		if strings.HasPrefix(field, "-DDEVCOUNCIL_GUSSET_ENGINE_SHA256=") {
			continue
		}
		kept = append(kept, field)
	}
	kept = append(kept, "-DDEVCOUNCIL_GUSSET_ENGINE_SHA256="+sum)
	return strings.Join(kept, " ")
}

// parseCgoEnv reads KEY=VALUE lines and insists on the three
// the linked build depends on.
func parseCgoEnv(out []byte) ([]string, error) {
	var env []string
	seen := map[string]bool{}
	for _, line := range strings.Split(string(bytes.TrimSpace(out)), "\n") {
		key, value, ok := strings.Cut(line, "=")
		if !ok || key == "" {
			continue
		}
		switch key {
		case "CGO_ENABLED", "CGO_LDFLAGS", "CGO_CFLAGS":
			seen[key] = true
			env = append(env, key+"="+value)
		}
	}
	for _, key := range []string{"CGO_ENABLED", "CGO_LDFLAGS", "CGO_CFLAGS"} {
		if !seen[key] {
			return nil, errors.New("the gusset cgo environment is missing " + key)
		}
	}
	return env, nil
}

// sameDir reports whether a and b name one directory. By identity when both
// exist, so a symlinked sibling or a different case on a case-insensitive
// filesystem is the same place; textually otherwise, so a missing checkout
// is still reported at the path Manvi's replace expects.
func sameDir(a, b string) bool {
	ai, errA := os.Stat(a)
	bi, errB := os.Stat(b)
	if errA == nil && errB == nil {
		return os.SameFile(ai, bi)
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

// reportRevisions prints each source's HEAD against its pin before the cgo
// leg runs, so a proof run on working checkouts says so.
func reportRevisions(ctx context.Context, manvi, dc, gusset string) {
	pins, err := readPins()
	if err != nil {
		fmt.Fprintln(os.Stderr, "dev gusset: pins unreadable:", err)
		return
	}
	for _, p := range pins.checkouts(manvi, dc, gusset) {
		head, err := git(ctx, p.path, "rev-parse", "HEAD")
		switch {
		case err != nil:
			fmt.Fprintf(os.Stderr, "dev gusset: %s at %s: revision unknown (%v)\n", p.name, p.path, err)
		case head == p.pin.Revision:
			fmt.Fprintf(os.Stderr, "dev gusset: %s at pin %s\n", p.name, head[:12])
		default:
			fmt.Fprintf(os.Stderr, "dev gusset: %s at %s, NOT the pin %s; this proof covers the checkout, not the pin\n", p.name, head[:12], p.pin.Revision[:12])
		}
	}
}
