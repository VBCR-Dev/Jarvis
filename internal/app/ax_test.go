package app

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
)

func TestAXObserveAndQueryNonLockingAndScrubbed(t *testing.T) {
	log := filepath.Join(t.TempDir(), "ops")
	t.Setenv("JARVIS_DIAGNOSTIC_LOG", log)
	a := diagnosticDiscoveryApp(t, "Diagnostic bank")
	const apiSecret = "synthetic-ax-secret-token-98765"
	a.credentials.Set("gemini", credentials.NewSecret(apiSecret, "test"))
	ctx := context.Background()

	// 1. Standalone observe without any session open leaves ActiveCount == 0.
	obsRes, err := a.ObserveAX(ctx, AXObserveRequest{Tenant: "north", PID: 1})
	if err != nil {
		t.Fatalf("ObserveAX: %v", err)
	}
	if obsRes.Tenant != "north" || obsRes.Application != BankApplication || obsRes.NodeCount == 0 {
		t.Fatalf("unexpected ObserveAX result: %+v", obsRes)
	}
	if !strings.HasPrefix(obsRes.Snapshot, "[AX SNAPSHOT]") {
		t.Fatalf("ObserveAX snapshot missing axdiff header: %q", obsRes.Snapshot)
	}
	if a.ActiveCount() != 0 {
		t.Fatalf("ActiveCount = %d after ObserveAX, want 0 (no session or desktop lock)", a.ActiveCount())
	}

	// 2. Open an interactive session holding the desktop lock, then verify
	// jarvis.ax.observe and jarvis.ax.query still succeed without acquiring it.
	view := openTestSession(t, a, sessionRequest())
	defer func() {
		_, _ = a.CloseSession(ctx, SessionCloseRequest{SessionID: view.SessionID})
	}()
	if a.ActiveCount() != 1 {
		t.Fatalf("ActiveCount = %d while session open, want 1", a.ActiveCount())
	}

	qRes, err := a.QueryAX(ctx, AXQueryRequest{
		Tenant: "north",
		PID:    1,
		Role:   "text_field",
	})
	if err != nil {
		t.Fatalf("QueryAX while desktop locked: %v", err)
	}
	if qRes.Matched == 0 || len(qRes.Nodes) == 0 {
		t.Fatalf("QueryAX matched no text fields: %+v", qRes)
	}
	for _, n := range qRes.Nodes {
		if !strings.EqualFold(n.Role, "text_field") {
			t.Errorf("QueryAX returned non-matching node: %+v", n)
		}
		// Member ID is in jarvis-bank.json sensitive_targets; any value must be redacted.
		if n.Name == "Member ID" && n.Value != "" && n.Value != "[redacted]" {
			t.Errorf("sensitive target Member ID was not scrubbed: %q", n.Value)
		}
	}
	if !strings.HasPrefix(qRes.Snapshot, "[AX SNAPSHOT]") {
		t.Fatalf("QueryAX snapshot missing axdiff header: %q", qRes.Snapshot)
	}
	if strings.Contains(qRes.Snapshot, apiSecret) {
		t.Fatal("QueryAX leaked credential secret")
	}

	// Verify broker never received act or focus calls from AX inspection.
	if ops := brokerOps(t, log); slices.Contains(ops, "act") || slices.Contains(ops, "focus") {
		t.Fatalf("AX inspection sent mutating/focusing broker ops: %v", ops)
	}
}

func TestScrubAXObservationRedactsSensitiveAndSecrets(t *testing.T) {
	a, _ := agentApp(t)
	const apiSecret = "synthetic-ax-secret-token-98765"
	a.credentials.Set("gemini", credentials.NewSecret(apiSecret, "test"))
	policy := PolicyDocument{
		SensitiveTargets: []PolicySelector{{Role: "text_field", Name: "API Token"}},
	}
	pwVal := "hunter2"
	tokVal := "tok-secret-123"
	noteVal := "bearer " + apiSecret
	raw := computer.Observation{
		ID:       "obs-1",
		Complete: true,
		Surface:  computer.Surface{Title: "WayLode " + apiSecret},
		Nodes: []computer.Node{
			{ID: "n1", Role: "password", Name: "Password", Value: &pwVal, Secure: true, Enabled: true},
			{ID: "n2", Role: "text_field", Name: "API Token", Value: &tokVal, Enabled: true, Editable: true},
			{ID: "n3", Role: "static_text", Name: "Status", Value: &noteVal, Enabled: true},
		},
	}
	clean := a.scrubAXObservation(raw, policy)
	if strings.Contains(clean.Surface.Title, apiSecret) {
		t.Fatalf("Surface.Title leaked secret: %q", clean.Surface.Title)
	}
	if *clean.Nodes[0].Value != "[redacted]" {
		t.Fatalf("password node value = %q, want [redacted]", *clean.Nodes[0].Value)
	}
	if *clean.Nodes[1].Value != "[redacted]" {
		t.Fatalf("sensitive target value = %q, want [redacted]", *clean.Nodes[1].Value)
	}
	if strings.Contains(*clean.Nodes[2].Value, apiSecret) {
		t.Fatalf("normal node value leaked credential secret: %q", *clean.Nodes[2].Value)
	}
}

func TestAXRequiresReviewedProfileAndExplicitPIDForNonBank(t *testing.T) {
	a, err := New(context.Background(), Config{Root: "../.."})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	// WayLode reference profile + policy must load cleanly through the desktop profile loader.
	binding, err := a.profile("waylode")
	if err != nil {
		t.Fatalf("profile(waylode) failed: %v", err)
	}
	if binding.Profile.Application != "waylode" || binding.Policy.UnattendedChange {
		t.Fatalf("unexpected waylode binding: %+v", binding.Profile)
	}

	ctx := context.Background()
	// Non-bank profile requires explicit PID.
	if _, err := a.ObserveAX(ctx, AXObserveRequest{Tenant: "waylode", PID: 0}); err == nil || !strings.Contains(strings.ToLower(err.Error()), "pid") {
		t.Fatalf("ObserveAX(waylode, pid=0) = %v, want PID required error", err)
	}
	if _, err := a.QueryAX(ctx, AXQueryRequest{Tenant: "waylode", PID: 0}); err == nil || !strings.Contains(strings.ToLower(err.Error()), "pid") {
		t.Fatalf("QueryAX(waylode, pid=0) = %v, want PID required error", err)
	}
	// Unknown profile is refused.
	if _, err := a.ObserveAX(ctx, AXObserveRequest{Tenant: "nonexistent", PID: 42}); err == nil {
		t.Fatal("ObserveAX accepted unknown tenant profile")
	}
	// Inputs profile (vani) is refused by desktop loader.
	if _, err := a.ObserveAX(ctx, AXObserveRequest{Tenant: "vani", PID: 42}); err == nil {
		t.Fatal("ObserveAX accepted inputs profile vani")
	}
}
