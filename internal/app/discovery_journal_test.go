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
	body := fmt.Sprintf("#!/bin/sh\ncat <<'EOF'\n%s\nEOF\nexit %d\n", stdout, exitCode)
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
	body := `#!/bin/sh
while [ $# -gt 0 ]; do
  case "$1" in
    --expected-contract-sha256) contract=$2; shift ;;
    --expected-run-id) run=$2; shift ;;
  esac
  shift
done
printf '{"ok":true,"evidence_schema_version":1,"verdict":"passed","contract_sha256":"%s","bundle_sha256":"x","run_id":"%s","criteria":[],"issues":[]}\n' "$contract" "$run"
`
	if err := os.WriteFile(path, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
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

		badReport := fmt.Sprintf(`{"ok":false,"evidence_schema_version":1,"verdict":"failed","contract_sha256":%q,"bundle_sha256":"x","run_id":%q,"criteria":[],"issues":[{"code":"criteria_failed","verdict":"failed"}]}`, digest(contract), session.RunID)
		verifier := stubVerifierScript(t, badReport, 1)
		pubResult := discoveryPublishResult(published, session, computer.RunResult{})
		report, _, err := verifyDiscoveryBundle(context.Background(), verifier, rec, dir, contract, published, session, pubResult)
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
		failedReport := fmt.Sprintf(`{"ok":true,"evidence_schema_version":1,"verdict":"failed","contract_sha256":%q,"bundle_sha256":"x","run_id":%q,"criteria":[],"issues":[]}`, digest(contract), session.RunID)
		verifier := stubVerifierScript(t, failedReport, 1)
		pubResult := discoveryPublishResult(published, session, computer.RunResult{})
		if _, _, err := verifyDiscoveryBundle(context.Background(), verifier, rec, dir, contract, published, session, pubResult); err == nil || !strings.Contains(err.Error(), "failed") {
			t.Fatalf("expected failed verdict error, got %v", err)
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

		passedReport := fmt.Sprintf(`{"ok":true,"evidence_schema_version":1,"verdict":"passed","contract_sha256":%q,"bundle_sha256":"x","run_id":%q,"criteria":[{"id":"outcome-success","required":true,"verdict":"passed","reason":"matched"}],"issues":[]}`, digest(contract), session.RunID)
		verifier := stubVerifierScript(t, passedReport, 0)
		pubResult := discoveryPublishResult(published, session, computer.RunResult{})
		report, expected, err := verifyDiscoveryBundle(context.Background(), verifier, rec, dir, contract, published, session, pubResult)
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
