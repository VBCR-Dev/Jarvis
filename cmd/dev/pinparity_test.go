package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func makeJarvisFixture(t *testing.T, lockJSON, goMod string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "upstream.lock.json"), []byte(lockJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(goMod), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

const validJarvisLock = `{
  "schema_version": 1,
  "manvi": { "url": "https://github.com/bharathvbcr/Manvi.git", "revision": "f13549ef90d089d9c333ba54a99f6162f90e8cfb" },
  "devcouncil": { "url": "https://github.com/bharathvbcr/DevCouncil.git", "revision": "7a38ae6409e99254fa3d2cd7a2bef97f5f6d8131" },
  "gusset": { "url": "https://github.com/bharathvbcr/gusset.git", "revision": "4bf426aeaa18a3f70908b87f7385835be553bd9a" }
}
`

const validJarvisGoMod = `module github.com/bharathvbcr/Jarvis

go 1.27.5

require (
	github.com/bharathvbcr/DevCouncil/backend/go_orchestrator v0.0.0-20261219150459-7a38ae6409e9
	github.com/bharathvbcr/Manvi/manvi v0.0.0-20261219144918-f13549ef90d0
	github.com/bharathvbcr/gusset v0.0.4-0.20261205023559-4bf426aeaa18 // indirect
)
`

func TestPinParity_Valid(t *testing.T) {
	dir := makeJarvisFixture(t, validJarvisLock, validJarvisGoMod)
	problems := checkPinParity(pinParityOptions{
		Root:         dir,
		LagOverrides: map[string]int{"DevCouncil": 0, "Manvi": 0, "gusset": 0},
	})
	if len(problems) != 0 {
		t.Fatalf("expected no problems, got: %v", problems)
	}
}

func TestPinParity_DetectsInternalConflict(t *testing.T) {
	conflictMod := strings.ReplaceAll(validJarvisGoMod, "7a38ae6409e9", "111111111111")
	dir := makeJarvisFixture(t, validJarvisLock, conflictMod)
	problems := checkPinParity(pinParityOptions{Root: dir})
	if len(problems) == 0 || !strings.Contains(strings.Join(problems, "\n"), "internal pin conflict") {
		t.Fatalf("expected internal pin conflict, got: %v", problems)
	}
}

func TestPinParity_DetectsMissingToolchain(t *testing.T) {
	noToolchain := strings.ReplaceAll(validJarvisGoMod, "go 1.27.5", "go 1.27.0")
	dir := makeJarvisFixture(t, validJarvisLock, noToolchain)
	manifestPath := filepath.Join(dir, "manifest.json")
	if err := os.WriteFile(manifestPath, []byte(`{"toolchains":{"go":"1.27.0","go_toolchain":"go1.27.5"},"lag_limits":{"max_commits":50}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	problems := checkPinParity(pinParityOptions{Root: dir, ManifestPath: manifestPath})
	if len(problems) == 0 || !strings.Contains(strings.Join(problems, "\n"), "missing toolchain directive") {
		t.Fatalf("expected missing toolchain directive, got: %v", problems)
	}
}

func TestPinParity_DetectsLagOverflow(t *testing.T) {
	dir := makeJarvisFixture(t, validJarvisLock, validJarvisGoMod)
	problems := checkPinParity(pinParityOptions{
		Root:         dir,
		LagOverrides: map[string]int{"DevCouncil": 0, "Manvi": 80, "gusset": 0},
	})
	if len(problems) == 0 || !strings.Contains(strings.Join(problems, "\n"), "lags HEAD by 80 commits (limit: 50)") {
		t.Fatalf("expected lag overflow error, got: %v", problems)
	}
}

// What was asked for and could not be read must not pass as checked.
func TestPinParity_RefusesInputItCannotRead(t *testing.T) {
	dir := makeJarvisFixture(t, validJarvisLock, validJarvisGoMod)
	absent := filepath.Join(dir, "absent.json")
	if problems := checkPinParity(pinParityOptions{Root: dir, ManifestPath: absent}); len(problems) != 1 || !strings.Contains(problems[0], "cannot read manifest") {
		t.Fatalf("missing manifest: %q", problems)
	}
	problems := checkPinParity(pinParityOptions{Root: dir, LocalWorkspace: t.TempDir()})
	if len(problems) != 3 || !strings.Contains(problems[0], "cannot measure how far the DevCouncil pin lags") {
		t.Fatalf("workspace without checkouts: %q", problems)
	}
}

func TestPinParity_ComparesARunningTrainAndNotesAPausedOne(t *testing.T) {
	dir := makeJarvisFixture(t, validJarvisLock, validJarvisGoMod)
	manifest := filepath.Join(dir, "train.json")
	check := func(paused string) (problems, notes []string) {
		body := `{"train_id":"t1",` + paused + `"upstreams":{"Manvi":{"commit":"` + strings.Repeat("1", 40) + `"},"gusset":{"commit":"` + strings.Repeat("2", 40) + `"}}}`
		if err := os.WriteFile(manifest, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		problems = checkPinParity(pinParityOptions{Root: dir, ManifestPath: manifest, Notes: func(n string) { notes = append(notes, n) }})
		return problems, notes
	}
	problems, _ := check("")
	if len(problems) != 2 || !strings.Contains(problems[0], "pins Manvi") || !strings.Contains(problems[1], "pins gusset") {
		t.Fatalf("running train: %q, want both mismatches in a fixed order", problems)
	}
	problems, notes := check(`"paused":true,"pause_reason":"no credentials",`)
	if len(problems) != 0 || !strings.Contains(strings.Join(notes, "\n"), "no credentials") {
		t.Fatalf("paused train: problems %q, notes %q", problems, notes)
	}
}

func TestPinParity_DetectsIndirectSubmoduleDrift(t *testing.T) {
	mixedGoMod := validJarvisGoMod + `
require (
	github.com/bharathvbcr/Manvi/hosttelemetry v0.0.0-20261218000000-79ee911d6211 // indirect
)
`
	dir := makeJarvisFixture(t, validJarvisLock, mixedGoMod)
	problems := checkPinParity(pinParityOptions{Root: dir})
	joined := strings.Join(problems, "\n")
	if !strings.Contains(joined, "Manvi/hosttelemetry") || !strings.Contains(joined, "internal pin conflict") {
		t.Fatalf("expected internal pin conflict for indirect Manvi/hosttelemetry, got: %v", problems)
	}

	alignedGoMod := validJarvisGoMod + `
require (
	github.com/bharathvbcr/Manvi/hosttelemetry v0.0.0-20261219144918-f13549ef90d0 // indirect
)
`
	alignedDir := makeJarvisFixture(t, validJarvisLock, alignedGoMod)
	if problems := checkPinParity(pinParityOptions{Root: alignedDir}); len(problems) != 0 {
		t.Fatalf("expected aligned indirect Manvi/hosttelemetry to pass, got: %v", problems)
	}
}

func TestPinParity_StrictPausedManifestAndAncestryGuardrail(t *testing.T) {
	dir := makeJarvisFixture(t, validJarvisLock, validJarvisGoMod)
	manifest := filepath.Join(dir, "train.json")
	body := `{
  "train_id": "t-paused",
  "paused": true,
  "pause_reason": "incident freeze",
  "upstreams": {
    "DevCouncil": {"repo": "bharathvbcr/DevCouncil", "branch": "main", "commit": "1111111111111111111111111111111111111111"},
    "Manvi": {"repo": "bharathvbcr/Manvi", "branch": "main", "commit": "2222222222222222222222222222222222222222"},
    "gusset": {"repo": "bharathvbcr/gusset", "branch": "main", "commit": "3333333333333333333333333333333333333333"}
  }
}`
	if err := os.WriteFile(manifest, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	allAncestors := func(context.Context, string, string, string) (bool, error) { return true, nil }

	// 1. Strict mode without explicit override fails even if ancestry is valid.
	problems := checkPinParity(pinParityOptions{
		Root:            dir,
		ManifestPath:    manifest,
		StrictManifest:  true,
		AncestryChecker: allAncestors,
	})
	if len(problems) != 1 || !strings.Contains(problems[0], "refusing paused manifest in strict mode") {
		t.Fatalf("strict paused without override: got %q", problems)
	}

	// 2. Strict mode with explicit override passes when all pinned commits are
	// ancestors of their upstream default branches.
	problems = checkPinParity(pinParityOptions{
		Root:                dir,
		ManifestPath:        manifest,
		StrictManifest:      true,
		AllowPausedManifest: true,
		AncestryChecker:     allAncestors,
	})
	if len(problems) != 0 {
		t.Fatalf("strict paused with override and valid ancestry: got %q", problems)
	}

	// 3. Paused manifest STILL fails if any pinned commit is not an ancestor of
	// its upstream default branch (even with AllowPausedManifest).
	problems = checkPinParity(pinParityOptions{
		Root:                dir,
		ManifestPath:        manifest,
		StrictManifest:      true,
		AllowPausedManifest: true,
		AncestryChecker: func(_ context.Context, repo, branch, sha string) (bool, error) {
			if repo == "bharathvbcr/Manvi" {
				return false, nil
			}
			return true, nil
		},
	})
	if len(problems) != 1 || !strings.Contains(problems[0], "ancestry violation: Manvi pin") {
		t.Fatalf("paused manifest with unmerged Manvi commit: got %q", problems)
	}

	// 4. Ancestry lookup errors fail closed.
	problems = checkPinParity(pinParityOptions{
		Root:                dir,
		ManifestPath:        manifest,
		StrictManifest:      true,
		AllowPausedManifest: true,
		AncestryChecker: func(_ context.Context, repo, _ string, _ string) (bool, error) {
			if repo == "bharathvbcr/gusset" {
				return false, errors.New("network timeout")
			}
			return true, nil
		},
	})
	if len(problems) != 1 || !strings.Contains(problems[0], "ancestry check failed for gusset") {
		t.Fatalf("ancestry lookup error: got %q", problems)
	}
}

func TestIsAncestorCompareStatus(t *testing.T) {
	cases := []struct {
		status   string
		behindBy int
		want     bool
	}{
		{"identical", 0, true},
		{"ahead", 0, true},
		{"ahead", 1, false},
		{"behind", 3, false},
		{"diverged", 2, false},
		{"", 0, false},
	}
	for _, tc := range cases {
		if got := isAncestorCompareStatus(tc.status, tc.behindBy); got != tc.want {
			t.Errorf("isAncestorCompareStatus(%q, %d) = %v, want %v", tc.status, tc.behindBy, got, tc.want)
		}
	}
}

func TestParseCompareStatusAndBehind_IgnoresLargeTrailingPayload(t *testing.T) {
	// Even if trailing files array is truncated/huge, status and behind_by
	// are decoded without buffering the rest of the response.
	payload := `{"base_commit":{"sha":"abc"},"status":"ahead","ahead_by":12,"behind_by":0,"files":[{"patch":"` + strings.Repeat("x", 1024)
	status, behind, err := parseCompareStatusAndBehind(strings.NewReader(payload))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if status != "ahead" || behind != 0 {
		t.Fatalf("got (%q, %d), want (ahead, 0)", status, behind)
	}
}
