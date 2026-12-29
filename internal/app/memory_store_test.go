package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/evidence"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// memoryTestDesktop is a lightweight deterministic computer.Desktop used to test
// end-to-end MemoryStore + RuntimeHints + Recorder + bundle.json behavior.
type memoryTestDesktop struct {
	observeFn func(attempt int) (computer.Observation, error)
	actFn     func(a computer.Action) (computer.Receipt, error)
	lastObs   computer.Observation
	attempts  int
	actions   []computer.Action
}

func (d *memoryTestDesktop) Observe(_ context.Context, _ computer.Session) (computer.Observation, error) {
	d.attempts++
	obs, err := d.observeFn(d.attempts)
	if err == nil {
		d.lastObs = obs
	}
	return obs, err
}

func (d *memoryTestDesktop) Resolve(_ context.Context, _ computer.Session, _ string, sel computer.Selector) (computer.Node, error) {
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
		if len(sel.NativePath) > 0 && !slices.Equal(n.NativePath, sel.NativePath) {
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

func (d *memoryTestDesktop) Act(_ context.Context, _ computer.Session, a computer.Action) (computer.Receipt, error) {
	d.actions = append(d.actions, a)
	if d.actFn != nil {
		return d.actFn(a)
	}
	return computer.Receipt{ActionID: a.ActionID, Delivery: "sent"}, nil
}

func (d *memoryTestDesktop) Approve(_ context.Context, _ computer.Session, a computer.Action) (string, error) {
	return "grant-" + a.ActionID, nil
}

func (d *memoryTestDesktop) Control(_ context.Context, s computer.Session, _ string) (computer.Session, error) {
	s.Epoch++
	return s, nil
}

func (d *memoryTestDesktop) Resume(_ context.Context, s computer.Session, _ string) (computer.Session, error) {
	return s, nil
}

func (d *memoryTestDesktop) HumanAct(_ context.Context, _ computer.Session, a computer.Action) (computer.Receipt, error) {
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

func testMemoryScreenshot(t *testing.T) computer.Screenshot {
	t.Helper()
	_, b64 := opaqueTestPNG(t, 20, 12)
	return computer.Screenshot{MIMEType: "image/png", Width: 20, Height: 12, Base64: b64}
}

func testMemoryWindow() computer.Window {
	return computer.Window{
		ID:     1,
		PID:    100,
		Title:  "North Bank",
		Bounds: computer.Bounds{X: 0, Y: 0, Width: 20, Height: 12},
		Scale:  1.0,
	}
}

func testMemoryProgram(t *testing.T) *workflow.Program {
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

func testMemoryContract() []byte {
	return []byte(`{"schema_version":1,"id":"mem-balance-contract","criteria":[{"id":"outcome-id","fact":"outcome.id","required":true,"predicate":{"op":"equals","value":"ok"}}]}`)
}

func testBankPolicy() PolicyDocument {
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

func TestMemoryStoreTwoConsecutiveRunsPromoteFallbackRung(t *testing.T) {
	root := t.TempDir()
	store := NewMemoryStore(root)
	p := testMemoryProgram(t)
	policy := testBankPolicy()
	key := MemoryKey{
		Application:  p.Capability().Application,
		Tenant:       "north",
		CapabilityID: p.Capability().ID,
		Revision:     p.Capability().Revision,
	}
	val := "$1250.00"
	win := testMemoryWindow()
	obs := computer.Observation{
		ID:         "obs-1",
		Epoch:      1,
		Complete:   true,
		Window:     win,
		Screenshot: testMemoryScreenshot(t),
		Nodes: []computer.Node{
			{ID: "n1", Role: "text_field", Name: "Live Balance", Value: &val, Enabled: true, NativePath: []uint32{0, 2, 1}},
		},
	}
	session := computer.Session{ID: "sess-1", RunID: "run-1", Epoch: 1, Window: win}

	// Run 1: no memory hints -> resolves on compiled rung 1.
	rec1, err := NewRecorder(filepath.Join(root, "ev1"), p, testMemoryContract(), session, "policy-sha")
	if err != nil {
		t.Fatal(err)
	}
	desktop1 := &memoryTestDesktop{
		observeFn: func(int) (computer.Observation, error) { return obs, nil },
	}
	entry1 := &runEntry{}
	run1, err := computer.StartRun(context.Background(), computer.RunOptions{
		Program: p,
		Desktop: desktop1,
		Session: session,
		OnRecord: func(r computer.Record) error {
			entry1.observeRecordForMemory(r)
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
	snap1 := rec1.SnapshotBundle()
	if len(snap1.LocatorHits) == 0 || snap1.LocatorHits[0].StrategyIndex != 1 {
		t.Fatalf("expected run1 locator hit at rung 1, got %+v", snap1.LocatorHits)
	}
	digest1, err := store.RecordRunOutcome(key, p, policy, RunMemoryUpdate{
		Completed:           true,
		SettleLatencyMillis: 20,
		LocatorHits:         snap1.LocatorHits,
		LadderOrders:        snap1.LadderOrders,
		ObservedNativePaths: cloneObservedNativePaths(entry1.observedNativePaths),
	})
	if err != nil || digest1 == "" {
		t.Fatalf("RecordRunOutcome failed: digest=%q err=%v", digest1, err)
	}

	// Run 2: loads memory hints -> promotes rung 1 to index 0, resolves at tried index 0,
	// and pins memory_digest and ladder_orders in bundle.json.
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
	session2 := computer.Session{ID: "sess-2", RunID: "run-2", Epoch: 1, Window: win}
	rec2, err := NewRecorder(filepath.Join(root, "ev2"), p, testMemoryContract(), session2, "policy-sha")
	if err != nil {
		t.Fatal(err)
	}
	rec2.SetMemorySnapshot(loadedDigest, hints.TargetOrder)
	desktop2 := &memoryTestDesktop{
		observeFn: func(int) (computer.Observation, error) { return obs, nil },
	}
	entry2 := &runEntry{}
	run2, err := computer.StartRun(context.Background(), computer.RunOptions{
		Program: p,
		Desktop: desktop2,
		Session: session2,
		Hints:   hints,
		OnRecord: func(r computer.Record) error {
			entry2.observeRecordForMemory(r)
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
	// Verify bundle.json on disk contains memory_digest, ladder_orders, and strategy_index=0.
	rawBundle, err := os.ReadFile(filepath.Join(root, "ev2", "bundle.json"))
	if err != nil {
		t.Fatal(err)
	}
	var b2 evidence.Bundle
	if err := json.Unmarshal(rawBundle, &b2); err != nil {
		t.Fatal(err)
	}
	if b2.MemoryDigest != digest1 {
		t.Fatalf("bundle.json memory_digest=%q want %q", b2.MemoryDigest, digest1)
	}
	if !slices.Equal(b2.LadderOrders["balance_field"], []int{1, 0, 2}) {
		t.Fatalf("bundle.json ladder_orders=%v want [1 0 2]", b2.LadderOrders["balance_field"])
	}
	if len(b2.LocatorHits) == 0 || b2.LocatorHits[0].StrategyIndex != 0 {
		t.Fatalf("expected run2 to resolve at tried index 0, got %+v", b2.LocatorHits)
	}
	// Feeding run2 back must map tried index 0 -> compiled rung 1, incrementing rung 1 to 2.
	if _, err := store.RecordRunOutcome(key, p, policy, RunMemoryUpdate{
		Completed:    true,
		LocatorHits:  b2.LocatorHits,
		LadderOrders: b2.LadderOrders,
	}); err != nil {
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

func TestMemoryStoreAdaptiveSettleSimulation40Trials(t *testing.T) {
	root := t.TempDir()
	store := NewMemoryStore(root)
	p := testMemoryProgram(t)
	policy := testBankPolicy()
	key := MemoryKey{
		Application:  "jarvis-bank",
		Tenant:       "north",
		CapabilityID: p.Capability().ID,
		Revision:     p.Capability().Revision,
	}
	const settleThreshold = 35 * time.Millisecond
	val := "$1250.00"
	win := testMemoryWindow()
	obs := computer.Observation{
		ID:         "obs-1",
		Epoch:      1,
		Complete:   true,
		Window:     win,
		Screenshot: testMemoryScreenshot(t),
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
		desktop := &memoryTestDesktop{
			observeFn: func(int) (computer.Observation, error) {
				if time.Since(start) < settleThreshold {
					retries++
					return computer.Observation{}, &computer.BrokerError{Code: "observation_inconsistent", Delivery: "not_sent", Message: "window still settling"}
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
		if _, err := store.RecordRunOutcome(key, p, policy, RunMemoryUpdate{
			Completed:           true,
			SettleLatencyMillis: max(time.Since(start).Milliseconds(), 40),
			ObservationRetries:  retries,
		}); err != nil {
			t.Fatal(err)
		}
	}
	rate := float64(firstAttemptSuccesses) / 40.0
	if rate < 0.90 {
		t.Fatalf("expected adaptive settle to lift first-attempt success >= 90%%, got %.1f%% (%d/40)", rate*100, firstAttemptSuccesses)
	}
}

func TestMemoryStoreRecoveryGraduationAndPolicyGate(t *testing.T) {
	root := t.TempDir()
	store := NewMemoryStore(root)
	p := testMemoryProgram(t)
	policy := testBankPolicy()
	key := MemoryKey{
		Application:  "jarvis-bank",
		Tenant:       "north",
		CapabilityID: p.Capability().ID,
		Revision:     p.Capability().Revision,
	}

	// Non-completed run must never graduate any recovery.
	if _, err := store.RecordRunOutcome(key, p, policy, RunMemoryUpdate{
		Completed: false,
		RecoveryCandidates: []RecoveryCandidate{
			{Source: "human", BlockingName: "Session notice", ActionKind: "press", Target: PolicySelector{Role: "button", Name: "Dismiss"}, Effect: "read"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	entry, _, _, err := store.Load(key)
	if err != nil {
		t.Fatal(err)
	}
	if len(entry.Recoveries) != 0 {
		t.Fatalf("non-completed run graduated recoveries: %+v", entry.Recoveries)
	}

	// Clean run: read-only allowlisted ActHuman and Assist graduate; mutating and non-allowlisted NEVER graduate.
	if _, err := store.RecordRunOutcome(key, p, policy, RunMemoryUpdate{
		Completed: true,
		RecoveryCandidates: []RecoveryCandidate{
			{Source: "human", BlockingName: "Session notice", ActionKind: "press", Target: PolicySelector{Role: "button", Name: "Dismiss"}, Effect: "read"},
			{Source: "assist", BlockingName: "Info banner", ActionKind: "press", Target: PolicySelector{Role: "button", Name: "Close Banner"}, Effect: "read"},
			{Source: "human", ActionKind: "press", Target: PolicySelector{Role: "button", Name: "Confirm creation"}, Effect: "read"}, // not in ReadOnlyTargets
			{Source: "human", ActionKind: "press", Target: PolicySelector{Role: "button", Name: "Dismiss"}, Effect: "change"},        // mutating effect
			{Source: "human", ActionKind: "set_value", Target: PolicySelector{Role: "button", Name: "Dismiss"}, Effect: "read"},      // non-press/click
		},
	}); err != nil {
		t.Fatal(err)
	}
	entry, memDigest, _, err := store.Load(key)
	if err != nil {
		t.Fatal(err)
	}
	if len(entry.Recoveries) != 2 {
		t.Fatalf("expected exactly 2 graduated recoveries, got %+v", entry.Recoveries)
	}

	// Next run executes the graduated read-only recovery automatically without pausing!
	hints := BuildHints(entry, memDigest, p, policy)
	if hints == nil || len(hints.AutoRecoveries) != 2 {
		t.Fatalf("expected 2 AutoRecoveries in hints, got %+v", hints)
	}
	dismissed := false
	val := "$1250.00"
	win := testMemoryWindow()
	shot := testMemoryScreenshot(t)
	desktop := &memoryTestDesktop{
		observeFn: func(int) (computer.Observation, error) {
			if !dismissed {
				return computer.Observation{
					ID:         "obs-blocked",
					Epoch:      1,
					Complete:   true,
					Window:     win,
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
				Window:     win,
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
	run, err := computer.StartRun(context.Background(), computer.RunOptions{
		Program:           p,
		Desktop:           desktop,
		Session:           computer.Session{ID: "s-auto", RunID: "r-auto", Epoch: 1, Window: win},
		Hints:             hints,
		ReadOnlyAllowlist: readOnlyComputerSelectors(policy),
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := run.Wait(context.Background())
	if err != nil || (res.State.Phase != workflow.Completed && res.State.Phase != workflow.Concluded) {
		t.Fatalf("expected auto-recovery to complete without pausing, got phase=%s reason=%s err=%v", res.State.Phase, res.State.Reason, err)
	}
	if !dismissed {
		t.Fatal("expected graduated Dismiss recovery to execute")
	}

	// Verify Assist readiness derives allowed buttons from PolicyDocument.ReadOnlyTargets.
	eWithPolicy := &runEntry{
		assisted:  true,
		hasPolicy: true,
		policy:    policy,
	}
	obsBanner := &computer.Observation{
		ID:       "obs-banner",
		Epoch:    1,
		Complete: true,
		Nodes: []computer.Node{
			{ID: "b1", Role: "button", Name: "Close Banner", Enabled: true},
		},
	}
	readiness := computeAssistanceReadiness(eWithPolicy, workflow.State{Phase: workflow.Paused, Epoch: 1}, obsBanner, true, true)
	if !readiness.Eligible || !slices.Equal(readiness.EligibleTargets, []string{"Close Banner"}) {
		t.Fatalf("expected policy-driven Close Banner to be eligible, got %+v", readiness)
	}
}

func TestMemoryStoreTamperAndCorruptionDetection(t *testing.T) {
	root := t.TempDir()
	store := NewMemoryStore(root)
	key := MemoryKey{Application: "jarvis-bank", Tenant: "north", CapabilityID: "mem-balance", Revision: "1"}
	if _, err := store.Save(MemoryEntry{
		Key: key,
		Targets: map[string]TargetMemory{
			"balance_field": {RungSuccesses: map[int]int{1: 3}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	path := store.pathFor(key)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Tamper with a single digit in the persisted file without updating its digest.
	tampered := append([]byte(nil), raw...)
	for i := range tampered {
		if tampered[i] == '3' {
			tampered[i] = '9'
			break
		}
	}
	if err := os.WriteFile(path, tampered, 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := store.Load(key); !errors.Is(err, ErrMemoryCorrupted) {
		t.Fatalf("expected ErrMemoryCorrupted on tampered file, got %v", err)
	}

	// Verify RequireValidMemoryForUnattended also refuses tampered memory.
	a, err := New(context.Background(), Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	capPath := filepath.Join(root, "cap.json")
	if err := os.WriteFile(capPath, testMemoryProgram(t).Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.RequireValidMemoryForUnattended(capPath, "north"); !errors.Is(err, ErrMemoryCorrupted) {
		t.Fatalf("expected unattended check to refuse corrupted memory, got %v", err)
	}
}

func TestMemoryStoreAnchorAndDriftFeedback(t *testing.T) {
	root := t.TempDir()
	store := NewMemoryStore(root)
	p := testMemoryProgram(t)
	policy := testBankPolicy()
	key := MemoryKey{Application: "jarvis-bank", Tenant: "north", CapabilityID: p.Capability().ID, Revision: p.Capability().Revision}

	// Feed DriftReport into memory store.
	report := DriftReport{
		Tenant:       "north",
		CapabilityID: p.Capability().ID,
		Revision:     p.Capability().Revision,
		Targets: []computer.TargetDrift{
			{Target: "balance_field", Found: true, StrategyIndex: 1, NodeNativePath: []uint32{1, 0, 3}},
		},
	}
	if _, err := store.RecordDriftReport(key, report, 120, p.Capability().Limits); err != nil {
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

func TestExportMemoryOverlayValidatesWithCompileAndPolicy(t *testing.T) {
	// Use the real Jarvis repo root's policies/profiles/examples via a temp copy
	// so we never pollute the working tree's .local/memory.
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	tmpRoot := t.TempDir()
	for _, rel := range []string{
		"policies/jarvis-bank.json",
		"profiles/north.json",
		"examples/balance.json",
	} {
		src, err := os.ReadFile(filepath.Join(repoRoot, rel))
		if err != nil {
			t.Fatal(err)
		}
		dst := filepath.Join(tmpRoot, rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, src, 0600); err != nil {
			t.Fatal(err)
		}
	}
	a, err := New(context.Background(), Config{Root: tmpRoot})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	p, binding, err := a.CompileForTenant("examples/balance.json", "north")
	if err != nil {
		t.Fatal(err)
	}
	key := MemoryKey{
		Application:  p.Capability().Application,
		Tenant:       "north",
		CapabilityID: p.Capability().ID,
		Revision:     p.Capability().Revision,
	}
	// Record observed rung hit + native_path for a target in examples/balance.json.
	var firstTarget string
	for name := range p.Capability().Targets {
		firstTarget = name
		break
	}
	if _, err := a.Memory().RecordRunOutcome(key, p, binding.Policy, RunMemoryUpdate{
		Completed: true,
		LocatorHits: []evidence.LocatorHit{
			{Target: firstTarget, StrategyIndex: 0, Sequence: 1},
		},
		ObservedNativePaths: map[string]map[int][]uint32{
			firstTarget: {0: {0, 1, 2}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	overlay, raw, err := a.ExportMemoryOverlay("examples/balance.json", "north")
	if err != nil {
		t.Fatalf("ExportMemoryOverlay failed: %v", err)
	}
	if overlay.Tenant != "north" || overlay.CapabilityID != p.Capability().ID || len(overlay.Targets) == 0 {
		t.Fatalf("unexpected exported overlay: %+v", overlay)
	}
	baseRaw, err := os.ReadFile(filepath.Join(tmpRoot, "examples/balance.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := workflow.CompileWithOverlay(baseRaw, raw); err != nil {
		t.Fatalf("exported overlay failed CompileWithOverlay: %v", err)
	}
}
