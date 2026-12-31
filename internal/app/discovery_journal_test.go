package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bharathvbcr/Jarvis/internal/evidence"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func testDiscoverySetup(t *testing.T) (tenantBinding, []byte, computer.Session, *Recorder, string) {
	t.Helper()
	bankApp, err := New(context.Background(), Config{Root: "../.."})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { bankApp.Close() })
	binding, err := bankApp.profile("north")
	if err != nil {
		t.Fatal(err)
	}
	contract, err := defaultDiscoveryContract()
	if err != nil {
		t.Fatal(err)
	}
	session := computer.Session{ID: "desktop-1", RunID: "run-disc", Epoch: 1}
	dir := filepath.Join(t.TempDir(), "evidence")
	rec, err := newDiscoveryRecorder(dir, binding, contract, session, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rec.file.Close() })
	return binding, contract, session, rec, dir
}

func TestDiscoveryActionAdmissionIsDurableBeforeReturning(t *testing.T) {
	_, _, _, rec, dir := testDiscoverySetup(t)
	a := &App{}
	e := &runEntry{view: RunView{RunID: "run-disc", EvidenceDir: dir}}
	sink := a.discoverySink(rec, e)
	if err := sink(computer.Record{Kind: "action_started", ActionID: "run-disc:confirm", Epoch: 3}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"action_started"`) || !strings.Contains(string(raw), `"run-disc:confirm"`) {
		t.Fatalf("discovery admitted input without a durable journal record: %q", raw)
	}
}

func TestDiscoveryFramesAreDurableAndJournalFailureBlocksAdmission(t *testing.T) {
	_, _, session, rec, dir := testDiscoverySetup(t)
	e := &runEntry{view: RunView{RunID: session.RunID, EvidenceDir: dir}}
	s, p, _, o := reconciliationFixture(t)
	o.CapturedAtMillis = 1
	o.TreeAtMillis = 1
	safe, err := computer.Sanitize(o, p)
	if err != nil {
		t.Fatal(err)
	}
	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	a.runs[session.RunID] = e
	sink := a.discoverySink(rec, e)
	if err = sink(computer.Record{Kind: "observation", Stage: "discovery_capture", Epoch: s.Epoch, Observation: &safe}); err != nil {
		t.Fatal(err)
	}
	frame, err := a.frame(context.Background(), session.RunID, "after")
	if err != nil || frame.Screenshot.Base64 == "" {
		t.Fatalf("discovery frame unavailable: %v", err)
	}
	// Finishing without capability_publish still closes the recorder and writes bundle.json + sidecars.
	if err = rec.Finish(computer.RunResult{State: workflow.State{Phase: workflow.Failed}, Error: "ended without publish"}, nil); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"binding.json", "policy.json", "policy.sha256", "contract.json", "capability.json", "bundle.json"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("missing discovery evidence file %s: %v", name, err)
		}
	}
	raw, err := os.ReadFile(filepath.Join(dir, "bundle.json"))
	if err != nil {
		t.Fatal(err)
	}
	var bundle evidence.Bundle
	if err = json.Unmarshal(raw, &bundle); err != nil {
		t.Fatal(err)
	}
	if bundle.JournalComplete {
		t.Fatal("failed/unpublished discovery run marked journal_complete=true")
	}
	// dc-evidence refuses a whole bundle over a null list, or over an observation
	// that names no recorded action. A frame seen before the first action stays
	// an artifact only.
	if strings.Contains(string(raw), ": null") {
		t.Fatalf("bundle has a null list:\n%s", raw)
	}
	if len(bundle.Observations) != 0 || len(bundle.Artifacts) != 2 {
		t.Fatalf("unexpected discovery bundle observations/artifacts: obs=%d artifacts=%d", len(bundle.Observations), len(bundle.Artifacts))
	}
	for _, artifact := range bundle.Artifacts {
		b, err := os.ReadFile(filepath.Join(dir, artifact.Path))
		if err != nil {
			t.Fatal(err)
		}
		if digest(b) != artifact.SHA256 {
			t.Fatal("unbound discovery artifact")
		}
	}
	before := len(e.view.Records)
	if err = sink(computer.Record{Kind: "action_started", ActionID: "later"}); err == nil || len(e.view.Records) != before {
		t.Fatal("closed journal allowed another input admission")
	}
}

func stubVerifierScript(t *testing.T, stdout string, exitCode int) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell stub verifier requires unix")
	}
	path := filepath.Join(t.TempDir(), "dcverify")
	// BUNDLE_SHA in stdout becomes the digest of the bundle the stub was given,
	// as a real verifier reports it.
	body := fmt.Sprintf(`#!/bin/sh
while [ $# -gt 0 ]; do
  case "$1" in --bundle) bundle=$2; shift ;; esac
  shift
done
if command -v sha256sum >/dev/null 2>&1; then
  sum=$(sha256sum "$bundle" | awk '{print $1}')
else
  sum=$(shasum -a 256 "$bundle" | awk '{print $1}')
fi
sed "s/BUNDLE_SHA/$sum/" <<'EOF'
%s
EOF
exit %d
`, stdout, exitCode)
	if err := os.WriteFile(path, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

// passingVerifier accepts whatever run and contract it is asked about, so a
// whole discovery can publish. JARVIS_TEST_DCVERIFY names a real dcverify to use
// instead, which also checks the bundle the discovery wrote.
func passingVerifier(t *testing.T) string {
	t.Helper()
	if real := os.Getenv("JARVIS_TEST_DCVERIFY"); real != "" {
		return real
	}
	if runtime.GOOS == "windows" {
		t.Skip("shell stub verifier requires unix")
	}
	path := filepath.Join(t.TempDir(), "dcverify")
	// The default discovery contract requires this one criterion, and the
	// held-out lock refuses a passed report that leaves a required one out.
	writeStubVerifierFor(t, path, "outcome-success")
	return path
}

// useVerifier replaces an App's verifier the way New would have pinned it.
func useVerifier(t *testing.T, a *App, path string) {
	t.Helper()
	sum, err := hashRegularFile(path, 64<<20)
	if err != nil {
		t.Fatal(err)
	}
	a.cfg.Verifier, a.verifierSHA256 = path, sum
}

func testDiscoveryLock(t *testing.T, verifier, dir string) discoveryLock {
	t.Helper()
	sum, err := hashRegularFile(verifier, 64<<20)
	if err != nil {
		t.Fatal(err)
	}
	policy, err := os.ReadFile(filepath.Join(dir, "policy.json"))
	if err != nil {
		t.Fatal(err)
	}
	return discoveryLock{Verifier: verifier, VerifierSHA256: sum, PolicySHA256: digest(policy)}
}

func TestDiscoveryVerificationGatesCatalogPublication(t *testing.T) {
	capRaw, err := os.ReadFile("../../examples/balance.json")
	if err != nil {
		t.Fatal(err)
	}
	published, err := workflow.Compile(capRaw)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("blocks_when_report_ok_false", func(t *testing.T) {
		_, contract, session, rec, dir := testDiscoverySetup(t)
		catalogRoot := t.TempDir()
		a, err := New(context.Background(), Config{Root: catalogRoot})
		if err != nil {
			t.Fatal(err)
		}
		defer a.Close()

		badReport := fmt.Sprintf(`{"ok":false,"evidence_schema_version":1,"verdict":"failed","contract_sha256":%q,"bundle_sha256":"BUNDLE_SHA","run_id":%q,"criteria":[],"issues":[{"code":"criteria_failed","verdict":"failed"}]}`, digest(contract), session.RunID)
		verifier := stubVerifierScript(t, badReport, 1)
		pubResult := discoveryPublishResult(published, session, computer.RunResult{})
		report, _, _, err := verifyDiscoveryBundle(context.Background(), testDiscoveryLock(t, verifier, dir), rec, dir, contract, published, session, pubResult)
		if err == nil {
			t.Fatalf("expected verification error when report.OK=false, got report=%+v", report)
		}
		if _, statErr := os.Stat(filepath.Join(dir, "verification.json")); statErr != nil {
			t.Fatalf("verification.json was not written: %v", statErr)
		}
		// Simulate capability_publish gating: do not call Catalog().Put when err != nil.
		if entries, listErr := a.Catalog().List(); listErr != nil || len(entries) != 0 {
			t.Fatalf("catalog should remain empty after failed verification: entries=%+v err=%v", entries, listErr)
		}
	})

	t.Run("blocks_when_verdict_failed", func(t *testing.T) {
		_, contract, session, rec, dir := testDiscoverySetup(t)
		failedReport := fmt.Sprintf(`{"ok":true,"evidence_schema_version":1,"verdict":"failed","contract_sha256":%q,"bundle_sha256":"BUNDLE_SHA","run_id":%q,"criteria":[],"issues":[]}`, digest(contract), session.RunID)
		verifier := stubVerifierScript(t, failedReport, 1)
		pubResult := discoveryPublishResult(published, session, computer.RunResult{})
		if _, _, _, err := verifyDiscoveryBundle(context.Background(), testDiscoveryLock(t, verifier, dir), rec, dir, contract, published, session, pubResult); err == nil || !strings.Contains(err.Error(), "failed") {
			t.Fatalf("expected failed verdict error, got %v", err)
		}
	})

	t.Run("blocks_when_verifier_or_policy_changed_since_admission", func(t *testing.T) {
		for name, tamper := range map[string]func(t *testing.T, lock *discoveryLock, dir string){
			"verifier": func(t *testing.T, lock *discoveryLock, _ string) {
				raw, err := os.ReadFile(lock.Verifier)
				if err != nil {
					t.Fatal(err)
				}
				if err = os.WriteFile(lock.Verifier, append(raw, "# swapped\n"...), 0o700); err != nil {
					t.Fatal(err)
				}
			},
			"policy": func(t *testing.T, _ *discoveryLock, dir string) {
				if err := os.WriteFile(filepath.Join(dir, "policy.json"), []byte(`{}`), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			"unpinned": func(_ *testing.T, lock *discoveryLock, _ string) { lock.VerifierSHA256 = "" },
		} {
			t.Run(name, func(t *testing.T) {
				_, contract, session, rec, dir := testDiscoverySetup(t)
				verifier := filepath.Join(t.TempDir(), "dcverify")
				writeStubVerifierFor(t, verifier, "outcome-success")
				lock := testDiscoveryLock(t, verifier, dir)
				tamper(t, &lock, dir)
				if _, _, _, err := verifyDiscoveryBundle(context.Background(), lock, rec, dir, contract, published, session, discoveryPublishResult(published, session, computer.RunResult{})); err == nil || !strings.Contains(err.Error(), "held-out") {
					t.Fatalf("tampered evidence was accepted: %v", err)
				}
			})
		}
	})

	t.Run("allows_publication_when_passed", func(t *testing.T) {
		_, contract, session, rec, dir := testDiscoverySetup(t)
		catalogRoot := t.TempDir()
		a, err := New(context.Background(), Config{Root: catalogRoot})
		if err != nil {
			t.Fatal(err)
		}
		defer a.Close()

		// Always the stub: this bundle holds no actions, which a real verifier
		// calls incomplete.
		verifier := filepath.Join(t.TempDir(), "dcverify")
		writeStubVerifierFor(t, verifier, "outcome-success")
		pubResult := discoveryPublishResult(published, session, computer.RunResult{})
		report, expected, _, err := verifyDiscoveryBundle(context.Background(), testDiscoveryLock(t, verifier, dir), rec, dir, contract, published, session, pubResult)
		if err != nil {
			t.Fatalf("verifyDiscoveryBundle failed: %v", err)
		}
		if !report.OK || report.Verdict != "passed" {
			t.Fatalf("unexpected report: %+v", report)
		}
		if expected.CapabilitySHA256 != published.Digest() {
			t.Fatalf("expected capability digest = %q, want %q", expected.CapabilitySHA256, published.Digest())
		}
		if _, err := a.Catalog().Put(published); err != nil {
			t.Fatalf("Catalog().Put failed after passing verification: %v", err)
		}
		// Verify bundle.json reflects the published capability digest and success outcome.
		bundleRaw, err := os.ReadFile(filepath.Join(dir, "bundle.json"))
		if err != nil {
			t.Fatal(err)
		}
		var bundle evidence.Bundle
		if err := json.Unmarshal(bundleRaw, &bundle); err != nil {
			t.Fatal(err)
		}
		if bundle.CapabilitySHA256 != published.Digest() || !bundle.JournalComplete || bundle.Outcome == nil || bundle.Outcome.ID != "success" {
			t.Fatalf("unexpected published bundle: %+v", bundle)
		}
		if _, err := os.Stat(filepath.Join(dir, "verification.json")); err != nil {
			t.Fatalf("verification.json missing: %v", err)
		}
	})
}
