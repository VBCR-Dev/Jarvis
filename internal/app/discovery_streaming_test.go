package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

type fakeStreamingDesktop struct {
	mu            sync.Mutex
	obsSeq        int
	nodes         []computer.Node
	pngBase64     string
	actions       []computer.Action
	approvals     []computer.Action
	approveErr    error
	approveID     string
	axCh          chan computer.Observation
	onAct         func(a computer.Action)
	observeMillis uint64
}

func newFakeStreamingDesktop(t *testing.T, withAXPush bool) *fakeStreamingDesktop {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 100, 80))); err != nil {
		t.Fatal(err)
	}
	memberVal := ""
	balanceVal := "$0.00"
	b := computer.Bounds{X: 10, Y: 10, Width: 80, Height: 20}
	d := &fakeStreamingDesktop{
		pngBase64: base64.StdEncoding.EncodeToString(buf.Bytes()),
		approveID: "approval-human-1",
		nodes: []computer.Node{
			{ID: "n-member", Role: "text_field", Name: "Member ID", Value: &memberVal, Bounds: &b, Enabled: true, Editable: true},
			{ID: "n-search", Role: "button", Name: "Search", Bounds: &b, Enabled: true},
			{ID: "n-balance", Role: "text_field", Name: "Balance", Value: &balanceVal, Bounds: &b, Enabled: true},
			{ID: "n-confirm", Role: "button", Name: "Confirm creation", Bounds: &b, Enabled: true},
		},
	}
	if withAXPush {
		d.axCh = make(chan computer.Observation, 16)
	}
	return d
}

func (d *fakeStreamingDesktop) SubscribeAX(ctx context.Context) (<-chan computer.Observation, error) {
	if d.axCh == nil {
		return nil, errors.New("no ax push")
	}
	return d.axCh, nil
}

func (d *fakeStreamingDesktop) snapshotLocked(s computer.Session) computer.Observation {
	d.obsSeq++
	now := uint64(time.Now().UnixMilli())
	if d.observeMillis > 0 {
		now = d.observeMillis
	}
	nodes := make([]computer.Node, len(d.nodes))
	copy(nodes, d.nodes)
	return computer.Observation{
		ID:               fmt.Sprintf("obs-%d", d.obsSeq),
		Epoch:            s.Epoch,
		CapturedAtMillis: now,
		TreeAtMillis:     now,
		Window:           s.Window,
		Nodes:            nodes,
		Complete:         true,
		Screenshot: computer.Screenshot{
			MIMEType: "image/png",
			Base64:   d.pngBase64,
			Width:    100,
			Height:   80,
		},
	}
}

func (d *fakeStreamingDesktop) Observe(_ context.Context, s computer.Session) (computer.Observation, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.snapshotLocked(s), nil
}

func (d *fakeStreamingDesktop) Resolve(_ context.Context, _ computer.Session, _ string, sel computer.Selector) (computer.Node, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, n := range d.nodes {
		if (sel.Name == "" || n.Name == sel.Name) && (sel.Role == "" || n.Role == sel.Role) {
			return n, nil
		}
	}
	return computer.Node{}, fmt.Errorf("node not found: %+v", sel)
}

func (d *fakeStreamingDesktop) Act(_ context.Context, s computer.Session, a computer.Action) (computer.Receipt, error) {
	d.mu.Lock()
	d.actions = append(d.actions, a)
	if a.TargetID == "n-search" {
		v := "$42.50"
		d.nodes[2].Value = &v
	}
	obs := d.snapshotLocked(s)
	axCh := d.axCh
	cb := d.onAct
	d.mu.Unlock()
	if cb != nil {
		cb(a)
	}
	if axCh != nil {
		axCh <- obs
	}
	return computer.Receipt{
		ActionID:           a.ActionID,
		Delivery:           "delivered",
		DispatchedAtMillis: uint64(time.Now().UnixMilli()),
		Verified:           true,
	}, nil
}

func (d *fakeStreamingDesktop) Approve(_ context.Context, _ computer.Session, a computer.Action) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.approvals = append(d.approvals, a)
	if d.approveErr != nil {
		return "", d.approveErr
	}
	return d.approveID, nil
}

func (d *fakeStreamingDesktop) Control(_ context.Context, s computer.Session, _ string) (computer.Session, error) {
	return s, nil
}

func (d *fakeStreamingDesktop) Resume(_ context.Context, s computer.Session, _ string) (computer.Session, error) {
	return s, nil
}

func (d *fakeStreamingDesktop) HumanAct(_ context.Context, _ computer.Session, a computer.Action) (computer.Receipt, error) {
	return computer.Receipt{ActionID: a.ActionID, Delivery: "delivered", Verified: true}, nil
}

func testBankSession() computer.Session {
	return computer.Session{
		ID:    "sess-1",
		RunID: "run-1",
		Epoch: 1,
		Window: computer.Window{
			PID:             4242,
			ID:              99,
			Title:           "North Bank",
			ProcessIdentity: "bank-demo",
			Bounds:          computer.Bounds{Width: 100, Height: 80},
			Foreground:      true,
			Scale:           1,
		},
	}
}

func TestStreamingDiscoveryDispatchesBeforeEOFAndPublishesCapability(t *testing.T) {
	root := t.TempDir()
	evidenceDir := filepath.Join(root, "evidence")
	if err := os.MkdirAll(evidenceDir, 0o700); err != nil {
		t.Fatal(err)
	}
	a, err := New(context.Background(), Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	provider, err := DecodeStreamLineFixture(defaultStreamingDiscoveryFixture, defaultStreamingDiscoveryFixtureName)
	if err != nil {
		t.Fatal(err)
	}

	var (
		chunksYielded     atomic.Int32
		firstActionChunks int32 = -1
	)
	provider.OnChunkYielded = func(_, _ int, _ string) {
		chunksYielded.Add(1)
	}

	desktop := newFakeStreamingDesktop(t, true)
	desktop.onAct = func(_ computer.Action) {
		if firstActionChunks < 0 {
			firstActionChunks = chunksYielded.Load()
		}
	}

	s := testBankSession()
	inputs := map[string]workflow.Value{"member_id": {Type: "string", Text: "SECRET-MEMBER-999"}}
	params := []workflow.Parameter{{Name: "member_id", Type: "string", Sensitive: true}}
	privacy := computer.PrivacyPolicy{
		PID:      s.Window.PID,
		WindowID: s.Window.ID,
		Watched:  []string{"SECRET-MEMBER-999"},
	}
	clean := func(text string) string { return redactWatched(text, privacy.Watched) }

	e := &runEntry{
		startedAt: time.Now().UTC(),
		done:      make(chan struct{}),
		view: RunView{
			RunID:       s.RunID,
			EvidenceDir: evidenceDir,
			DiscoveryProgress: &DiscoveryProgress{
				MaxModelSteps: discoveryMaxModelSteps,
				MaxActions:    discoveryMaxActions,
				Budget:        discoveryBudgetSummary(budget.Snapshot{}),
			},
		},
	}
	log := session.NewLog()
	log.SetSensitiveScrubber(clean)

	var recorded []computer.Record
	outcome, err := runStreamingDiscovery(context.Background(), streamingPlannerConfig{
		Provider:     provider,
		Models:       resolveDiscoveryModels(DiscoveryRequest{}),
		SystemPrompt: discoverySystemPrompt(DiscoveryPromptRevision),
		Desktop:      desktop,
		Session:      &s,
		Privacy:      privacy,
		Application:  "jarvis-bank",
		Params:       params,
		Inputs:       inputs,
		Scrubber:     clean,
		Record: func(r computer.Record) error {
			recorded = append(recorded, r)
			return nil
		},
		Publish: func(cap workflow.Capability) ([]byte, error) {
			return writePublishedCapability(a, e, cap)
		},
		Log:    log,
		Entry:  e,
		Wakeup: NewAXWakeup(),
		Decider: &SplitDecider{
			DoneDecider: funcDecider{fn: func(_ context.Context, qs []DecisionQuestion) ([]DecisionAnswer, error) {
				out := make([]DecisionAnswer, len(qs))
				for i, q := range qs {
					out[i] = DecisionAnswer{Kind: q.Kind, Verdict: true, Reason: "ax updated", Model: DiscoveryDoneModel}
				}
				return out, nil
			}},
			RiskDecider: funcDecider{fn: func(_ context.Context, qs []DecisionQuestion) ([]DecisionAnswer, error) {
				out := make([]DecisionAnswer, len(qs))
				for i, q := range qs {
					out[i] = DecisionAnswer{Kind: q.Kind, Verdict: false, Reason: "safe", Model: DiscoveryRiskModel}
				}
				return out, nil
			}},
		},
	}, "Look up member balance\nAvailable input references: member_id")
	if err != nil {
		t.Fatalf("runStreamingDiscovery: %v", err)
	}
	if !outcome.Published {
		t.Fatal("expected capability to be published")
	}

	// Verify first UI action dispatched BEFORE the stream reached EOF (all 7 chunks).
	totalChunks := chunksYielded.Load()
	if firstActionChunks <= 0 || firstActionChunks >= totalChunks {
		t.Fatalf("first action dispatched at chunk %d of %d, want strictly before EOF", firstActionChunks, totalChunks)
	}

	// Verify published schema v1 capability and discovered-capability.json artifact.
	capBytes, err := os.ReadFile(filepath.Join(evidenceDir, "discovered-capability.json"))
	if err != nil {
		t.Fatalf("missing discovered-capability.json: %v", err)
	}
	if _, err := workflow.Compile(capBytes); err != nil {
		t.Fatalf("discovered-capability.json failed workflow.Compile: %v", err)
	}
	if outcome.Capability.SchemaVersion != 1 || outcome.Capability.ID != "bank.balance" {
		t.Fatalf("unexpected published capability: %+v", outcome.Capability)
	}

	// Verify sensitive value never leaked into session log or records.
	rawLog, _ := json.Marshal(log.Events())
	if strings.Contains(string(rawLog), "SECRET-MEMBER-999") {
		t.Fatal("sensitive input leaked into session log")
	}
	rawRecs, _ := json.Marshal(recorded)
	if strings.Contains(string(rawRecs), "SECRET-MEMBER-999") {
		t.Fatal("sensitive input leaked into computer records")
	}
	if _, err := session.RestoreLog(log.Events()); err != nil {
		t.Fatalf("session.RestoreLog failed: %v", err)
	}
}

func TestStreamingDiscoveryChangeEffectRequiresHumanApproval(t *testing.T) {
	desktop := newFakeStreamingDesktop(t, false)
	desktop.approveErr = errors.New("operator denied confirmation")

	provider := NewStreamLineReplayProvider(StreamLineFixture{
		Turns: []StreamLineTurn{
			{
				Chunks: []string{
					"observe\n",
					`step {"kind":"press","name":"Confirm creation","rationale":"Final account creation button","stability":"semantic"}` + "\n",
				},
			},
		},
	})
	s := testBankSession()
	_, err := runStreamingDiscovery(context.Background(), streamingPlannerConfig{
		Provider:    provider,
		Desktop:     desktop,
		Session:     &s,
		Privacy:     computer.PrivacyPolicy{PID: s.Window.PID, WindowID: s.Window.ID},
		Application: "jarvis-bank",
	}, "create account")
	if err == nil || !strings.Contains(err.Error(), "human approval required") {
		t.Fatalf("err = %v, want human approval required", err)
	}
	if len(desktop.approvals) != 1 {
		t.Fatalf("approvals = %d, want 1", len(desktop.approvals))
	}
	if len(desktop.actions) != 0 {
		t.Fatalf("change-effect action ran speculatively without approval: %+v", desktop.actions)
	}
}

func TestStreamDropPreDispatchRetriesOnceAutomatically(t *testing.T) {
	desktop := newFakeStreamingDesktop(t, false)
	provider := NewStreamLineReplayProvider(StreamLineFixture{
		Turns: []StreamLineTurn{
			{
				// Drops immediately before any desktop action is dispatched.
				Chunks:       []string{"<think>planning...</think>\n"},
				DropAfterIdx: 1,
				DropErr:      "tls: bad record mac",
			},
			{
				Chunks: []string{
					"observe\n",
					`step {"kind":"press","name":"Search","rationale":"Search button","stability":"semantic"}` + "\n",
					"done\n",
				},
				Usage: llm.Usage{InputTokens: 15, OutputTokens: 10},
			},
		},
	})

	s := testBankSession()
	outcome, err := runStreamingDiscovery(context.Background(), streamingPlannerConfig{
		Provider:    provider,
		Desktop:     desktop,
		Session:     &s,
		Privacy:     computer.PrivacyPolicy{PID: s.Window.PID, WindowID: s.Window.ID},
		Application: "jarvis-bank",
	}, "search member")
	if err != nil {
		t.Fatalf("expected pre-dispatch TLS drop retry to succeed, got: %v", err)
	}
	if outcome.StreamRetries != 1 {
		t.Fatalf("StreamRetries = %d, want 1", outcome.StreamRetries)
	}
	if len(desktop.actions) != 1 {
		t.Fatalf("desktop actions = %d, want 1", len(desktop.actions))
	}
}

func TestStreamDropPostAckNeverReplaysAndInvokesReconciliation(t *testing.T) {
	desktop := newFakeStreamingDesktop(t, false)
	provider := NewStreamLineReplayProvider(StreamLineFixture{
		Turns: []StreamLineTurn{
			{
				Chunks: []string{
					"observe\n",
					`step {"kind":"press","name":"Search","rationale":"Search button","stability":"semantic"}` + "\n",
					`step {"kind":"extract","name":"Balance","output":"balance","output_type":"money","rationale":"Balance field","stability":"semantic"}` + "\n",
				},
				// Drop AFTER chunk 1 (Search press) has already been dispatched and acked.
				DropAfterIdx: 2,
				DropErr:      "unexpected EOF",
			},
			{
				// This second turn must NEVER be consumed because post-ack replay is forbidden.
				Chunks: []string{"done\n"},
			},
		},
	})

	s := testBankSession()
	e := &runEntry{
		startedAt: time.Now().UTC(),
		done:      make(chan struct{}),
		view:      RunView{RunID: s.RunID},
	}
	var (
		warnings   []computer.Record
		reconciled *Reconciliation
	)
	outcome, err := runStreamingDiscovery(context.Background(), streamingPlannerConfig{
		Provider:    provider,
		Desktop:     desktop,
		Session:     &s,
		Privacy:     computer.PrivacyPolicy{PID: s.Window.PID, WindowID: s.Window.ID},
		Application: "jarvis-bank",
		Entry:       e,
		Record: func(r computer.Record) error {
			if r.Kind == "warning" {
				warnings = append(warnings, r)
			}
			return nil
		},
		PersistReconc: func(r Reconciliation) error {
			cp := r
			reconciled = &cp
			return nil
		},
	}, "search member")
	if err == nil {
		t.Fatal("expected error on post-ack stream drop")
	}
	if !outcome.PostAckStreamDrop || !outcome.Reconciled {
		t.Fatalf("expected PostAckStreamDrop=true Reconciled=true, got %+v", outcome)
	}
	if outcome.StreamRetries != 0 {
		t.Fatalf("StreamRetries = %d, want 0 (never replay after ack)", outcome.StreamRetries)
	}
	if len(desktop.actions) != 1 {
		t.Fatalf("desktop actions = %d, want 1 (must not replay)", len(desktop.actions))
	}
	if len(provider.Requests()) != 1 {
		t.Fatalf("provider requests = %d, want 1 (second turn must not be requested)", len(provider.Requests()))
	}
	if len(warnings) != 1 || warnings[0].Stage != "stream_drop_post_ack" {
		t.Fatalf("expected stream_drop_post_ack warning, got %+v", warnings)
	}
	if reconciled == nil || reconciled.Status != "observed" || reconciled.Acceptance != "incomplete" {
		t.Fatalf("expected observed incomplete reconciliation, got %+v", reconciled)
	}
	if e.view.State.Phase != workflow.Unknown {
		t.Fatalf("view.State.Phase = %q, want %q", e.view.State.Phase, workflow.Unknown)
	}
}

func TestAXWakeupTriggersImmediatelyWithout100msSleep(t *testing.T) {
	wakeup := NewAXWakeup()
	initialVal := "$0.00"
	updatedVal := "$125.00"
	sameScreenshot := computer.Screenshot{MIMEType: "image/png", Base64: "identical-pixels", Width: 100, Height: 80}

	obs1 := computer.Observation{
		ID:         "obs-1",
		Nodes:      []computer.Node{{ID: "bal", Role: "text_field", Name: "Balance", Value: &initialVal, Enabled: true}},
		Screenshot: sameScreenshot,
	}
	wakeup.Notify(obs1)
	prevFP := AXElementFingerprint(obs1.Nodes)

	start := time.Now()
	go func() {
		time.Sleep(5 * time.Millisecond)
		// Same screenshot bytes (no pixel diff), only ax.elements changed.
		wakeup.Notify(computer.Observation{
			ID:         "obs-2",
			Nodes:      []computer.Node{{ID: "bal", Role: "text_field", Name: "Balance", Value: &updatedVal, Enabled: true}},
			Screenshot: sameScreenshot,
		})
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	got, changed, err := wakeup.WaitForChange(ctx, prevFP, nil)
	elapsed := time.Since(start)
	if err != nil || !changed || got.ID != "obs-2" {
		t.Fatalf("WaitForChange = (%+v, %t, %v)", got, changed, err)
	}
	if elapsed >= 50*time.Millisecond {
		t.Fatalf("AX wakeup took %s, expected immediate wake well below 100ms polling sleep", elapsed)
	}
}

func BenchmarkAXWakeupNotification(b *testing.B) {
	wakeup := NewAXWakeup()
	v1 := "0"
	wakeup.Notify(computer.Observation{ID: "init", Nodes: []computer.Node{{ID: "n1", Role: "text_field", Name: "Status", Value: &v1}}})

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, prevFP, _ := wakeup.Latest()
		val := fmt.Sprintf("%d", i+1)
		go wakeup.Notify(computer.Observation{
			ID:    val,
			Nodes: []computer.Node{{ID: "n1", Role: "text_field", Name: "Status", Value: &val}},
		})
		if _, _, err := wakeup.WaitForChange(context.Background(), prevFP, nil); err != nil {
			b.Fatal(err)
		}
	}
}
