package app

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
)

type stubDeciderBackend struct {
	name     string
	provider string
	model    string
	priceRev string
	calls    atomic.Int32
	fn       func(ctx context.Context, q DeciderQuestion) (DeciderBackendResult, error)
}

func (s *stubDeciderBackend) Name() string          { return s.name }
func (s *stubDeciderBackend) Provider() string      { return s.provider }
func (s *stubDeciderBackend) Model() string         { return s.model }
func (s *stubDeciderBackend) PriceRevision() string { return s.priceRev }
func (s *stubDeciderBackend) Decide(ctx context.Context, q DeciderQuestion) (DeciderBackendResult, error) {
	s.calls.Add(1)
	return s.fn(ctx, q)
}

func TestJevDeciderSystemOneAndGeminiWire(t *testing.T) {
	t.Run("systemone_ok_invalid_and_auth", func(t *testing.T) {
		var mode atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch mode.Load() {
			case 0:
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"answers":{"action":{"choice":"Back","confidence":0.95}},"usage":{"cost":0.0005}}`))
			case 1:
				// Out-of-set Rule-7 violation.
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"answers":{"action":{"choice":"DeleteAccount","confidence":0.99}}}`))
			case 2:
				http.Error(w, "unauthorized", http.StatusUnauthorized)
			}
		}))
		defer srv.Close()

		spend, err := NewDailySpendTracker(filepath.Join(t.TempDir(), "spend.json"), 0.01)
		if err != nil {
			t.Fatalf("NewDailySpendTracker: %v", err)
		}
		b, err := newJevDeciderBackend(DeciderBackendConfig{
			Name:        "local-jev",
			Kind:        DeciderKindJev,
			Provider:    ProviderLocal,
			Model:       "qwen2.5-vl",
			Endpoint:    srv.URL + "/v1/systemone",
			Wire:        DeciderWireSystemOne,
			DailyCapUSD: 0.01,
		}, nil, spend)
		if err != nil {
			t.Fatalf("newJevDeciderBackend: %v", err)
		}

		q := DeciderQuestion{
			Prompt:      "Pick safe target",
			ContextText: "bank modal",
			Options:     []string{"Back", "Dismiss"},
		}
		res, err := b.Decide(context.Background(), q)
		if err != nil {
			t.Fatalf("Decide(ok): %v", err)
		}
		if res.Reading.Value != "Back" || res.Reading.Reading != DeciderAnswered {
			t.Fatalf("reading = %+v, want value=Back reading=answered", res.Reading)
		}

		// Out-of-set choice must be rejected by Rule-7 allowlist.
		mode.Store(1)
		res, err = b.Decide(context.Background(), q)
		if err != nil {
			t.Fatalf("Decide(out-of-set) err = %v, want nil with failed reading", err)
		}
		if res.Reading.Reading != DeciderFailed || res.Reading.Detail != "unknown_choice" {
			t.Fatalf("Decide(out-of-set) reading = %+v, want failed/unknown_choice", res.Reading)
		}

		// 401 must return ErrDeciderAuth.
		mode.Store(2)
		if _, err := b.Decide(context.Background(), q); !errors.Is(err, ErrDeciderAuth) {
			t.Fatalf("Decide(401) = %v, want ErrDeciderAuth", err)
		}
	})

	t.Run("gemini_wire", func(t *testing.T) {
		var sawKey string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sawKey = r.Header.Get("x-goog-api-key")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"answers":{"action":{"choice":"Dismiss","confidence":0.91}}}`))
		}))
		defer srv.Close()

		t.Setenv("TEST_JEV_GEMINI_KEY", "test-key-xyz")
		b, err := newJevDeciderBackend(DeciderBackendConfig{
			Name:     "gemini-jev",
			Kind:     DeciderKindJev,
			Provider: ProviderGemini,
			Model:    DiscoveryModel,
			Endpoint: srv.URL + "/v1beta/decisions",
			Wire:     DeciderWireGemini,
			KeyEnv:   "TEST_JEV_GEMINI_KEY",
		}, nil, nil)
		if err != nil {
			t.Fatalf("newJevDeciderBackend(gemini): %v", err)
		}
		res, err := b.Decide(context.Background(), DeciderQuestion{
			Prompt:      "Dismiss?",
			ContextText: "modal open",
			Options:     []string{"Back", "Dismiss"},
		})
		if err != nil {
			t.Fatalf("Decide(gemini): %v", err)
		}
		if res.Reading.Value != "Dismiss" || res.Reading.Reading != DeciderAnswered || sawKey != "test-key-xyz" {
			t.Fatalf("reading=%+v sawKey=%q", res.Reading, sawKey)
		}
	})
}

func TestLappiDeciderUnixSocket(t *testing.T) {
	// Keep socket path short to stay well within Unix sun_path limit.
	sockDir, err := os.MkdirTemp("/tmp", "lappi-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "d.sock")

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("net.Listen unix: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var mode atomic.Int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				r := bufio.NewReader(c)
				if _, err := r.ReadBytes('\n'); err != nil {
					return
				}
				switch mode.Load() {
				case 0:
					_, _ = c.Write([]byte(`{"schema_version":1,"status":"ok","slots":{"action":{"value":"Back","score":0.88}}}` + "\n"))
				case 1:
					_, _ = c.Write([]byte(`{"schema_version":1,"status":"ok","slots":{"action":{"noul":true}}}` + "\n"))
				case 2:
					_, _ = c.Write([]byte(`{"schema_version":1,"status":"ok","slots":{"action":{"value":"RawClick(10,20)","score":0.99}}}` + "\n"))
				}
			}(conn)
		}
	}()

	b, err := newLappiDeciderBackend(DeciderBackendConfig{
		Name:   "local-lappi",
		Kind:   DeciderKindLappi,
		Model:  "lappi-small",
		Socket: sockPath,
	})
	if err != nil {
		t.Fatalf("newLappiDeciderBackend: %v", err)
	}
	q := DeciderQuestion{Prompt: "Recover", Options: []string{"Back", "Dismiss"}}

	// Case 0: valid allowlisted choice.
	res, err := b.Decide(context.Background(), q)
	if err != nil || res.Reading.Value != "Back" || res.Reading.Reading != DeciderAnswered {
		t.Fatalf("lappi ok = (%+v, %v)", res.Reading, err)
	}

	// Case 1: noul status abstains cleanly.
	mode.Store(1)
	res, err = b.Decide(context.Background(), q)
	if err != nil || res.Reading.Value != "" || res.Reading.Reading != DeciderAbstained {
		t.Fatalf("lappi noul = (%+v, %v)", res.Reading, err)
	}

	// Case 2: out-of-set choice rejected by Rule-7.
	mode.Store(2)
	res, err = b.Decide(context.Background(), q)
	if err != nil || res.Reading.Reading != DeciderFailed || res.Reading.Detail != "unknown_choice" {
		t.Fatalf("lappi out-of-set = (%+v, %v), want failed/unknown_choice", res.Reading, err)
	}
}

func TestDeciderRouterFallbackAndAuthDisable(t *testing.T) {
	primary := &stubDeciderBackend{
		name:     "primary-auth-fail",
		provider: ProviderOpenRouter,
		model:    "m1",
		fn: func(ctx context.Context, q DeciderQuestion) (DeciderBackendResult, error) {
			return DeciderBackendResult{Reading: DeciderSlotReading{Reading: DeciderUnavailable, Detail: "auth"}}, ErrDeciderAuth
		},
	}
	secondary := &stubDeciderBackend{
		name:     "secondary-local",
		provider: ProviderLocal,
		model:    "qwen2.5-vl",
		priceRev: localPriceRevision,
		fn: func(ctx context.Context, q DeciderQuestion) (DeciderBackendResult, error) {
			return DeciderBackendResult{Reading: DeciderSlotReading{Reading: DeciderAnswered, Value: "Dismiss"}}, nil
		},
	}
	router := NewDeciderRouter(primary, secondary)
	q := DeciderQuestion{Prompt: "Recover", Options: []string{"Back", "Dismiss"}}

	res1, err := router.Route(context.Background(), q)
	if err != nil {
		t.Fatalf("Route 1: %v", err)
	}
	if res1.Primary.Backend != "secondary-local" || res1.Primary.Value != "Dismiss" {
		t.Fatalf("res1 = %+v, want secondary-local Dismiss", res1)
	}
	if primary.calls.Load() != 1 || secondary.calls.Load() != 1 {
		t.Fatalf("calls after 1st = primary:%d secondary:%d, want 1,1", primary.calls.Load(), secondary.calls.Load())
	}

	// Second call must skip auth-disabled primary completely.
	res2, err := router.Route(context.Background(), q)
	if err != nil {
		t.Fatalf("Route 2: %v", err)
	}
	if res2.Primary.Backend != "secondary-local" {
		t.Fatalf("res2 = %+v", res2)
	}
	if primary.calls.Load() != 1 || secondary.calls.Load() != 2 {
		t.Fatalf("calls after 2nd = primary:%d secondary:%d, want 1,2", primary.calls.Load(), secondary.calls.Load())
	}
}

func TestPerBackendDailySpendCapIsolation(t *testing.T) {
	ctx := context.Background()
	spendDir := t.TempDir()
	trackerA, err := NewDailySpendTracker(filepath.Join(spendDir, "a.json"), 0.01)
	if err != nil {
		t.Fatalf("NewDailySpendTracker A: %v", err)
	}
	trackerB, err := NewDailySpendTracker(filepath.Join(spendDir, "b.json"), 1.00)
	if err != nil {
		t.Fatalf("NewDailySpendTracker B: %v", err)
	}

	if err := trackerA.Allow(ctx, "decider-a"); err != nil {
		t.Fatalf("trackerA initial Allow: %v", err)
	}
	if err := trackerA.Charge(ctx, "decider-a", 0.01); err != nil {
		t.Fatalf("trackerA Charge: %v", err)
	}
	// Backend A is now exhausted.
	if err := trackerA.Allow(ctx, "decider-a"); !errors.Is(err, ErrDailyBudgetExhausted) {
		t.Fatalf("trackerA exhausted Allow = %v, want ErrDailyBudgetExhausted", err)
	}
	// Unrelated backend B must remain unaffected.
	if err := trackerB.Allow(ctx, "decider-b"); err != nil {
		t.Fatalf("trackerB Allow blocked by backend A: %v", err)
	}

	// A zero-cost local jev backend (no spend tracker) must also remain unaffected.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"answers":{"action":{"choice":"Back","confidence":0.9}}}`))
	}))
	defer srv.Close()
	localBackend, err := newJevDeciderBackend(DeciderBackendConfig{
		Name:     "local-zero-cost",
		Kind:     DeciderKindJev,
		Provider: ProviderLocal,
		Model:    "qwen2.5-vl",
		Endpoint: srv.URL + "/v1/systemone",
	}, nil, nil)
	if err != nil {
		t.Fatalf("newJevDeciderBackend local: %v", err)
	}
	res, err := localBackend.Decide(ctx, DeciderQuestion{Prompt: "Recover", Options: []string{"Back"}})
	if err != nil || res.Reading.Reading != DeciderAnswered || res.Reading.Value != "Back" {
		t.Fatalf("localBackend Decide = (%+v, %v), want answered Back", res.Reading, err)
	}
}

func TestAssistShadowIsolationAndEvidence(t *testing.T) {
	nodes := []computer.Node{
		{ID: "n1", Role: "button", Name: "Back", Enabled: true},
		{ID: "n2", Role: "button", Name: "Dismiss", Enabled: true},
	}
	a, entry, run, _ := newAssistTestApp(t, true, nodes)

	primary := &stubDeciderBackend{
		name:     "primary-local",
		provider: ProviderLocal,
		model:    "qwen2.5-vl",
		priceRev: localPriceRevision,
		fn: func(ctx context.Context, q DeciderQuestion) (DeciderBackendResult, error) {
			return DeciderBackendResult{Reading: DeciderSlotReading{Reading: DeciderAnswered, Value: "Back"}}, nil
		},
	}
	shadow := &stubDeciderBackend{
		name:     "shadow-openrouter",
		provider: ProviderOpenRouter,
		model:    "google/gemini-2.5-flash",
		priceRev: catalogPriceRevision,
		fn: func(ctx context.Context, q DeciderQuestion) (DeciderBackendResult, error) {
			return DeciderBackendResult{Reading: DeciderSlotReading{Reading: DeciderAnswered, Value: "Dismiss"}}, nil
		},
	}
	var disagreed atomic.Bool
	a.assistDecider = func() *DeciderRouter {
		r := NewDeciderRouter(primary)
		r.Shadow = shadow
		r.ShadowGrace = 500 * time.Millisecond
		r.OnDisagree = func(p, s DeciderSlotReading) { disagreed.Store(true) }
		return r
	}

	if err := a.Assist("run-1"); err != nil {
		t.Fatalf("Assist: %v", err)
	}
	waitForCondition(t, 5*time.Second, "assist completion", func() bool {
		v, err := a.GetSince("run-1", 0)
		return err == nil && !v.AssistanceReadiness.Running && v.AssistanceReadiness.Used
	})

	if !disagreed.Load() {
		t.Fatal("expected OnDisagree callback to fire when primary=Back and shadow=Dismiss")
	}
	// Shadow must NEVER emit an extra computer.Control.
	controls := run.sentControls()
	if len(controls) != 1 || controls[0].Kind != "assisted_action" || controls[0].Action.TargetID != "n1" {
		t.Fatalf("sent controls = %+v, want exactly 1 assisted_action control for n1", controls)
	}

	// Verify assistance.json records role, provider, model, price_revision, and shadow telemetry.
	raw, err := os.ReadFile(filepath.Join(entry.view.EvidenceDir, "assistance.json"))
	if err != nil {
		t.Fatalf("read assistance.json: %v", err)
	}
	var ev AssistanceEvidence
	if err := json.Unmarshal(raw, &ev); err != nil {
		t.Fatalf("unmarshal assistance.json: %v", err)
	}
	if ev.Role != RoleDecider || ev.Provider != ProviderLocal || ev.Model != "qwen2.5-vl" || ev.PriceRevision != localPriceRevision {
		t.Fatalf("evidence identity = %+v", ev)
	}
	if ev.Primary.Value != "Back" || ev.Primary.Reading != DeciderAnswered {
		t.Fatalf("evidence primary = %+v, want answered Back", ev.Primary)
	}
	if ev.Shadow == nil || ev.Shadow.Value != "Dismiss" || ev.Shadow.Reading != DeciderAnswered {
		t.Fatalf("evidence shadow = %+v, want answered Dismiss", ev.Shadow)
	}
}

func TestAssistSlowShadowDoesNotBlockPrimaryDeadline(t *testing.T) {
	nodes := []computer.Node{
		{ID: "n1", Role: "button", Name: "Back", Enabled: true},
	}
	a, _, run, _ := newAssistTestApp(t, true, nodes)

	var shadowCanceled atomic.Bool
	primary := &stubDeciderBackend{
		name:     "fast-primary",
		provider: ProviderLocal,
		model:    "qwen2.5-vl",
		priceRev: localPriceRevision,
		fn: func(ctx context.Context, q DeciderQuestion) (DeciderBackendResult, error) {
			return DeciderBackendResult{Reading: DeciderSlotReading{Reading: DeciderAnswered, Value: "Back"}}, nil
		},
	}
	slowShadow := &stubDeciderBackend{
		name:     "hung-shadow",
		provider: ProviderOpenRouter,
		model:    "slow-model",
		fn: func(ctx context.Context, q DeciderQuestion) (DeciderBackendResult, error) {
			select {
			case <-ctx.Done():
				shadowCanceled.Store(true)
				return DeciderBackendResult{Reading: DeciderSlotReading{Reading: DeciderUnavailable, Detail: "deadline"}}, ctx.Err()
			case <-time.After(5 * time.Second):
				return DeciderBackendResult{Reading: DeciderSlotReading{Reading: DeciderAnswered, Value: "Back"}}, nil
			}
		},
	}
	var routerRef *DeciderRouter
	a.assistDecider = func() *DeciderRouter {
		r := NewDeciderRouter(primary)
		r.Shadow = slowShadow
		r.ShadowGrace = 40 * time.Millisecond
		routerRef = r
		return r
	}

	start := time.Now()
	if err := a.Assist("run-1"); err != nil {
		t.Fatalf("Assist: %v", err)
	}
	waitForCondition(t, 2*time.Second, "fast primary completion", func() bool {
		v, err := a.GetSince("run-1", 0)
		return err == nil && !v.AssistanceReadiness.Running && v.AssistanceReadiness.Used
	})
	elapsed := time.Since(start)

	if elapsed > 1*time.Second {
		t.Fatalf("assist blocked on slow shadow: elapsed=%v, want <1s", elapsed)
	}
	if len(run.sentControls()) != 1 {
		t.Fatalf("sentControls = %d, want 1", len(run.sentControls()))
	}
	// Give the canceled goroutine a tiny moment to observe ctx.Done() if needed.
	deadline := time.Now().Add(200 * time.Millisecond)
	for !shadowCanceled.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !shadowCanceled.Load() {
		t.Fatal("expected slow shadow context to be canceled after ShadowGrace")
	}
	if routerRef == nil || routerRef.ShadowErrors() < 1 {
		t.Fatalf("expected ShadowErrors >= 1, got %v", routerRef)
	}
}
