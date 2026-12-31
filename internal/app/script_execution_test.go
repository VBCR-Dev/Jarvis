//go:build !windows

package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/evidence"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func decodeAndValidatePolicy(raw []byte) (PolicyDocument, string, error) {
	var p PolicyDocument
	if err := workflow.DecodeStrict(raw, &p); err != nil {
		return p, "", err
	}
	if err := p.validate(); err != nil {
		return p, "", err
	}
	return p, PolicySHA256(raw), nil
}

func TestPolicySchemaV1AndV2Validation(t *testing.T) {
	root := t.TempDir()

	// Schema v1 GUI policy remains valid without script_policy.
	v1Raw := []byte(`{
		"schema_version": 1,
		"application": "demo-app",
		"windows": ["Demo"],
		"editable_fields": [],
		"read_only_targets": [],
		"permitted_step_kinds": ["extract"],
		"permitted_effects": ["read"],
		"sensitive_targets": [],
		"unattended_change": false
	}`)
	v1Doc, _, err := decodeAndValidatePolicy(v1Raw)
	if err != nil {
		t.Fatalf("schema v1 policy rejected: %v", err)
	}
	if v1Doc.SchemaVersion != 1 || v1Doc.ScriptPolicy != nil {
		t.Fatalf("unexpected v1 doc: %+v", v1Doc)
	}

	// Schema v1 must reject script_policy.
	v1WithScript := []byte(`{
		"schema_version": 1,
		"application": "demo-app",
		"windows": ["Demo"],
		"editable_fields": [],
		"read_only_targets": [],
		"permitted_step_kinds": ["extract"],
		"permitted_effects": ["read"],
		"sensitive_targets": [],
		"script_policy": {
			"allowed_binaries": ["echo"],
			"allowed_roots": ["` + root + `"]
		}
	}`)
	if _, _, err := decodeAndValidatePolicy(v1WithScript); err == nil {
		t.Fatal("schema v1 with script_policy should fail")
	}

	// Schema v2 with valid script_policy succeeds.
	v2Raw := []byte(`{
		"schema_version": 2,
		"application": "demo-app",
		"windows": ["Demo"],
		"editable_fields": [],
		"read_only_targets": [],
		"permitted_step_kinds": ["extract", "run_command", "run_applescript", "run_browser_script"],
		"permitted_effects": ["read", "change"],
		"sensitive_targets": [],
		"unattended_change": false,
		"script_policy": {
			"allowed_binaries": ["echo", "env"],
			"allowed_argv_patterns": ["hello*"],
			"allowed_roots": ["` + root + `"],
			"allowed_env_keys": ["JARVIS_TEST_SAFE"],
			"allowed_browser_origins": ["https://app.example.com"],
			"max_output_bytes": 4096,
			"timeout_seconds": 15
		}
	}`)
	v2Doc, _, err := decodeAndValidatePolicy(v2Raw)
	if err != nil {
		t.Fatalf("valid schema v2 policy rejected: %v", err)
	}
	if v2Doc.ScriptPolicy == nil || len(v2Doc.ScriptPolicy.AllowedBinaries) != 2 {
		t.Fatalf("unexpected v2 script_policy: %+v", v2Doc.ScriptPolicy)
	}

	// Schema v2 fail-closed cases.
	badCases := map[string]ScriptPolicy{
		"empty allowed_binaries": {
			AllowedBinaries: []string{},
			AllowedRoots:    []string{root},
		},
		"wildcard binary": {
			AllowedBinaries: []string{"*"},
			AllowedRoots:    []string{root},
		},
		"glob binary": {
			AllowedBinaries: []string{"git*"},
			AllowedRoots:    []string{root},
		},
		"withheld env key ANTHROPIC_API_KEY": {
			AllowedBinaries: []string{"echo"},
			AllowedRoots:    []string{root},
			AllowedEnvKeys:  []string{"ANTHROPIC_API_KEY"},
		},
		"withheld env key GEMINI_API_KEY": {
			AllowedBinaries: []string{"echo"},
			AllowedRoots:    []string{root},
			AllowedEnvKeys:  []string{"GEMINI_API_KEY"},
		},
		"relative root": {
			AllowedBinaries: []string{"echo"},
			AllowedRoots:    []string{"relative/dir"},
		},
		"filesystem root": {
			AllowedBinaries: []string{"echo"},
			AllowedRoots:    []string{"/"},
		},
		"wildcard browser origin": {
			AllowedBinaries:       []string{"echo"},
			AllowedRoots:          []string{root},
			AllowedBrowserOrigins: []string{"*"},
		},
		"file scheme browser origin": {
			AllowedBinaries:       []string{"echo"},
			AllowedRoots:          []string{root},
			AllowedBrowserOrigins: []string{"file:///etc/passwd"},
		},
		"browser origin with path": {
			AllowedBinaries:       []string{"echo"},
			AllowedRoots:          []string{root},
			AllowedBrowserOrigins: []string{"https://app.example.com/admin"},
		},
		"wildcard argv pattern": {
			AllowedBinaries:     []string{"echo"},
			AllowedRoots:        []string{root},
			AllowedArgvPatterns: []string{"*"},
		},
	}
	for name, sp := range badCases {
		t.Run(name, func(t *testing.T) {
			doc := PolicyDocument{
				SchemaVersion:      2,
				Application:        "demo-app",
				Windows:            []string{"Demo"},
				PermittedStepKinds: []string{"run_command"},
				PermittedEffects:   []string{"read"},
				ScriptPolicy:       &sp,
			}
			raw, err := json.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := decodeAndValidatePolicy(raw); err == nil {
				t.Fatalf("case %q: expected validation failure, got nil", name)
			}
		})
	}
}

func TestProfileAndOverlayScriptPolicyNarrowingOnly(t *testing.T) {
	baseRoot := t.TempDir()
	subRoot := filepath.Join(baseRoot, "sub")
	if err := os.MkdirAll(subRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	otherRoot := t.TempDir()

	base := &ScriptPolicy{
		AllowedBinaries:       []string{"echo", "env", "git"},
		AllowedRoots:          []string{baseRoot},
		AllowedEnvKeys:        []string{"JARVIS_A", "JARVIS_B"},
		AllowedBrowserOrigins: []string{"https://app.example.com", "https://docs.example.com"},
		MaxOutputBytes:        8192,
		TimeoutSeconds:        30,
	}

	// Narrowing succeeds.
	narrowed := &ScriptPolicy{
		AllowedBinaries:       []string{"echo"},
		AllowedRoots:          []string{subRoot},
		AllowedEnvKeys:        []string{"JARVIS_A"},
		AllowedBrowserOrigins: []string{"https://app.example.com"},
		MaxOutputBytes:        4096,
		TimeoutSeconds:        15,
	}
	if _, err := narrowScriptPolicy(base, narrowed.narrowing()); err != nil {
		t.Fatalf("valid narrowing rejected: %v", err)
	}

	// Overlay narrowing succeeds.
	narrowOverlay := &workflow.ScriptPolicyOverlay{
		AllowedBinaries:       []string{"echo"},
		AllowedRoots:          []string{subRoot},
		AllowedEnvKeys:        []string{"JARVIS_A"},
		AllowedBrowserOrigins: []string{"https://app.example.com"},
		MaxOutputBytes:        2048,
		TimeoutSeconds:        10,
	}
	if _, err := narrowScriptPolicy(base, overlayNarrowing(*narrowOverlay)); err != nil {
		t.Fatalf("valid overlay narrowing rejected: %v", err)
	}

	// Widening cases must fail closed.
	widenCases := map[string]*ScriptPolicy{
		"widen binary": {
			AllowedBinaries: []string{"echo", "curl"},
			AllowedRoots:    []string{subRoot},
		},
		"widen root": {
			AllowedBinaries: []string{"echo"},
			AllowedRoots:    []string{otherRoot},
		},
		"widen env key": {
			AllowedBinaries: []string{"echo"},
			AllowedRoots:    []string{subRoot},
			AllowedEnvKeys:  []string{"JARVIS_A", "JARVIS_EXTRA"},
		},
		"widen browser origin": {
			AllowedBinaries:       []string{"echo"},
			AllowedRoots:          []string{subRoot},
			AllowedBrowserOrigins: []string{"https://evil.example.com"},
		},
		"widen max_output_bytes": {
			AllowedBinaries: []string{"echo"},
			AllowedRoots:    []string{subRoot},
			MaxOutputBytes:  16384,
		},
		"widen timeout_seconds": {
			AllowedBinaries: []string{"echo"},
			AllowedRoots:    []string{subRoot},
			TimeoutSeconds:  60,
		},
	}
	for name, candidate := range widenCases {
		t.Run(name, func(t *testing.T) {
			if _, err := narrowScriptPolicy(base, candidate.narrowing()); err == nil {
				t.Fatalf("case %q: widening should be rejected", name)
			}
		})
	}

	// Widening when base has no script_policy must fail closed.
	if _, err := narrowScriptPolicy(nil, narrowed.narrowing()); err == nil {
		t.Fatal("profile introducing script_policy when base has none should fail")
	}
}

func TestServeCommandGateAndScriptRunnerEndToEnd(t *testing.T) {
	root := t.TempDir()
	binding := tenantBinding{
		Policy: PolicyDocument{
			SchemaVersion:      2,
			Application:        "demo-app",
			Windows:            []string{"Demo"},
			PermittedStepKinds: []string{"run_command"},
			PermittedEffects:   []string{"read", "change"},
			UnattendedChange:   false,
			ScriptPolicy: &ScriptPolicy{
				AllowedBinaries: []string{"env", "echo"},
				AllowedRoots:    []string{root},
				AllowedEnvKeys:  []string{"JARVIS_ALLOWED_VAR"},
				MaxOutputBytes:  4096,
				TimeoutSeconds:  10,
			},
		},
	}
	runner := binding.Policy.newScriptRunner()
	if runner == nil {
		t.Fatal("expected non-nil ScriptRunner for schema v2 policy")
	}

	t.Setenv("JARVIS_ALLOWED_VAR", "safe-value-123")
	t.Setenv("JARVIS_UNLISTED_SECRET", "must-not-leak")
	t.Setenv("LD_PRELOAD", "/tmp/nonexistent-evil.so")

	// Allowlisted read command runs in bound root with scrubbed env.
	allowStep := workflow.Step{
		ID:      "env_check",
		Kind:    "run_command",
		Effect:  "read",
		Command: "env",
		Root:    root,
		EnvKeys: []string{"JARVIS_ALLOWED_VAR"},
	}
	decision, checkRec := runner.Check(context.Background(), allowStep, computer.PrivacyPolicy{})
	if decision != computer.SafetyAllow {
		t.Fatalf("decision=%q, want allow (record=%+v)", decision, checkRec)
	}
	execRec, err := runner.Execute(context.Background(), allowStep, computer.PrivacyPolicy{})
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	out := string(execRec.Stdout)
	if execRec.ExitCode != 0 || execRec.ArgvSHA256 == "" || execRec.StdoutSHA256 == "" {
		t.Fatalf("unexpected exec record: %+v", execRec)
	}
	if !strings.Contains(out, "JARVIS_ALLOWED_VAR=safe-value-123") {
		t.Fatalf("allowlisted env var missing from stdout: %q", out)
	}
	if strings.Contains(out, "JARVIS_UNLISTED_SECRET") || strings.Contains(out, "LD_PRELOAD") {
		t.Fatalf("non-allowlisted/withheld env leaked into child: %q", out)
	}

	// Hard denials must block before subprocess spawn.
	deniedSteps := map[string]workflow.Step{
		"unlisted binary": {
			ID:      "deny_unlisted",
			Kind:    "run_command",
			Effect:  "read",
			Command: "cat",
			Argv:    []string{"/etc/hosts"},
			Root:    root,
		},
		"shell substitution": {
			ID:      "deny_subst",
			Kind:    "run_command",
			Effect:  "read",
			Command: "echo",
			Argv:    []string{"$(whoami)"},
			Root:    root,
		},
		"unreadable shell syntax": {
			ID:      "deny_unreadable",
			Kind:    "run_command",
			Effect:  "read",
			Command: "echo",
			Argv:    []string{"$(unclosed"},
			Root:    root,
		},
		"credential redirect to .env": {
			ID:      "deny_dotenv",
			Kind:    "run_command",
			Effect:  "read",
			Command: "echo",
			Argv:    []string{"SECRET=1", ">", ".env"},
			Root:    root,
		},
	}
	for name, step := range deniedSteps {
		t.Run(name, func(t *testing.T) {
			dec, rec := runner.Check(context.Background(), step, computer.PrivacyPolicy{})
			if dec != computer.SafetyDeny {
				t.Fatalf("case %q: decision=%q, want deny (record=%+v)", name, dec, rec)
			}
			if _, statErr := os.Stat(filepath.Join(root, ".env")); statErr == nil {
				t.Fatal(".env file was created despite denial")
			}
		})
	}
}

func TestScriptChangeEffectApprovalAndAgentRefusal(t *testing.T) {
	root := t.TempDir()

	// Verify one-shot `jarvis call` agents are refused from approving or starting runs.
	a, err := New(context.Background(), Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	approveErr := a.AdmitAgent("jarvis.run.control", json.RawMessage(`{"run_id":"r1","kind":"approve"}`), false, AgentModeDefault)
	if approveErr == nil || approveErr.Code != ErrAgentRefused {
		t.Fatalf("expected agent_refused for approve control, got %+v", approveErr)
	}
	startErr := a.AdmitAgent("jarvis.run.start", json.RawMessage(`{}`), false, AgentModeDefault)
	if startErr == nil || startErr.Code != ErrProcessScoped {
		t.Fatalf("expected process_scoped refusal for jarvis.run.start, got %+v", startErr)
	}

	// Verify change-effect AppleScript and browser script pause for human approval
	// when unattended_change is false, and run only after approve control.
	policy := PolicyDocument{
		SchemaVersion:      2,
		Application:        "demo-app",
		Windows:            []string{"Demo"},
		PermittedStepKinds: []string{"run_applescript", "run_browser_script"},
		PermittedEffects:   []string{"read", "change"},
		UnattendedChange:   false,
		ScriptPolicy: &ScriptPolicy{
			AllowedBinaries:       []string{"osascript", "echo"},
			AllowedRoots:          []string{root},
			AllowedBrowserOrigins: []string{"https://app.example.com"},
			MaxOutputBytes:        4096,
			TimeoutSeconds:        10,
		},
	}

	for _, tc := range []struct {
		name string
		step workflow.Step
	}{
		{
			name: "applescript change",
			step: workflow.Step{
				ID:         "as_change",
				Kind:       "run_applescript",
				Effect:     "change",
				ScriptText: `tell application "Finder" to activate`,
				Root:       root,
				Next:       "ok",
			},
		},
		{
			name: "browser script change",
			step: workflow.Step{
				ID:         "bs_change",
				Kind:       "run_browser_script",
				Effect:     "change",
				Origin:     "https://app.example.com",
				ScriptText: `document.title`,
				Root:       root,
				Next:       "ok",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			capSpec := workflow.Capability{
				SchemaVersion: 2,
				ID:            "script-approval-test",
				Revision:      "1",
				Application:   "demo-app",
				Description:   "approval test",
				Targets:       map[string]workflow.Selector{},
				Outcomes:      []workflow.OutcomeDef{{ID: "done", Kind: "success", Description: "Done"}},
				Steps: []workflow.Step{
					tc.step,
					{ID: "ok", Kind: "conclude", Outcome: "done"},
				},
				Limits: workflow.DefaultLimits(),
			}
			raw, err := json.Marshal(capSpec)
			if err != nil {
				t.Fatal(err)
			}
			prog, err := workflow.Compile(raw)
			if err != nil {
				t.Fatalf("Compile failed: %v", err)
			}

			runner := policy.newScriptRunner()
			executed := false
			runner.AppleScriptExec = func(_ context.Context, _, _, _ string, _ []string, _ int) ([]byte, []byte, int, error) {
				executed = true
				return []byte("ok"), nil, 0, nil
			}
			runner.BrowserScriptExec = func(_ context.Context, _, _, _ string, _ int) ([]byte, []byte, int, error) {
				executed = true
				return []byte("ok"), nil, 0, nil
			}

			handle, err := computer.StartRun(context.Background(), computer.RunOptions{
				Program:      prog,
				Inputs:       map[string]workflow.Value{},
				Desktop:      stubDesktop{},
				Session:      computer.Session{ID: "sess-approval-" + tc.step.ID, RunID: "run-approval-" + tc.step.ID, Epoch: 1},
				ScriptRunner: runner,
			})
			if err != nil {
				t.Fatalf("StartRun failed: %v", err)
			}

			deadline := time.Now().Add(5 * time.Second)
			sawApproval := false
			for time.Now().Before(deadline) {
				st := handle.Snapshot()
				if st.Phase == workflow.AwaitingApproval {
					if executed {
						t.Fatal("script executed before human approval")
					}
					sawApproval = true
					if err := handle.Send(context.Background(), computer.Control{
						Kind:          "approve",
						ActionID:      st.ActionID(prog),
						ObservationID: st.Observation.ID,
						Epoch:         st.Epoch,
					}); err != nil {
						t.Fatalf("approve control failed: %v", err)
					}
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if !sawApproval {
				t.Fatalf("timed out waiting for AwaitingApproval, state=%+v", handle.Snapshot())
			}

			res, err := handle.Wait(context.Background())
			if err != nil {
				t.Fatalf("Wait failed: %v", err)
			}
			if res.Error != "" || res.State.Phase != workflow.Completed {
				t.Fatalf("run failed after approval: phase=%s err=%s", res.State.Phase, res.Error)
			}
			if !executed {
				t.Fatal("expected script to execute after human approval")
			}
		})
	}
}

func TestHybridGUIScriptRunEvidenceBundleAndVerify(t *testing.T) {
	root := t.TempDir()
	evidenceDir := filepath.Join(t.TempDir(), "evidence-bundle")

	capSpec := workflow.Capability{
		SchemaVersion: 2,
		ID:            "hybrid-script-gui",
		Revision:      "1",
		Application:   "demo-app",
		Description:   "hybrid script and gui test",
		Targets: map[string]workflow.Selector{
			"status_field": {
				Role: "text_field",
				Name: "Status",
			},
		},
		Outcomes: []workflow.OutcomeDef{{ID: "done", Kind: "success", Description: "Done"}},
		Steps: []workflow.Step{
			{
				ID:      "gather_cli",
				Kind:    "run_command",
				Effect:  "read",
				Command: "echo ready",
				Argv:    []string{"echo", "ready"},
				Root:    root,
				Next:    "read_ui",
			},
			{
				ID:         "read_ui",
				Kind:       "extract",
				Effect:     "read",
				Target:     "status_field",
				Output:     "status_text",
				OutputType: "string",
				Next:       "ok",
			},
			{ID: "ok", Kind: "conclude", Outcome: "done"},
		},
		Limits: workflow.DefaultLimits(),
	}
	rawCap, err := json.Marshal(capSpec)
	if err != nil {
		t.Fatal(err)
	}
	prog, err := workflow.Compile(rawCap)
	if err != nil {
		t.Fatalf("Compile failed: %v", err)
	}

	policyRaw := []byte(`{
		"schema_version": 2,
		"application": "demo-app",
		"windows": ["Demo"],
		"editable_fields": [],
		"read_only_targets": [],
		"permitted_step_kinds": ["extract", "run_command"],
		"permitted_effects": ["read"],
		"sensitive_targets": [],
		"unattended_change": false,
		"script_policy": {
			"allowed_binaries": ["echo"],
			"allowed_roots": ["` + root + `"],
			"max_output_bytes": 4096,
			"timeout_seconds": 10
		}
	}`)
	policyDoc, policyDigest, err := decodeAndValidatePolicy(policyRaw)
	if err != nil {
		t.Fatalf("decodeAndValidatePolicy failed: %v", err)
	}

	contractRaw := []byte(`{"schema_version":1,"id":"hybrid-contract","criteria":[{"id":"c1","fact":"script.decision","required":true,"predicate":{"op":"eq","value":"allow"}}]}`)
	session := computer.Session{
		ID:     "sess-hybrid-1",
		RunID:  "run-hybrid-1",
		Epoch:  1,
		Window: computer.Window{PID: 100, ID: 7, Title: "Demo", Foreground: true},
	}
	recorder, err := NewRecorder(evidenceDir, prog, contractRaw, session, policyDigest)
	if err != nil {
		t.Fatalf("NewRecorder failed: %v", err)
	}

	runner := policyDoc.newScriptRunner()
	handle, err := computer.StartRun(context.Background(), computer.RunOptions{
		Program:      prog,
		Inputs:       map[string]workflow.Value{},
		Desktop:      stubDesktop{},
		Session:      session,
		ScriptRunner: runner,
		OnRecord:     recorder.Record,
	})
	if err != nil {
		t.Fatalf("StartRun failed: %v", err)
	}
	res, err := handle.Wait(context.Background())
	if err != nil {
		t.Fatalf("Wait failed: %v", err)
	}
	if res.Error != "" || res.State.Phase != workflow.Completed {
		t.Fatalf("hybrid run failed: phase=%s err=%s", res.State.Phase, res.Error)
	}
	if err := recorder.Finish(res, nil); err != nil {
		t.Fatalf("Recorder.Finish failed: %v", err)
	}

	// Inspect bundle.json and verify all artifact digests on disk.
	bundlePath := filepath.Join(evidenceDir, "bundle.json")
	bundleBytes, err := os.ReadFile(bundlePath)
	if err != nil {
		t.Fatal(err)
	}
	var bundle evidence.Bundle
	if err := json.Unmarshal(bundleBytes, &bundle); err != nil {
		t.Fatal(err)
	}
	if bundle.PolicySHA256 != policyDigest {
		t.Fatalf("policy_sha256=%q, want %q", bundle.PolicySHA256, policyDigest)
	}
	if bundle.CapabilitySHA256 != prog.Digest() {
		t.Fatalf("capability_sha256=%q, want %q", bundle.CapabilitySHA256, prog.Digest())
	}

	for _, action := range bundle.Actions {
		if action.Disposition != "succeeded" {
			t.Fatalf("action %s is %s after a completed run", action.ID, action.Disposition)
		}
	}
	foundArtifact := map[string]bool{}
	for _, art := range bundle.Artifacts {
		data, err := os.ReadFile(filepath.Join(evidenceDir, art.Path))
		if err != nil {
			t.Fatalf("artifact %s (%s) missing on disk: %v", art.ID, art.Path, err)
		}
		if uint64(len(data)) != art.SizeBytes {
			t.Fatalf("artifact %s size=%d, want %d", art.ID, len(data), art.SizeBytes)
		}
		sum := sha256.Sum256(data)
		if got := hex.EncodeToString(sum[:]); got != art.SHA256 {
			t.Fatalf("artifact %s sha256=%s, want %s", art.ID, got, art.SHA256)
		}
		switch {
		case strings.HasSuffix(art.Path, "-decision.json"):
			foundArtifact["script_decision"] = true
		case strings.HasSuffix(art.Path, "-result.json"):
			foundArtifact["script_result"] = true
		case strings.HasSuffix(art.Path, "-stdout.txt"):
			foundArtifact["script_stdout"] = true
		case strings.HasSuffix(art.Path, ".png"):
			foundArtifact["screenshot"] = true
		case strings.HasSuffix(art.Path, ".json") && strings.HasPrefix(art.Path, "frame-"):
			foundArtifact["tree"] = true
		}
	}
	for _, reqKind := range []string{"script_decision", "script_result", "script_stdout", "screenshot", "tree"} {
		if !foundArtifact[reqKind] {
			t.Errorf("missing expected artifact kind %q in bundle (got %v, artifacts=%+v)", reqKind, foundArtifact, bundle.Artifacts)
		}
	}

	// Run evidence.Verify with a validating dcverify script that checks bundle/contract hashes.
	dcverifyPath := filepath.Join(t.TempDir(), "dcverify")
	contractSum := sha256.Sum256(contractRaw)
	bundleSum := sha256.Sum256(bundleBytes)
	reportJSON := map[string]any{
		"ok":                      true,
		"evidence_schema_version": 1,
		"verdict":                 "passed",
		"contract_sha256":         hex.EncodeToString(contractSum[:]),
		"bundle_sha256":           hex.EncodeToString(bundleSum[:]),
		"run_id":                  session.RunID,
		"criteria":                []any{},
		"issues":                  []any{},
	}
	reportBytes, err := json.Marshal(reportJSON)
	if err != nil {
		t.Fatal(err)
	}
	scriptBody := "#!/bin/sh\nset -e\n" +
		"test -f " + shellQuote(filepath.Join(evidenceDir, "contract.json")) + "\n" +
		"test -f " + shellQuote(bundlePath) + "\n" +
		"cat <<'EOF'\n" + string(reportBytes) + "\nEOF\n"
	if err := os.WriteFile(dcverifyPath, []byte(scriptBody), 0o700); err != nil {
		t.Fatal(err)
	}

	report, err := evidence.Verify(context.Background(), evidence.Request{
		Binary:           dcverifyPath,
		ContractPath:     filepath.Join(evidenceDir, "contract.json"),
		BundlePath:       bundlePath,
		ArtifactsRoot:    evidenceDir,
		ContractSHA256:   hex.EncodeToString(contractSum[:]),
		CapabilitySHA256: prog.Digest(),
		RunID:            session.RunID,
		SessionID:        session.ID,
		Epoch:            session.Epoch,
	})
	if err != nil {
		t.Fatalf("evidence.Verify failed: %v", err)
	}
	if report.Verdict != "passed" {
		t.Fatalf("verdict=%q, want passed", report.Verdict)
	}
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

type stubDesktop struct{}

func (stubDesktop) Observe(_ context.Context, s computer.Session) (computer.Observation, error) {
	val := "ready"
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return computer.Observation{
		ID:       "obs-1",
		Epoch:    s.Epoch,
		Complete: true,
		Surface: computer.OSWindowSurface(computer.Window{
			ID:         7,
			PID:        100,
			Title:      "Demo",
			Foreground: true,
			Bounds:     computer.Bounds{X: 0, Y: 0, Width: 800, Height: 600},
		}),
		Screenshot: &computer.Screenshot{MIMEType: "image/png", Width: 2, Height: 2, Base64: base64.StdEncoding.EncodeToString(buf.Bytes())},
		Nodes: []computer.Node{
			{
				ID:      "n1",
				Role:    "text_field",
				Name:    "Status",
				Value:   &val,
				Enabled: true,
				Bounds:  &computer.Bounds{X: 10, Y: 10, Width: 100, Height: 24},
			},
		},
	}, nil
}

func (stubDesktop) Resolve(_ context.Context, _ computer.Session, _ string, sel computer.Selector) (computer.Node, error) {
	val := "ready"
	return computer.Node{
		ID:      "n1",
		Role:    sel.Role,
		Name:    sel.Name,
		Value:   &val,
		Enabled: true,
	}, nil
}

func (stubDesktop) Act(_ context.Context, _ computer.Session, a computer.Action) (computer.Receipt, error) {
	return computer.Receipt{ActionID: a.ActionID, Delivery: "sent"}, nil
}

func (stubDesktop) Approve(_ context.Context, _ computer.Session, _ computer.Action) (string, error) {
	return "appr-1", nil
}

func (stubDesktop) Control(_ context.Context, s computer.Session, _ string) (computer.Session, error) {
	s.Epoch++
	return s, nil
}

func (stubDesktop) Resume(_ context.Context, s computer.Session, _ string) (computer.Session, error) {
	s.Epoch++
	return s, nil
}

func (stubDesktop) HumanAct(_ context.Context, _ computer.Session, a computer.Action) (computer.Receipt, error) {
	return computer.Receipt{ActionID: a.ActionID, Delivery: "sent"}, nil
}
