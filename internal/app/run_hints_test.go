package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/evidence"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// hintTestDesktop is a lightweight deterministic computer.Desktop used to test
// the hint store, RuntimeHints, Recorder and bundle together.
type hintTestDesktop struct {
	observeFn func(attempt int) (computer.Observation, error)
	actFn     func(a computer.Action) (computer.Receipt, error)
	lastObs   computer.Observation
	attempts  int
	actions   []computer.Action
}

func (d *hintTestDesktop) Observe(_ context.Context, _ computer.Session) (computer.Observation, error) {
	d.attempts++
	obs, err := d.observeFn(d.attempts)
	if err == nil {
		d.lastObs = obs
	}
	return obs, err
}

func (d *hintTestDesktop) Resolve(_ context.Context, _ computer.Session, _ string, sel computer.Selector) (computer.Node, error) {
	var matched []computer.Node
	for _, n := range d.lastObs.Nodes {
		if sel.Role != "" && n.Role != sel.Role {
			continue
		}
		if sel.Name != "" && n.Name != sel.Name {
			continue
		}
		if sel.Identifier != "" && (n.Identifier == nil || *n.Identifier != sel.Identifier) {
			continue
		}
		if len(sel.NativePath) > 0 && !slices.Equal(n.Handle.Path, sel.NativePath) {
			continue
		}
		matched = append(matched, n)
	}
	if len(matched) == 0 {
		return computer.Node{}, &computer.BrokerError{Code: "target_missing", Delivery: "not_sent", Message: "target missing"}
	}
	if len(matched) > 1 {
		return computer.Node{}, &computer.BrokerError{Code: "target_ambiguous", Delivery: "not_sent", Message: "target ambiguous"}
	}
	return matched[0], nil
}

func (d *hintTestDesktop) Act(_ context.Context, _ computer.Session, a computer.Action) (computer.Receipt, error) {
	d.actions = append(d.actions, a)
	if d.actFn != nil {
		return d.actFn(a)
	}
	return computer.Receipt{ActionID: a.ActionID, Delivery: "sent"}, nil
}

func (d *hintTestDesktop) Approve(_ context.Context, _ computer.Session, a computer.Action) (string, error) {
	return "grant-" + a.ActionID, nil
}

func (d *hintTestDesktop) Control(_ context.Context, s computer.Session, _ string) (computer.Session, error) {
	s.Epoch++
	return s, nil
}

func (d *hintTestDesktop) Resume(_ context.Context, s computer.Session, _ string) (computer.Session, error) {
	return s, nil
}

func (d *hintTestDesktop) HumanAct(_ context.Context, _ computer.Session, a computer.Action) (computer.Receipt, error) {
	return computer.Receipt{ActionID: a.ActionID, Delivery: "sent"}, nil
}

func opaqueTestPNG(t *testing.T, w, h int) ([]byte, string) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{R: uint8(40 + x*7), G: uint8(90 + y*9), B: 160, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes(), base64.StdEncoding.EncodeToString(buf.Bytes())
}

func testHintScreenshot(t *testing.T) *computer.Screenshot {
	t.Helper()
	_, b64 := opaqueTestPNG(t, 20, 12)
	return &computer.Screenshot{MIMEType: "image/png", Width: 20, Height: 12, Base64: b64}
}

func testHintWindow() computer.Window {
	return computer.Window{
		ID:     1,
		PID:    100,
		Title:  "North Bank",
		Bounds: computer.Bounds{X: 0, Y: 0, Width: 20, Height: 12},
		Scale:  1.0,
	}
}

func testHintProgram(t *testing.T) *workflow.Program {
	t.Helper()
	raw := []byte(`{
  "schema_version": 1,
  "id": "mem-balance",
  "revision": "1",
  "application": "jarvis-bank",
  "description": "memory store test capability",
  "outputs": [{"name": "balance", "type": "string", "description": "balance text"}],
  "outcomes": [{"id": "ok", "kind": "success", "description": "extracted", "outputs": ["balance"]}],
  "targets": {
    "balance_field": {
      "strategies": [
        {"role": "text_field", "name": "Stale Balance"},
        {"role": "text_field", "name": "Live Balance"}
      ],
      "rationale": "fallback ladder for renamed control",
      "stability": "semantic"
    }
  },
  "steps": [
    {"id": "read_balance", "kind": "extract", "effect": "read", "target": "balance_field", "output": "balance", "output_type": "string", "next": "done"},
    {"id": "done", "kind": "conclude", "outcome": "ok"}
  ],
  "limits": {"active_seconds": 20, "max_actions": 10, "observation_attempts": 5, "intervention_seconds": 60}
}`)
	p, err := workflow.Compile(raw)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func testHintContract() []byte {
	return []byte(`{"schema_version":1,"id":"mem-balance-contract","criteria":[{"id":"outcome-id","fact":"outcome.id","required":true,"predicate":{"op":"equals","value":"ok"}}]}`)
}

func hintBankPolicy() PolicyDocument {
	return PolicyDocument{
		SchemaVersion:      1,
		Application:        "jarvis-bank",
		Windows:            []string{"North Bank"},
		PermittedStepKinds: []string{"extract", "press"},
		PermittedEffects:   []string{"read", "change"},
		ReadOnlyTargets: []PolicySelector{
			{Role: "button", Name: "Back"},
			{Role: "button", Name: "Dismiss"},
			{Role: "button", Name: "Close Banner"},
		},
	}
}

func TestRunHintsTwoConsecutiveRunsPromoteFallbackRung(t *testing.T) {
	root := t.TempDir()
	store := NewHintStore(root)
	p := testHintProgram(t)
	policy := hintBankPolicy()
	key := hintKeyFor(p, "north")
	val := "$1250.00"
	win := testHintWindow()
	obs := computer.Observation{
		ID:         "obs-1",
		Epoch:      1,
		Complete:   true,
		Surface:    computer.OSWindowSurface(win),
		Screenshot: testHintScreenshot(t),
		Nodes: []computer.Node{
			{ID: "n1", Role: "text_field", Name: "Live Balance", Value: &val, Enabled: true, Handle: computer.OSPathHandle(0, 2, 1)},
		},
	}
	session := computer.Session{ID: "sess-1", RunID: "run-1", Epoch: 1, Window: win}

	// Run 1: no memory hints -> resolves on compiled rung 1.
	rec1, err := NewRecorder(filepath.Join(root, "ev1"), p, testHintContract(), session, "policy-sha")
	if err != nil {
		t.Fatal(err)
	}
	desktop1 := &hintTestDesktop{
		observeFn: func(int) (computer.Observation, error) { return obs, nil },
	}
	learned1 := runLearning{started: time.Now()}
	run1, err := computer.StartRun(context.Background(), computer.RunOptions{
		Program: p,
		Desktop: desktop1,
		Session: session,
		OnRecord: func(r computer.Record) error {
			learned1.observe(r)
			return rec1.Record(r)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	res1, err := run1.Wait(context.Background())
	if err != nil || (res1.State.Phase != workflow.Completed && res1.State.Phase != workflow.Concluded) {
		t.Fatalf("run1 failed: phase=%s reason=%s err=%v", res1.State.Phase, res1.State.Reason, err)
	}
	if err := rec1.Finish(res1, run1.Interventions()); err != nil {
		t.Fatal(err)
	}
	snap1 := rec1.bundle
	if len(snap1.LocatorHits) == 0 || snap1.LocatorHits[0].StrategyIndex != 1 {
		t.Fatalf("expected run1 locator hit at rung 1, got %+v", snap1.LocatorHits)
	}
	digest1, err := store.Record(key, p, policy, learned1.update(true))
	if err != nil || digest1 == "" {
		t.Fatalf("Record failed: digest=%q err=%v", digest1, err)
	}

	// Run 2: loads memory hints -> promotes rung 1 to index 0, resolves at tried index 0,
	// and seals the hints it was given as an artifact of the bundle.
	loaded, loadedDigest, exists, err := store.Load(key)
	if err != nil || !exists || loadedDigest != digest1 {
		t.Fatalf("Load failed: exists=%v digest=%q want=%q err=%v", exists, loadedDigest, digest1, err)
	}
	hints := BuildHints(loaded, loadedDigest, p, policy)
	if hints == nil || !slices.Equal(hints.TargetOrder["balance_field"], []int{1, 0}) {
		t.Fatalf("expected TargetOrder [1 0], got %+v", hints)
	}
	if len(hints.FallbackSelectors["balance_field"]) == 0 || !slices.Equal(hints.FallbackSelectors["balance_field"][0].NativePath, []uint32{0, 2, 1}) {
		t.Fatalf("expected native_path fallback [0 2 1], got %+v", hints.FallbackSelectors)
	}
	if hints.FallbackSelectors["balance_field"][0].Name != "Live Balance" {
		t.Fatalf("a learned path must keep the reviewed name, got %+v", hints.FallbackSelectors)
	}
	session2 := computer.Session{ID: "sess-2", RunID: "run-2", Epoch: 1, Window: win}
	rec2, err := NewRecorder(filepath.Join(root, "ev2"), p, testHintContract(), session2, "policy-sha")
	if err != nil {
		t.Fatal(err)
	}
	if err := rec2.RecordHints(hints); err != nil {
		t.Fatal(err)
	}
	desktop2 := &hintTestDesktop{
		observeFn: func(int) (computer.Observation, error) { return obs, nil },
	}
	learned2 := runLearning{started: time.Now()}
	run2, err := computer.StartRun(context.Background(), computer.RunOptions{
		Program: p,
		Desktop: desktop2,
		Session: session2,
		Hints:   hints,
		OnRecord: func(r computer.Record) error {
			learned2.observe(r)
			return rec2.Record(r)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	res2, err := run2.Wait(context.Background())
	if err != nil || (res2.State.Phase != workflow.Completed && res2.State.Phase != workflow.Concluded) {
		t.Fatalf("run2 failed: phase=%s reason=%s err=%v", res2.State.Phase, res2.State.Reason, err)
	}
	if err := rec2.Finish(res2, run2.Interventions()); err != nil {
		t.Fatal(err)
	}
	rawBundle, err := os.ReadFile(filepath.Join(root, "ev2", "bundle.json"))
	if err != nil {
		t.Fatal(err)
	}
	// The verifier refuses fields it does not know, so the hints are an artifact.
	var b2 evidence.Bundle
	if err := workflow.DecodeStrict(rawBundle, &b2); err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(b2.Artifacts, func(a evidence.Artifact) bool { return a.ID == "run-hints" })
	if i < 0 {
		t.Fatalf("the hints are not sealed in the bundle: %+v", b2.Artifacts)
	}
	sealed, err := os.ReadFile(filepath.Join(root, "ev2", b2.Artifacts[i].Path))
	if err != nil || digest(sealed) != b2.Artifacts[i].SHA256 || !bytes.Contains(sealed, []byte(digest1)) {
		t.Fatalf("run-hints.json does not match its artifact or omits the snapshot digest (err=%v):\n%s", err, sealed)
	}
	// It was tried first, but the bundle names the reviewed rung: drift stays visible.
	if len(b2.LocatorHits) == 0 || b2.LocatorHits[0].StrategyIndex != 1 {
		t.Fatalf("expected run2 to report compiled rung 1, got %+v", b2.LocatorHits)
	}
	if o := res2.Events; len(o) == 0 || !slices.ContainsFunc(o, func(e workflow.Event) bool {
		return e.Kind == "observed" && e.Observation.StrategyIndex == 0 && e.Observation.LadderRung != nil && *e.Observation.LadderRung == 1
	}) {
		t.Fatalf("expected compiled rung 1 to be tried first: %+v", o)
	}
	if _, err := store.Record(key, p, policy, learned2.update(true)); err != nil {
		t.Fatal(err)
	}
	after, _, _, err := store.Load(key)
	if err != nil {
		t.Fatal(err)
	}
	if got := after.Targets["balance_field"].RungSuccesses[1]; got != 2 {
		t.Fatalf("expected compiled rung 1 success count=2, got %d (%+v)", got, after.Targets["balance_field"].RungSuccesses)
	}
}

func TestRunHintsAdaptiveSettleSimulation40Trials(t *testing.T) {
	root := t.TempDir()
	store := NewHintStore(root)
	p := testHintProgram(t)
	policy := hintBankPolicy()
	key := hintKeyFor(p, "north")
	const settleThreshold = 35 * time.Millisecond
	val := "$1250.00"
	win := testHintWindow()
	obs := computer.Observation{
		ID:         "obs-1",
		Epoch:      1,
		Complete:   true,
		Surface:    computer.OSWindowSurface(win),
		Screenshot: testHintScreenshot(t),
		Nodes: []computer.Node{
			{ID: "n1", Role: "text_field", Name: "Live Balance", Value: &val, Enabled: true},
		},
	}

	firstAttemptSuccesses := 0
	for trial := 0; trial < 40; trial++ {
		memEntry, memDigest, _, err := store.Load(key)
		if err != nil {
			t.Fatal(err)
		}
		hints := BuildHints(memEntry, memDigest, p, policy)
		start := time.Now()
		retries := 0
		var waited time.Duration
		if hints != nil {
			waited = time.Duration(hints.StartupSettleMillis) * time.Millisecond
		}
		var settled time.Time
		desktop := &hintTestDesktop{
			observeFn: func(int) (computer.Observation, error) {
				if time.Since(start) < settleThreshold {
					retries++
					return computer.Observation{}, &computer.BrokerError{Code: "observation_inconsistent", Delivery: "not_sent", Message: "window still settling"}
				}
				if settled.IsZero() {
					settled = time.Now()
				}
				return obs, nil
			},
		}
		session := computer.Session{ID: fmt.Sprintf("s-%d", trial), RunID: fmt.Sprintf("r-%d", trial), Epoch: 1, Window: win}
		run, err := computer.StartRun(context.Background(), computer.RunOptions{
			Program: p,
			Desktop: desktop,
			Session: session,
			Hints:   hints,
		})
		if err != nil {
			t.Fatal(err)
		}
		res, err := run.Wait(context.Background())
		if err != nil || (res.State.Phase != workflow.Completed && res.State.Phase != workflow.Concluded) {
			t.Fatalf("trial %d failed: phase=%s reason=%s err=%v", trial, res.State.Phase, res.State.Reason, err)
		}
		if retries == 0 {
			firstAttemptSuccesses++
		}
		if _, err := store.Record(key, p, policy, HintUpdate{Verified: true, SettleMillis: settleSample(settled.Sub(start), waited, retries)}); err != nil {
			t.Fatal(err)
		}
	}
	final, _, _, err := store.Load(key)
	if err != nil {
		t.Fatal(err)
	}
	if got := final.Settle.RecommendedMS; got > 2*observeRetryPauseMS {
		t.Fatalf("the settle wait feeds on itself: %d ms", got)
	}
	rate := float64(firstAttemptSuccesses) / 40.0
	if rate < 0.90 {
		t.Fatalf("expected adaptive settle to lift first-attempt success >= 90%%, got %.1f%% (%d/40)", rate*100, firstAttemptSuccesses)
	}
}

func TestRunHintsRecoveryGraduationAndPolicyGate(t *testing.T) {
	root := t.TempDir()
	store := NewHintStore(root)
	p := testHintProgram(t)
	policy := hintBankPolicy()
	key := hintKeyFor(p, "north")

	// A run that was not verified never teaches a recovery.
	if _, err := store.Record(key, p, policy, HintUpdate{
		Verified: false,
		Recoveries: []RecoveryCandidate{
			{Source: "human", BlockingName: "Session notice", ActionKind: "press", Target: PolicySelector{Role: "button", Name: "Dismiss"}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	entry, _, _, err := store.Load(key)
	if err != nil {
		t.Fatal(err)
	}
	if len(entry.Recoveries) != 0 {
		t.Fatalf("an unverified run taught recoveries: %+v", entry.Recoveries)
	}

	// A verified run teaches the presses the policy reviews as read-only, and nothing else.
	if _, err := store.Record(key, p, policy, HintUpdate{
		Verified: true,
		Recoveries: []RecoveryCandidate{
			{Source: "human", BlockingName: "Session notice", ActionKind: "press", Target: PolicySelector{Role: "button", Name: "Dismiss"}},
			{Source: "assist", BlockingName: "Info banner", ActionKind: "press", Target: PolicySelector{Role: "button", Name: "Close Banner"}},
			{Source: "human", BlockingName: "Session notice", ActionKind: "press", Target: PolicySelector{Role: "button", Name: "Confirm creation"}}, // not in ReadOnlyTargets
			{Source: "human", ActionKind: "press", Target: PolicySelector{Role: "button", Name: "Dismiss"}},                                          // nothing was in the way
			{Source: "human", BlockingName: "Session notice", ActionKind: "set_value", Target: PolicySelector{Role: "button", Name: "Dismiss"}},      // non-press/click
		},
	}); err != nil {
		t.Fatal(err)
	}
	entry, memDigest, _, err := store.Load(key)
	if err != nil {
		t.Fatal(err)
	}
	if len(entry.Recoveries) != 2 {
		t.Fatalf("expected exactly 2 learned recoveries, got %+v", entry.Recoveries)
	}

	// The next run makes the learned read-only recovery itself, without pausing, and its evidence
	// accounts for the press.
	hints := BuildHints(entry, memDigest, p, policy)
	if hints == nil || len(hints.AutoRecoveries) != 2 {
		t.Fatalf("expected 2 AutoRecoveries in hints, got %+v", hints)
	}
	dismissed := false
	val := "$1250.00"
	win := testHintWindow()
	shot := testHintScreenshot(t)
	desktop := &hintTestDesktop{
		observeFn: func(int) (computer.Observation, error) {
			if !dismissed {
				return computer.Observation{
					ID:         "obs-blocked",
					Epoch:      1,
					Complete:   true,
					Surface:    computer.OSWindowSurface(win),
					Screenshot: shot,
					Nodes: []computer.Node{
						{ID: "notice", Role: "static_text", Name: "Session notice", Enabled: true},
						{ID: "dismiss", Role: "button", Name: "Dismiss", Enabled: true},
					},
				}, nil
			}
			return computer.Observation{
				ID:         "obs-clear",
				Epoch:      1,
				Complete:   true,
				Surface:    computer.OSWindowSurface(win),
				Screenshot: shot,
				Nodes: []computer.Node{
					{ID: "bal", Role: "text_field", Name: "Live Balance", Value: &val, Enabled: true},
				},
			}, nil
		},
		actFn: func(a computer.Action) (computer.Receipt, error) {
			if a.TargetID == "dismiss" {
				dismissed = true
			}
			return computer.Receipt{ActionID: a.ActionID, Delivery: "sent"}, nil
		},
	}
	session := computer.Session{ID: "s-auto", RunID: "r-auto", Epoch: 1, Window: win}
	evidenceDir := filepath.Join(root, "auto")
	recorder, err := NewRecorder(evidenceDir, p, testHintContract(), session, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := recorder.RecordHints(hints); err != nil {
		t.Fatal(err)
	}
	run, err := computer.StartRun(context.Background(), computer.RunOptions{
		Program:           p,
		Desktop:           desktop,
		Session:           session,
		OnRecord:          recorder.Record,
		Hints:             hints,
		ReadOnlyAllowlist: policy.readOnlyAllowlist(),
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := run.Wait(context.Background())
	if err != nil || (res.State.Phase != workflow.Completed && res.State.Phase != workflow.Concluded) {
		t.Fatalf("expected auto-recovery to complete without pausing, got phase=%s reason=%s err=%v", res.State.Phase, res.State.Reason, err)
	}
	if !dismissed {
		t.Fatal("expected the learned Dismiss recovery to execute")
	}

	if err := recorder.Finish(res, run.Interventions()); err != nil {
		t.Fatal(err)
	}
	b := recorder.bundle
	// The verifier wants an observation after every dispatched action, naming the
	// latest one: the press first, then the read it interrupted.
	if len(b.Actions) != 2 || len(b.Observations) != 2 || !strings.Contains(b.Actions[0].ID, ":runtime_recovery:") || b.Actions[1].ID != "r-auto:read_balance" {
		t.Fatalf("unexpected order of the recovery and the read: actions %+v, observations %+v", b.Actions, b.Observations)
	}
	for i, action := range b.Actions {
		o := b.Observations[i]
		if action.Disposition != "succeeded" || o.AfterActionID != action.ID || o.Sequence <= action.Sequence || (i > 0 && action.Sequence <= b.Observations[i-1].Sequence) {
			t.Fatalf("action %+v is not followed by its own observation %+v", action, o)
		}
	}
	if len(b.Recoveries) != 1 {
		t.Fatalf("expected one recovery in the bundle, got %+v", b.Recoveries)
	}
	if verifier := os.Getenv("JARVIS_TEST_VERIFIER"); verifier != "" {
		report, err := evidence.Verify(context.Background(), evidence.Request{Binary: verifier, ContractPath: filepath.Join(evidenceDir, "contract.json"), BundlePath: filepath.Join(evidenceDir, "bundle.json"), ArtifactsRoot: evidenceDir, ContractSHA256: digest(testHintContract()), CapabilitySHA256: p.Digest(), RunID: "r-auto", SessionID: "s-auto", Epoch: 1})
		if err != nil || len(report.Issues) != 0 {
			t.Fatalf("verifier: %+v %v", report, err)
		}
	}

	// Verify Assist readiness derives allowed buttons from PolicyDocument.ReadOnlyTargets.
	eWithPolicy := &runEntry{
		assisted: true,
		policy:   &policy,
	}
	obsBanner := &computer.Observation{
		ID:       "obs-banner",
		Epoch:    1,
		Complete: true,
		Nodes: []computer.Node{
			{ID: "b1", Role: "button", Name: "Close Banner", Enabled: true},
		},
	}
	readiness := computeAssistanceReadiness(eWithPolicy, workflow.State{Phase: workflow.Paused, Epoch: 1}, obsBanner, true, true, "")
	if !readiness.Eligible || !slices.Equal(readiness.EligibleTargets, []string{"Close Banner"}) {
		t.Fatalf("expected policy-driven Close Banner to be eligible, got %+v", readiness)
	}
}

func TestRunHintsTamperAndCorruptionDetection(t *testing.T) {
	a, _ := newBankHintApp(t)
	p, _, err := a.CompileForTenant("examples/balance.json", "north")
	if err != nil {
		t.Fatal(err)
	}
	key := hintKeyFor(p, "north")
	if err := a.RequireValidHintsForUnattended("examples/balance.json", "north"); err != nil {
		t.Fatalf("a capability without hints was refused: %v", err)
	}
	if _, err := a.hints.Record(key, p, hintBankPolicy(), HintUpdate{Verified: true, Rungs: map[string]int{"search": 0}}); err != nil {
		t.Fatal(err)
	}
	if err := a.RequireValidHintsForUnattended("examples/balance.json", "north"); err != nil {
		t.Fatal(err)
	}
	path := a.hints.pathFor(key)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	tampered := bytes.Replace(raw, []byte(`"0": 1`), []byte(`"0": 9`), 1)
	if bytes.Equal(tampered, raw) {
		t.Fatalf("nothing to change in %s", raw)
	}
	if err := os.WriteFile(path, tampered, 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := a.hints.Load(key); !errors.Is(err, ErrHintsCorrupted) {
		t.Fatalf("expected ErrHintsCorrupted, got %v", err)
	}
	if err := a.RequireValidHintsForUnattended("examples/balance.json", "north"); !errors.Is(err, ErrHintsCorrupted) {
		t.Fatalf("expected the unattended check to refuse damaged hints, got %v", err)
	}
	// A person's run goes on without them; an agent's is refused.
	req := StartRequest{Tenant: "north"}
	if hints, err := a.runHints(&runEntry{}, key, p, hintBankPolicy(), false, req); err != nil || hints != nil {
		t.Fatalf("attended run: hints %+v, err %v", hints, err)
	}
	if _, err := a.runHints(&runEntry{operator: OperatorAgent}, key, p, hintBankPolicy(), false, req); !errors.Is(err, ErrHintsCorrupted) {
		t.Fatalf("agent run: %v", err)
	}
	if _, err := a.hints.Record(key, p, hintBankPolicy(), HintUpdate{Verified: true}); !errors.Is(err, ErrHintsCorrupted) {
		t.Fatalf("a damaged file was overwritten: %v", err)
	}
}

func TestRunHintsAnchorAndDriftFeedback(t *testing.T) {
	root := t.TempDir()
	store := NewHintStore(root)
	p := testHintProgram(t)
	policy := hintBankPolicy()
	key := hintKeyFor(p, "north")

	// Feed DriftReport into memory store.
	report := DriftReport{
		Tenant:       "north",
		CapabilityID: p.Capability().ID,
		Revision:     p.Capability().Revision,
		Targets: []computer.TargetDrift{
			{Target: "balance_field", Found: true, StrategyIndex: 1, NodeNativePath: []uint32{1, 0, 3}},
		},
	}
	if _, err := store.RecordDrift(key, report, 120, p.Capability().Limits); err != nil {
		t.Fatal(err)
	}

	// Persist a validated VisualAnchor into memory store.
	templateBytes, templateB64 := opaqueTestPNG(t, 20, 12)
	sum := sha256.Sum256(templateBytes)
	anchor := workflow.VisualAnchor{
		PNGBase64:    templateB64,
		SHA256:       hex.EncodeToString(sum[:]),
		Width:        20,
		Height:       12,
		FrameWidth:   800,
		FrameHeight:  600,
		WindowWidth:  800,
		WindowHeight: 600,
		Scale:        1.0,
		Search:       workflow.PixelRect{X: 0, Y: 0, Width: 200, Height: 100},
		Click:        workflow.PixelPoint{X: 10, Y: 6},
	}
	if _, err := store.RecordVisualAnchor(key, "balance_field", anchor); err != nil {
		t.Fatal(err)
	}

	entry, memDigest, exists, err := store.Load(key)
	if err != nil || !exists {
		t.Fatalf("Load failed: exists=%v err=%v", exists, err)
	}
	hints := BuildHints(entry, memDigest, p, policy)
	if hints == nil || hints.StartupSettleMillis != 120 {
		t.Fatalf("expected StartupSettleMillis=120 from drift, got %+v", hints)
	}
	if len(hints.FallbackSelectors["balance_field"]) != 2 {
		t.Fatalf("expected native_path + visual anchor fallbacks, got %+v", hints.FallbackSelectors["balance_field"])
	}
}

// newBankHintApp copies the reviewed bank files, so no test writes to the
// checkout's own .local.
func newBankHintApp(t *testing.T) (*App, string) {
	t.Helper()
	root := t.TempDir()
	for _, rel := range []string{"policies/jarvis-bank.json", "profiles/north.json", "examples/balance.json"} {
		src, err := os.ReadFile(filepath.Join("..", "..", rel))
		if err != nil {
			t.Fatal(err)
		}
		dst := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, src, 0600); err != nil {
			t.Fatal(err)
		}
	}
	a, err := New(context.Background(), Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	return a, root
}

func TestExportHintsOverlayValidatesWithCompileAndPolicy(t *testing.T) {
	a, root := newBankHintApp(t)
	if _, _, err := a.ExportHintsOverlay("examples/balance.json", "north"); err == nil {
		t.Fatal("exported an overlay from no hints")
	}
	p, binding, err := a.CompileForTenant("examples/balance.json", "north")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.hints.Record(hintKeyFor(p, "north"), p, binding.Policy, HintUpdate{
		Verified: true,
		Rungs:    map[string]int{"search": 0, "status": 0},
		// The policy does not name the status field, so no overlay may either.
		NativePaths: map[string][]uint32{"search": {0, 1, 2}, "status": {0, 4}},
	}); err != nil {
		t.Fatal(err)
	}
	overlay, raw, err := a.ExportHintsOverlay("examples/balance.json", "north")
	if err != nil {
		t.Fatal(err)
	}
	if overlay.Tenant != "north" || overlay.CapabilityID != p.Capability().ID || len(overlay.Targets) != 1 {
		t.Fatalf("unexpected overlay: %+v", overlay)
	}
	rungs := overlay.Targets["search"].Ladder()
	if len(rungs) != 2 || rungs[1].Name != "Search" || !slices.Equal(rungs[1].NativePath, []uint32{0, 1, 2}) {
		t.Fatalf("unexpected rungs: %+v", rungs)
	}
	baseRaw, err := os.ReadFile(filepath.Join(root, "examples/balance.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := workflow.CompileWithOverlay(baseRaw, raw); err != nil {
		t.Fatalf("exported overlay does not compile: %v", err)
	}
}

// A recovery is keyed on the notice it cleared. Keyed on some other node that
// has "alert" in its name, it would press its button in runs with no notice.
func TestBlockingNoticeIsTheOneAroundTheControl(t *testing.T) {
	at := func(id string) *string { return &id }
	link := computer.Node{ID: "l", Role: "link", Name: "Fraud alerts", Parent: at("w"), Actions: []string{"press"}}
	window := computer.Node{ID: "w", Role: "window", Name: "Bank notices"}
	button := computer.Node{ID: "b", Role: "button", Name: "Dismiss", Parent: at("g"), Actions: []string{"press"}}
	for name, tc := range map[string]struct {
		nodes []computer.Node
		want  string
	}{
		"dialog role":           {[]computer.Node{window, link, {ID: "g", Role: "dialog", Name: "Session expiring", Parent: at("w")}, button}, "Session expiring"},
		"named group":           {[]computer.Node{window, link, {ID: "g", Role: "group", Name: "Session notice", Parent: at("w")}, button}, "Session notice"},
		"text beside":           {[]computer.Node{window, link, {ID: "g", Role: "group", Parent: at("w")}, {ID: "t", Role: "static_text", Name: "Security notice", Parent: at("g")}, button}, "Security notice"},
		"two texts beside":      {[]computer.Node{window, {ID: "g", Role: "group", Parent: at("w")}, {ID: "t", Role: "static_text", Name: "Security notice", Parent: at("g")}, {ID: "u", Role: "static_text", Name: "Notice period", Parent: at("g")}, button}, ""},
		"only an unrelated one": {[]computer.Node{window, link, {ID: "g", Role: "group", Parent: at("w")}, button}, ""},
		"control not there":     {[]computer.Node{window, link}, ""},
	} {
		if got, _ := blockingNotice(&computer.Observation{Nodes: tc.nodes}, PolicySelector{Role: "button", Name: "Dismiss"}); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

func TestAgentTeachesNoRecoveryAndKeepsNoAnchor(t *testing.T) {
	a, _ := newBankHintApp(t)
	notice := &computer.Observation{Nodes: []computer.Node{{ID: "n", Role: "static_text", Name: "Session notice"}, {ID: "d", Role: "button", Name: "Dismiss", Enabled: true}}}
	dismiss := PolicySelector{Role: "button", Name: "Dismiss"}
	agent, person := &runEntry{operator: OperatorAgent}, &runEntry{}
	a.noteRecovery(agent, "human", "press", dismiss, notice)
	a.noteRecovery(person, "human", "press", dismiss, notice)
	if len(agent.learning.recoveries) != 0 || len(person.learning.recoveries) != 1 || person.learning.recoveries[0].BlockingName != "Session notice" {
		t.Fatalf("agent %+v, person %+v", agent.learning.recoveries, person.learning.recoveries)
	}
	ctx := withOperator(context.Background(), OperatorAgent)
	if _, err := a.CreateAnchor(ctx, AnchorRequest{RunID: "x", Target: "search"}); err == nil || !strings.Contains(err.Error(), "only a person") {
		t.Fatalf("agent anchor: %v", err)
	}
	if refusal := a.admitAgent("jarvis.anchor.create", []byte(`{"run_id":"x","target":"search"}`), false, AgentModeDefault, true); refusal == nil || refusal.Code != ErrAgentRefused {
		t.Fatalf("gate: %+v", refusal)
	}
	if refusal := a.admitAgent("jarvis.anchor.create", []byte(`{"run_id":"x"}`), false, AgentModeDefault, true); refusal != nil {
		t.Fatalf("an anchor nothing keeps was refused: %+v", refusal)
	}
}

func TestSettleSampleAsksForLessAfterACleanStart(t *testing.T) {
	if got := settleSample(900*time.Millisecond, 400*time.Millisecond, 0); got != 300 {
		t.Fatalf("clean start: %d", got)
	}
	if got := settleSample(90*time.Millisecond, 0, 2); got != 500 {
		t.Fatalf("two retries: %d", got)
	}
	if got := settleSample(90*time.Millisecond, 0, 0); got != 0 {
		t.Fatalf("no wait was needed: %d", got)
	}
}

// The policy decides which buttons an assisted recovery may offer, but only a
// lone Back or Dismiss is pressed without a decider choosing it.
func TestAssistOffersPolicyButtonsAndAsksForAllButBackOrDismiss(t *testing.T) {
	policy := hintBankPolicy()
	ready := func(p *PolicyDocument, names ...string) AssistanceReadiness {
		o := &computer.Observation{ID: "o", Epoch: 1, Complete: true}
		for i, name := range names {
			o.Nodes = append(o.Nodes, computer.Node{ID: fmt.Sprint(i), Role: "button", Name: name, Enabled: true})
		}
		return computeAssistanceReadiness(&runEntry{assisted: true, policy: p}, workflow.State{Phase: workflow.Paused, Epoch: 1}, o, true, false, "no decider")
	}
	if r := ready(&policy, "Back", "Close Banner"); !r.Eligible || !slices.Equal(r.EligibleTargets, []string{"Back", "Close Banner"}) {
		t.Fatalf("a lone Back needs no decider: %+v", r)
	}
	if r := ready(&policy, "Close Banner"); r.Eligible || !slices.Contains(r.BlockingReasons, "no decider") {
		t.Fatalf("Close Banner needs a decider: %+v", r)
	}
	if r := ready(&policy, "Confirm creation"); len(r.EligibleTargets) != 0 {
		t.Fatalf("a button outside the policy was offered: %+v", r)
	}
	if r := ready(nil, "Close Banner"); len(r.EligibleTargets) != 0 {
		t.Fatalf("offered without a policy: %+v", r)
	}
	policy.ReadOnlyTargets = policy.ReadOnlyTargets[1:]
	if r := ready(&policy, "Back"); len(r.EligibleTargets) != 0 {
		t.Fatalf("Back was offered against the policy: %+v", r)
	}
}
