package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/evidence"
	"github.com/bharathvbcr/Jarvis/internal/trace"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func TestResolveDiscoveryModeDefaultsToDryRun(t *testing.T) {
	mode, err := resolveDiscoveryMode(DiscoveryRequest{})
	if err != nil || mode != DiscoveryModeDryRun {
		t.Fatalf("default mode = (%q, %v), want (%q, nil)", mode, err, DiscoveryModeDryRun)
	}
	if mode, err := resolveDiscoveryMode(DiscoveryRequest{Live: true}); err != nil || mode != DiscoveryModeLive {
		t.Fatalf("live mode = (%q, %v), want (%q, nil)", mode, err, DiscoveryModeLive)
	}
	if mode, err := resolveDiscoveryMode(DiscoveryRequest{Guide: true}); err != nil || mode != DiscoveryModeGuide {
		t.Fatalf("guide mode = (%q, %v), want (%q, nil)", mode, err, DiscoveryModeGuide)
	}
	if _, err := resolveDiscoveryMode(DiscoveryRequest{Live: true, Guide: true}); err == nil {
		t.Fatal("expected error when both Live and Guide are true")
	}
	if _, err := resolveDiscoveryMode(DiscoveryRequest{Mode: "bogus"}); err == nil {
		t.Fatal("expected error for unsupported mode")
	}
}

func diagnosticDiscoveryApp(t *testing.T, title string) *App {
	t.Helper()
	a, _ := diagnosticApp(t, title)
	profilePath := filepath.Join(a.cfg.Root, "profiles", "north.json")
	raw, err := os.ReadFile(profilePath)
	if err != nil {
		t.Fatal(err)
	}
	var profile Profile
	if err := json.Unmarshal(raw, &profile); err != nil {
		t.Fatal(err)
	}
	profile.Parameters = []workflow.Parameter{{Name: "member_id", Type: "string", Sensitive: true}}
	updated, err := json.Marshal(profile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(profilePath, updated, 0o600); err != nil {
		t.Fatal(err)
	}
	return a
}

func TestDiscoverDefaultsToDryRunWithV2SixClockJournal(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")
	opLog := filepath.Join(t.TempDir(), "ops.log")
	t.Setenv("JARVIS_DIAGNOSTIC_LOG", opLog)

	a := diagnosticDiscoveryApp(t, "Diagnostic bank")
	id, err := a.Discover(DiscoveryRequest{
		Tenant:   "north",
		Task:     "Look up the member balance and publish bank.balance.",
		Inputs:   map[string]workflow.Value{"member_id": {Type: "string", Text: "synthetic-private-member"}},
		PID:      1,
		Provider: DiscoveryProviderFixture,
	})
	if err != nil {
		t.Fatalf("Discover failed: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	v, err := a.Wait(ctx, id)
	if err != nil {
		t.Fatalf("Wait failed: %v", err)
	}
	if v.Error != "" {
		t.Fatalf("dry-run discovery failed: %s", v.Error)
	}
	if v.DiscoveryProgress == nil {
		t.Fatal("DiscoveryProgress missing")
	}
	if v.DiscoveryProgress.Mode != DiscoveryModeDryRun {
		t.Fatalf("DiscoveryProgress.Mode = %q, want %q", v.DiscoveryProgress.Mode, DiscoveryModeDryRun)
	}
	if v.DiscoveryProgress.Clocks.Samples == 0 {
		t.Fatalf("expected six-clock samples > 0, got %+v", v.DiscoveryProgress.Clocks)
	}

	// Verify zero mutating broker ops were dispatched during default dry-run.
	opsRaw, err := os.ReadFile(opLog)
	if err != nil {
		t.Fatalf("read broker op log: %v", err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(opsRaw)), "\n") {
		if line == "act" || line == "human_act" || line == "approve" {
			t.Fatalf("dry-run discovery dispatched mutating broker op %q", line)
		}
	}

	// Verify events.jsonl has 0600 permissions, passes v2 journal verification,
	// replays into an aligned six-clock table, and leaks zero watched inputs.
	eventsPath := filepath.Join(v.EvidenceDir, "events.jsonl")
	info, err := os.Stat(eventsPath)
	if err != nil {
		t.Fatalf("stat events.jsonl: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("events.jsonl permissions = %o, want 0600", perm)
	}
	ver, err := evidence.VerifyJournalFile(eventsPath)
	if err != nil {
		t.Fatalf("VerifyJournalFile failed: %v", err)
	}
	if ver.SchemaVersion != computer.RecordSchemaV2 || ver.TimingCount == 0 {
		t.Fatalf("unexpected journal verification: %+v", ver)
	}
	rawEvents, err := os.ReadFile(eventsPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawEvents), "synthetic-private-member") {
		t.Fatal("watched input leaked into v2 events.jsonl")
	}
	replayed, err := trace.ReplayEventsJSONL(nil, rawEvents, nil)
	if err != nil {
		t.Fatalf("ReplayEventsJSONL failed: %v", err)
	}
	if len(replayed.Timings) == 0 || !strings.Contains(replayed.TimingTable, "OBS(ms)") || !strings.Contains(replayed.TimingTable, "dry-run") {
		t.Fatalf("expected aligned six-clock table for dry-run, got:\n%s", replayed.TimingTable)
	}
}

func TestGuideModeBlocksMutatingVerbsAndScrubsOverlayLabels(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")
	opLog := filepath.Join(t.TempDir(), "ops.log")
	overlayLog := filepath.Join(t.TempDir(), "overlays.log")
	t.Setenv("JARVIS_DIAGNOSTIC_LOG", opLog)
	t.Setenv("JARVIS_DIAGNOSTIC_OVERLAY_LOG", overlayLog)

	// Verify privacy scrubbing on v2 journal timing records and overlay commands directly.
	scrubber := credentials.NewScrubber()
	secretKey := "AIzaSySecretDemoKey1234567890abcdef"
	watched := []string{"synthetic-private-member", secretKey}
	clean := func(text string) string {
		return redactWatched(scrubber.Clean(text), watched)
	}

	dir := t.TempDir()
	journal, err := openDesktopJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	journal.setScrubber(clean)
	timing := &computer.ActionTiming{
		ObservationMS: 10, TransportMS: 1, InferenceMS: 20, DispatchMS: 2,
		AppResponseMS: 0, FeedbackMS: 1, LineMS: 34, TotalMS: 35,
		Action: "overlay_callout", Mode: DiscoveryModeGuide,
		Label: "Enter synthetic-private-member using " + secretKey,
	}
	if _, _, err := journal.append(computer.Record{
		Kind:     "guide_overlay",
		Stage:    "guide_overlay",
		ActionID: "run:overlay_01",
		Actor:    "discovery",
		Epoch:    1,
		Timing:   timing,
	}, 1); err != nil {
		t.Fatal(err)
	}
	if err := journal.file.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "synthetic-private-member") || strings.Contains(string(raw), secretKey) {
		t.Fatalf("privacy leak in v2 journal timing record: %s", raw)
	}
	if _, err := evidence.VerifyJournalBytes(raw); err != nil {
		t.Fatalf("scrubbed v2 journal failed verification: %v", err)
	}

	// Verify guide mode discovery blocks mutating steps from fixture transcript
	// and never dispatches mutating broker ops.
	a := diagnosticDiscoveryApp(t, "Diagnostic bank")
	id, err := a.Discover(DiscoveryRequest{
		Tenant:   "north",
		Task:     "Guide the operator to check balance.",
		Inputs:   map[string]workflow.Value{"member_id": {Type: "string", Text: "synthetic-private-member"}},
		PID:      1,
		Provider: DiscoveryProviderFixture,
		Guide:    true,
	})
	if err != nil {
		t.Fatalf("Discover --guide failed: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	v, err := a.Wait(ctx, id)
	if err != nil {
		t.Fatalf("Wait failed: %v", err)
	}
	if v.DiscoveryProgress == nil || v.DiscoveryProgress.Mode != DiscoveryModeGuide {
		t.Fatalf("expected guide mode in DiscoveryProgress, got %+v", v.DiscoveryProgress)
	}
	foundBlocked := false
	for _, rec := range v.Records {
		if rec.Kind == "guide_verb_blocked" {
			foundBlocked = true
			break
		}
	}
	if !foundBlocked {
		t.Fatal("expected guide_verb_blocked record when mutating step was attempted in guide mode")
	}
	opsRaw, err := os.ReadFile(opLog)
	if err != nil {
		t.Fatalf("read broker op log: %v", err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(opsRaw)), "\n") {
		if line == "act" || line == "human_act" || line == "approve" {
			t.Fatalf("guide mode dispatched mutating broker op %q", line)
		}
	}

	// Verify ShowOverlay sends scrubbed label and receives click_through + focus_preserved.
	client, err := a.broker()
	if err != nil {
		t.Fatal(err)
	}
	sess, err := client.AttachGuide(ctx, "guide-overlay-test", 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	cmd := computer.OverlayCommand{
		ActionID: "guide:1",
		Verb:     computer.OverlayCallout,
		Bounds:   &computer.Bounds{X: 10, Y: 10, Width: 30, Height: 10},
		Label:    "Fill synthetic-private-member with " + secretKey,
	}.Scrub(clean)
	receipt, err := client.ShowOverlay(ctx, sess, cmd)
	if err != nil {
		t.Fatalf("ShowOverlay failed: %v", err)
	}
	if !receipt.Rendered || !receipt.ClickThrough || !receipt.FocusPreserved {
		t.Fatalf("unexpected overlay receipt: %+v", receipt)
	}
	ovRaw, err := os.ReadFile(overlayLog)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(ovRaw), "synthetic-private-member") || strings.Contains(string(ovRaw), secretKey) {
		t.Fatalf("privacy leak in overlay payload sent to broker: %s", ovRaw)
	}
	var decoded computer.OverlayCommand
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(ovRaw))), &decoded); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(decoded.Label, "[redacted]") {
		t.Fatalf("expected redacted label in overlay payload, got %q", decoded.Label)
	}
}
