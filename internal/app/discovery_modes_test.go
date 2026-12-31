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

func TestDiscoveryRefusesAnUnknownMode(t *testing.T) {
	a := diagnosticDiscoveryApp(t, "Diagnostic bank")
	for _, mode := range []computer.SessionMode{"bogus", "live"} {
		if _, err := a.Discover(DiscoveryRequest{Tenant: "north", Task: "x", Provider: DiscoveryProviderFixture, Mode: mode}); err == nil || !strings.Contains(err.Error(), "unsupported execution mode") {
			t.Fatalf("mode %q: %v", mode, err)
		}
	}
	if err := (TaskRunRequest{Task: "x", Mode: "live"}).validate(); err == nil {
		t.Fatal("a task accepted an unknown mode")
	}
	if err := (TaskRunRequest{Task: "x", Mode: computer.ModeDryRun, ApprovalTokenPath: "t.json"}).validate(); err == nil {
		t.Fatal("a dry run accepted an approval token, which would promote the capability")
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
	if v.DiscoveryProgress.Mode != computer.ModeDryRun {
		t.Fatalf("DiscoveryProgress.Mode = %q, want %q", v.DiscoveryProgress.Mode, computer.ModeDryRun)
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
	if len(replayed.Timings) == 0 || !strings.Contains(replayed.TimingTable, "OBS(ms)") || !strings.Contains(replayed.TimingTable, "dry_run") {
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
		Action: "overlay_callout", Mode: string(computer.ModeGuide),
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
		Mode:     computer.ModeGuide,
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
	if v.DiscoveryProgress == nil || v.DiscoveryProgress.Mode != computer.ModeGuide {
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

// A dry run of every path leaves its plan beside the evidence, and nothing in
// the catalog, the task memory or the broker's action log.
func TestDryRunDiscoveryWritesAPlanAndPublishesNothing(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")
	for name, tc := range map[string]struct {
		task  string
		calls []scriptedCall
		id    string
	}{
		"plan":              {"Find the balance", []scriptedCall{{"desktop_plan_execute", `{"steps":[` + readBalanceStep + `]}`}, {"capability_publish", publishBalance}}, "browser.found"},
		"reused capability": {"Find the balance", []scriptedCall{{"capability_invoke", `{"id":"browser.known"}`}, {"capability_publish", publishBalance}}, "browser.found"},
		"catalog route":     {"run browser.known", nil, "browser.known"},
	} {
		t.Run(name, func(t *testing.T) {
			opLog := filepath.Join(t.TempDir(), "ops.log")
			t.Setenv("JARVIS_DIAGNOSTIC_LOG", opLog)
			a, _, root := setupBrowserDesktopFixture(t, "Diagnostic")
			approvedBalance(t, a)
			req := TaskRunRequest{Tenant: "browser-portal", Task: tc.task, PID: 1, SemanticThreshold: 1}
			var res TaskRunResult
			var err error
			if tc.calls != nil {
				req.Provider, req.Fixture = DiscoveryProviderFixture, writeTranscript(t, root, tc.calls...)
				res, err = a.RunTask(context.Background(), req)
			} else {
				res.RunID, err = a.Discover(DiscoveryRequest{Tenant: req.Tenant, Task: req.Task, PID: 1})
			}
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			view, err := a.Wait(ctx, res.RunID)
			if err != nil || view.Error != "" || view.Mode != computer.ModeDryRun || view.Report != nil {
				t.Fatalf("view mode=%q error=%q report=%+v (%v)", view.Mode, view.Error, view.Report, err)
			}
			if tc.calls != nil && res.Mode != computer.ModeDryRun {
				t.Fatalf("the task result hides that nothing ran: %+v", res)
			}
			planned, err := a.Compile(filepath.Join(view.EvidenceDir, plannedCapabilityFile))
			if err != nil || planned.Capability().ID != tc.id {
				t.Fatalf("plan: %v", err)
			}
			entries, err := a.Catalog().List()
			if err != nil || len(entries) != 1 {
				t.Fatalf("catalog holds %d entries (%v)", len(entries), err)
			}
			if mem, err := a.taskMemory.Entries(); err != nil || len(mem) != 0 {
				t.Fatalf("a dry run was remembered: %+v (%v)", mem, err)
			}
			var meta struct {
				Mode      string `json:"mode"`
				Live      bool   `json:"live"`
				Published bool   `json:"published"`
			}
			raw, err := os.ReadFile(filepath.Join(view.EvidenceDir, "discovery.json"))
			if err != nil || json.Unmarshal(raw, &meta) != nil || meta.Mode != "dry_run" || meta.Live || meta.Published {
				t.Fatalf("discovery.json = %s (%v)", raw, err)
			}
			ops, err := os.ReadFile(opLog)
			if err != nil || strings.Contains(string(ops), "act\n") || strings.Contains(string(ops), "approve") {
				t.Fatalf("broker ops: %s (%v)", ops, err)
			}
		})
	}
}

func TestGuideDiscoveryDrawsOverlaysAndPublishesNothing(t *testing.T) {
	overlayLog := filepath.Join(t.TempDir(), "overlays.log")
	t.Setenv("JARVIS_DIAGNOSTIC_OVERLAY_LOG", overlayLog)
	a, _, root := setupBrowserDesktopFixture(t, "Diagnostic")
	id, err := a.Discover(DiscoveryRequest{Tenant: "browser-portal", Task: "Show me the balance", PID: 1, Mode: computer.ModeGuide, Provider: DiscoveryProviderFixture, Fixture: writeTranscript(t, root,
		scriptedCall{"desktop_guide_overlay", `{"verb":"highlight","bounds":{"x":1,"y":1,"width":5,"height":5},"label":"here"}`},
		scriptedCall{"desktop_step", readBalanceStep},
		scriptedCall{"capability_publish", publishBalance})})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	view, err := a.Wait(ctx, id)
	if err != nil || view.Error != "" {
		t.Fatalf("error=%q (%v)", view.Error, err)
	}
	if raw, err := os.ReadFile(overlayLog); err != nil || !strings.Contains(string(raw), `"highlight"`) {
		t.Fatalf("overlay log = %s (%v)", raw, err)
	}
	if entries, err := a.Catalog().List(); err != nil || len(entries) != 0 {
		t.Fatalf("guide mode published %+v (%v)", entries, err)
	}
	kinds := map[string]bool{}
	for _, r := range view.Records {
		kinds[r.Kind] = true
	}
	if !kinds["guide_overlay"] || !kinds["action_timing"] || view.DiscoveryProgress.Clocks.Samples == 0 {
		t.Fatalf("records %v, clocks %+v", kinds, view.DiscoveryProgress.Clocks)
	}
}
