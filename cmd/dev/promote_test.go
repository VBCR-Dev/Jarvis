package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func makePromoteFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	lockRaw := []byte(validJarvisLock)
	if err := os.WriteFile(filepath.Join(dir, "upstream.lock.json"), lockRaw, 0o644); err != nil {
		t.Fatal(err)
	}
	goModWithIndirect := `module github.com/bharathvbcr/Jarvis

go 1.27.5

require (
	github.com/bharathvbcr/DevCouncil/backend/go_orchestrator v0.0.0-20261219150459-7a38ae6409e9
	github.com/bharathvbcr/Manvi/manvi v0.0.0-20261219144918-f13549ef90d0
	github.com/bharathvbcr/gusset v0.0.4-0.20261205023559-4bf426aeaa18
)

require (
	github.com/bharathvbcr/Manvi/hosttelemetry v0.0.0-20261218000000-000000000000 // indirect
)
`
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(goModWithIndirect), 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(lockRaw)
	ev := map[string]any{
		"schema_version":         1,
		"recorded_date":          "2026-12-19",
		"platform":               "linux/amd64",
		"jarvis_source_revision": strings.Repeat("a", 40),
		"jarvis_source_scope":    "preserved custom field",
		"upstream": map[string]any{
			"manvi":      "f13549ef90d089d9c333ba54a99f6162f90e8cfb",
			"devcouncil": "7a38ae6409e99254fa3d2cd7a2bef97f5f6d8131",
			"gusset":     "4bf426aeaa18a3f70908b87f7385835be553bd9a",
		},
		"files": []any{
			map[string]any{"path": "build/jarvis", "sha256": strings.Repeat("b", 64)},
			map[string]any{"path": "upstream.lock.json", "sha256": hex.EncodeToString(sum[:]), "bytes": len(lockRaw)},
		},
	}
	evRaw, err := json.MarshalIndent(ev, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	evRaw = append(evRaw, '\n')
	if err := os.MkdirAll(filepath.Join(dir, "evidence"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "evidence", "build-verification.json"), evRaw, 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestPromoteTrain_UpdatesAllModulesLockAndEvidence(t *testing.T) {
	dir := makePromoteFixture(t)
	newDC := "14a8fe710f90b4392aa60ba48d9d58b49196d5c6"
	newManvi := "ed7db3a0816791a066611cd3816a3cae0a93cc43"
	newGusset := "4bf426aeaa18a3f70908b87f7385835be553bd9a"

	manifestPath := filepath.Join(dir, "release-train.json")
	manifestJSON := `{
  "schema_version": 1,
  "train_id": "2026-12-31-14a8fe71",
  "paused": false,
  "toolchains": { "go": "1.27.5", "go_toolchain": "go1.27.5" },
  "upstreams": {
    "DevCouncil": { "repo": "bharathvbcr/DevCouncil", "branch": "main", "commit": "` + newDC + `", "pseudo_version": "v0.0.0-20261229030355-14a8fe710f90" },
    "Manvi": { "repo": "bharathvbcr/Manvi", "branch": "main", "commit": "` + newManvi + `", "pseudo_version": "v0.0.0-20261231104032-ed7db3a08167" },
    "gusset": { "repo": "bharathvbcr/gusset", "branch": "main", "commit": "` + newGusset + `", "pseudo_version": "v0.0.4-0.20261205023559-4bf426aeaa18" }
  }
}`
	if err := os.WriteFile(manifestPath, []byte(manifestJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := promoteTrain(context.Background(), promoteTrainOptions{
		Root:         dir,
		ManifestPath: manifestPath,
		SkipTidy:     true,
		AncestryChecker: func(context.Context, string, string, string) (bool, error) {
			return true, nil
		},
		Now: func() time.Time { return time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatalf("promoteTrain failed: %v", err)
	}
	if !res.Changed || res.Skipped || res.TrainID != "2026-12-31-14a8fe71" {
		t.Fatalf("unexpected promoteTrain result: %+v", res)
	}

	goModBytes, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	goMod := string(goModBytes)
	if !strings.Contains(goMod, "github.com/bharathvbcr/Manvi/manvi v0.0.0-20261231104032-ed7db3a08167") {
		t.Fatalf("go.mod missing updated Manvi/manvi:\n%s", goMod)
	}
	if !strings.Contains(goMod, "github.com/bharathvbcr/Manvi/hosttelemetry v0.0.0-20261231104032-ed7db3a08167 // indirect") {
		t.Fatalf("go.mod missing updated Manvi/hosttelemetry (preserving // indirect):\n%s", goMod)
	}

	evBytes, err := os.ReadFile(filepath.Join(dir, "evidence", "build-verification.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(evBytes), `"jarvis_source_scope": "preserved custom field"`) {
		t.Fatalf("evidence/build-verification.json dropped custom fields:\n%s", string(evBytes))
	}
	if err := checkBuildVerificationFreshness(dir); err != nil {
		t.Fatalf("freshness check failed after promotion: %v", err)
	}

	// Second run should be a clean no-op.
	res2, err := promoteTrain(context.Background(), promoteTrainOptions{
		Root:         dir,
		ManifestPath: manifestPath,
		SkipTidy:     true,
		AncestryChecker: func(context.Context, string, string, string) (bool, error) {
			return true, nil
		},
		Now: func() time.Time { return time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatalf("second promoteTrain failed: %v", err)
	}
	if res2.Changed {
		t.Fatalf("expected second promoteTrain to report Changed=false")
	}
}

func TestPromoteTrain_HandlesPausedAndRejectsUnmergedCommit(t *testing.T) {
	dir := makePromoteFixture(t)
	pausedManifest := filepath.Join(dir, "paused.json")
	if err := os.WriteFile(pausedManifest, []byte(`{"train_id":"t-paused","paused":true,"pause_reason":"incident"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := promoteTrain(context.Background(), promoteTrainOptions{
		Root:         dir,
		ManifestPath: pausedManifest,
		SkipTidy:     true,
	}); err == nil || !strings.Contains(err.Error(), "is paused") {
		t.Fatalf("expected paused error without SkipPaused, got %v", err)
	}

	res, err := promoteTrain(context.Background(), promoteTrainOptions{
		Root:         dir,
		ManifestPath: pausedManifest,
		SkipPaused:   true,
		SkipTidy:     true,
	})
	if err != nil || !res.Skipped || res.Changed {
		t.Fatalf("expected clean skip with SkipPaused, got res=%+v err=%v", res, err)
	}

	unmergedManifest := filepath.Join(dir, "unmerged.json")
	manifestJSON := `{
  "train_id": "t-unmerged",
  "paused": false,
  "toolchains": { "go": "1.27.5", "go_toolchain": "go1.27.5" },
  "upstreams": {
    "DevCouncil": { "repo": "bharathvbcr/DevCouncil", "branch": "main", "commit": "14a8fe710f90b4392aa60ba48d9d58b49196d5c6", "pseudo_version": "v0.0.0-20261229030355-14a8fe710f90" },
    "Manvi": { "repo": "bharathvbcr/Manvi", "branch": "main", "commit": "ed7db3a0816791a066611cd3816a3cae0a93cc43", "pseudo_version": "v0.0.0-20261231104032-ed7db3a08167" },
    "gusset": { "repo": "bharathvbcr/gusset", "branch": "main", "commit": "4bf426aeaa18a3f70908b87f7385835be553bd9a", "pseudo_version": "v0.0.4-0.20261205023559-4bf426aeaa18" }
  }
}`
	if err := os.WriteFile(unmergedManifest, []byte(manifestJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = promoteTrain(context.Background(), promoteTrainOptions{
		Root:         dir,
		ManifestPath: unmergedManifest,
		SkipTidy:     true,
		AncestryChecker: func(_ context.Context, repo, _ string, _ string) (bool, error) {
			return repo != "bharathvbcr/Manvi", nil
		},
	})
	if err == nil || !strings.Contains(err.Error(), "ancestry violation: Manvi") {
		t.Fatalf("expected ancestry violation for Manvi, got %v", err)
	}
}
