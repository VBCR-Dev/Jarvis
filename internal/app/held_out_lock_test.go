package app

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/evidence"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/serve"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func writeStubVerifier(t *testing.T, path string) string {
	t.Helper()
	return writeStubVerifierFor(t, path, "balance")
}

// writeStubVerifierFor writes a verifier that passes exactly one criterion.
func writeStubVerifierFor(t *testing.T, path, criterion string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stub verifier")
	}
	// Portable POSIX shell stub that parses dcverify flags, hashes the actual
	// bundle file, and prints a valid passed evidence.Report JSON document.
	script := `#!/bin/sh
set -eu
BUNDLE=""
CONTRACT_SHA=""
RUN_ID=""
while [ $# -gt 0 ]; do
  case "$1" in
    --bundle) BUNDLE="$2"; shift 2 ;;
    --expected-contract-sha256) CONTRACT_SHA="$2"; shift 2 ;;
    --expected-run-id) RUN_ID="$2"; shift 2 ;;
    *) shift ;;
  esac
done
if command -v sha256sum >/dev/null 2>&1; then
  BUNDLE_SHA=$(sha256sum "$BUNDLE" | awk '{print $1}')
else
  BUNDLE_SHA=$(shasum -a 256 "$BUNDLE" | awk '{print $1}')
fi
printf '{"ok":true,"evidence_schema_version":1,"verdict":"passed","contract_sha256":"%s","bundle_sha256":"%s","run_id":"%s","criteria":[{"id":"balance","required":true,"verdict":"passed","reason":"ok"}],"issues":[]}\n' "$CONTRACT_SHA" "$BUNDLE_SHA" "$RUN_ID"
`
	script = strings.Replace(script, `"id":"balance"`, `"id":"`+criterion+`"`, 1)
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return digest([]byte(script))
}

func heldOutTestApp(t *testing.T, cfgOverride func(*Config)) (*App, StartRequest, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stub verifier")
	}
	t.Setenv("JARVIS_DIAGNOSTIC_BROKER", "1")
	root := t.TempDir()
	for _, dir := range []string{"profiles", "policies"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	profile := Profile{
		SchemaVersion:   1,
		Application:     "jarvis-bank",
		Policy:          "jarvis-bank",
		Tenant:          "north",
		Platforms:       []string{runtime.GOOS},
		WindowTitle:     "Diagnostic bank",
		ReadOnlyTargets: []computer.Selector{{Name: "Balance", Role: "text_field"}},
	}
	raw, err := json.Marshal(profile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "profiles", "north.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	policy := PolicyDocument{
		SchemaVersion:      1,
		Application:        "jarvis-bank",
		Windows:            []string{"Diagnostic bank"},
		EditableFields:     []PolicySelector{{Name: "Member ID", Role: "text_field"}},
		ReadOnlyTargets:    []PolicySelector{{Name: "Balance", Role: "text_field"}},
		PermittedStepKinds: []string{"extract"},
		PermittedEffects:   []string{"read"},
		SensitiveTargets:   []PolicySelector{{Name: "Member ID", Role: "text_field"}},
	}
	policyRaw, err := json.Marshal(policy)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "policies", "jarvis-bank.json"), policyRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	capDoc := workflow.Capability{
		SchemaVersion: 1,
		ID:            "probe",
		Revision:      "1",
		Application:   "jarvis-bank",
		Targets:       map[string]workflow.Selector{"balance": {Name: "Balance", Role: "text_field"}},
		Limits:        workflow.DefaultLimits(),
		Steps:         []workflow.Step{{ID: "balance", Kind: "extract", Target: "balance", Effect: "read", Output: "balance", OutputType: "money", Currency: "USD"}},
	}
	capRaw, err := json.Marshal(capDoc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "capability.json"), capRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	contractRaw := []byte(`{"schema_version":1,"id":"test","criteria":[{"id":"balance","fact":"balance_minor","required":true,"predicate":{"op":"exists"}}]}`)
	if err := os.WriteFile(filepath.Join(root, "contract.json"), contractRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	verifierPath := filepath.Join(root, "dcverify")
	writeStubVerifier(t, verifierPath)

	cfg := Config{Root: root, Broker: os.Args[0], Verifier: verifierPath}
	if cfgOverride != nil {
		cfgOverride(&cfg)
	}
	a, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := a.Close(); err != nil {
			t.Error(err)
		}
	})
	req := StartRequest{CapabilityPath: "capability.json", ContractPath: "contract.json", Tenant: "north", PID: 1}
	return a, req, verifierPath
}

func invokeEvidenceVerifyRPC(t *testing.T, a *App, runID string) JobView {
	t.Helper()
	var out bytes.Buffer
	reqLine, err := json.Marshal(map[string]any{
		"id":     "1",
		"op":     "jarvis.evidence.verify",
		"params": map[string]any{"run_id": runID},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := serve.New(&out, serve.Options{HardRules: true, Modules: []serve.Module{a}})
	if err := srv.Serve(context.Background(), bytes.NewReader(append(reqLine, '\n'))); err != nil {
		t.Fatal(err)
	}
	var env struct {
		OK     bool            `json:"ok"`
		Result json.RawMessage `json:"result"`
		Error  *serve.Error    `json:"error"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &env); err != nil {
		t.Fatalf("decode RPC response: %v (%s)", err, out.String())
	}
	if !env.OK {
		t.Fatalf("jarvis.evidence.verify admission failed: %+v", env.Error)
	}
	var initial JobView
	if err := json.Unmarshal(env.Result, &initial); err != nil {
		t.Fatalf("decode JobView: %v", err)
	}
	return awaitJob(t, &a.jobs, initial.JobID)
}

func TestAppNewValidatesExplicitVerifierSHA256(t *testing.T) {
	if _, err := New(context.Background(), Config{Root: t.TempDir(), VerifierSHA256: "not-a-sha"}); err == nil {
		t.Fatal("expected malformed VerifierSHA256 to be rejected")
	}
}

func TestHeldOutLockEnforcedForPostRunAndRPCVerify(t *testing.T) {
	t.Run("clean_run_and_rpc_pass_then_mutated_dcverify_and_policy_fail_rpc", func(t *testing.T) {
		a, req, verifierPath := heldOutTestApp(t, nil)
		id, err := a.Start(req)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		view, err := a.Wait(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if view.Error != "" || view.Report == nil || view.Report.Verdict != "passed" {
			t.Fatalf("expected clean run to pass held-out verification, got error=%q report=%+v", view.Error, view.Report)
		}

		// Clean RPC call passes and returns backward-compatible evidence.Report JSON.
		job := invokeEvidenceVerifyRPC(t, a, id)
		if job.Status != "succeeded" {
			t.Fatalf("expected clean jarvis.evidence.verify RPC to succeed, got %+v", job)
		}
		var rep evidence.Report
		if err := json.Unmarshal(job.Result, &rep); err != nil || rep.Verdict != "passed" || rep.RunID != id {
			t.Fatalf("unexpected RPC evidence.Report: err=%v rep=%+v", err, rep)
		}

		// Mutate policy.json on disk -> RPC jarvis.evidence.verify must fail closed.
		policyPath := filepath.Join(view.EvidenceDir, "policy.json")
		origPolicy, err := os.ReadFile(policyPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(policyPath, append(origPolicy, []byte(" ")...), 0o600); err != nil {
			t.Fatal(err)
		}
		polJob := invokeEvidenceVerifyRPC(t, a, id)
		if polJob.Status != "failed" || !strings.Contains(polJob.Error, "policy") {
			t.Fatalf("expected mutated policy.json to fail jarvis.evidence.verify RPC, got %+v", polJob)
		}
		if err := os.WriteFile(policyPath, origPolicy, 0o600); err != nil {
			t.Fatal(err)
		}

		// Mutate dcverify binary on disk -> RPC jarvis.evidence.verify must fail closed.
		origVerifier, err := os.ReadFile(verifierPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(verifierPath, append(origVerifier, []byte("# mutated\n")...), 0o700); err != nil {
			t.Fatal(err)
		}
		binJob := invokeEvidenceVerifyRPC(t, a, id)
		if binJob.Status != "failed" || !strings.Contains(binJob.Error, "verifier binary sha256") {
			t.Fatalf("expected mutated dcverify to fail jarvis.evidence.verify RPC, got %+v", binJob)
		}
	})

	t.Run("mutated_dcverify_after_startup_fails_post_run_and_rpc", func(t *testing.T) {
		a, req, verifierPath := heldOutTestApp(t, nil)
		// Mutate dcverify after App.New pinned its digest.
		orig, err := os.ReadFile(verifierPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(verifierPath, append(orig, []byte("# tampered-after-startup\n")...), 0o700); err != nil {
			t.Fatal(err)
		}
		id, err := a.Start(req)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		view, err := a.Wait(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if view.Report != nil || !strings.Contains(view.Error, "verifier binary sha256") {
			t.Fatalf("expected post-run verification to fail on tampered dcverify, got error=%q report=%+v", view.Error, view.Report)
		}
		job := invokeEvidenceVerifyRPC(t, a, id)
		if job.Status != "failed" || !strings.Contains(job.Error, "verifier binary sha256") {
			t.Fatalf("expected RPC verify to fail on tampered dcverify, got %+v", job)
		}
	})

	t.Run("mutated_policy_json_after_admission_fails_post_run_and_rpc", func(t *testing.T) {
		a, req, _ := heldOutTestApp(t, nil)
		t.Setenv("JARVIS_DIAGNOSTIC_LOG", filepath.Join(t.TempDir(), "ops.log"))
		id, err := a.Start(req)
		if err != nil {
			t.Fatal(err)
		}
		// Wait until policy.json is written during run admission, then mutate it
		// before verification (or mutate via explicit entry lock verification).
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		view, err := a.Wait(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if view.Error != "" {
			t.Fatalf("unexpected run error before mutation: %s", view.Error)
		}
		// Now verify that mutating policy.json during a run (simulated by
		// replacing policy.json before post-run VerifyAgainstHeldOutLock via
		// the entry's expected+lock) fails both direct verification and RPC.
		policyPath := filepath.Join(view.EvidenceDir, "policy.json")
		if err := os.WriteFile(policyPath, []byte(`{"tampered":true}`), 0o600); err != nil {
			t.Fatal(err)
		}
		entry, err := a.entry(id)
		if err != nil {
			t.Fatal(err)
		}
		entry.mu.Lock()
		expected, lock := entry.expected, entry.lock
		entry.mu.Unlock()
		if _, err := evidence.VerifyAgainstHeldOutLock(ctx, expected, lock); err == nil || !strings.Contains(err.Error(), "policy") {
			t.Fatalf("expected post-run VerifyAgainstHeldOutLock to reject mutated policy.json, got %v", err)
		}
		job := invokeEvidenceVerifyRPC(t, a, id)
		if job.Status != "failed" || !strings.Contains(job.Error, "policy") {
			t.Fatalf("expected RPC verify to reject mutated policy.json, got %+v", job)
		}
	})

	t.Run("explicit_mismatched_config_verifier_sha256_fails_verification", func(t *testing.T) {
		a, req, _ := heldOutTestApp(t, func(cfg *Config) {
			cfg.VerifierSHA256 = strings.Repeat("0", 64)
		})
		id, err := a.Start(req)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		view, err := a.Wait(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if view.Report != nil || !strings.Contains(view.Error, "verifier binary sha256") {
			t.Fatalf("expected mismatched Config.VerifierSHA256 to fail post-run verification, got error=%q report=%+v", view.Error, view.Report)
		}
	})
}
