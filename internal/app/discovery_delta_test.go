package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func TestDiscoveryObservedResultSkipsDuplicateImageOnUnchangedAndRefreshesOnHeartbeat(t *testing.T) {
	_, p, _, base := reconciliationFixture(t)
	base.CapturedAtMillis = 1_000
	base.TreeAtMillis = 1_000
	fullRect := []uint32{0, 0, base.Screenshot.Width, base.Screenshot.Height}
	base.ChangedRect = &fullRect
	base.VerifiedAtMillis = 1_000

	safe1, err := computer.Sanitize(base, p)
	if err != nil {
		t.Fatal(err)
	}
	sentImage := false

	// 1. First observation sends text + PNG image block.
	res1 := discoveryObservedResult(safe1, &sentImage)
	if res1.IsError || len(res1.Content) != 2 {
		t.Fatalf("first observation should include text and image blocks, got err=%v blocks=%d", res1.IsError, len(res1.Content))
	}
	if _, ok := res1.Content[1].(llm.ImageBlock); !ok {
		t.Fatalf("expected llm.ImageBlock as second content block, got %T", res1.Content[1])
	}
	if !sentImage {
		t.Fatal("expected sentImage to become true after first frame")
	}

	// 2. Unchanged observation (changed_rect: [], heartbeat: false) advances verified_t
	//    and avoids sending a duplicate model PNG block.
	empty := []uint32{}
	unchanged := safe1
	unchanged.ID = "obs-2"
	unchanged.ChangedRect = &empty
	unchanged.VerifiedAtMillis = 1_400
	unchanged.Heartbeat = false
	res2 := discoveryObservedResult(unchanged, &sentImage)
	if res2.IsError || len(res2.Content) != 1 {
		t.Fatalf("unchanged observation should omit duplicate image block, got err=%v blocks=%d", res2.IsError, len(res2.Content))
	}
	tb, ok := res2.Content[0].(llm.TextBlock)
	if !ok {
		t.Fatalf("expected llm.TextBlock, got %T", res2.Content[0])
	}
	if !strings.Contains(tb.Text, `"verified_t":1400`) || !strings.Contains(tb.Text, `"changed_rect":[]`) {
		t.Fatalf("unchanged text block missing freshness metadata: %s", tb.Text)
	}

	// 3. Heartbeat observation (changed_rect: [], heartbeat: true) refreshes the model image block.
	hb := unchanged
	hb.ID = "obs-3"
	hb.VerifiedAtMillis = 2_400
	hb.Heartbeat = true
	res3 := discoveryObservedResult(hb, &sentImage)
	if res3.IsError || len(res3.Content) != 2 {
		t.Fatalf("heartbeat observation should send text and image blocks, got err=%v blocks=%d", res3.IsError, len(res3.Content))
	}

	// 4. Changed region observation sends text + image block.
	region := []uint32{4, 4, 8, 8}
	changed := safe1
	changed.ID = "obs-4"
	changed.ChangedRect = &region
	changed.VerifiedAtMillis = 2_600
	changed.Heartbeat = false
	res4 := discoveryObservedResult(changed, &sentImage)
	if res4.IsError || len(res4.Content) != 2 {
		t.Fatalf("changed region observation should send text and image blocks, got err=%v blocks=%d", res4.IsError, len(res4.Content))
	}
}

func TestDiscoveryDeltaMetadataRecordedInTelemetryAndJournal(t *testing.T) {
	dir := t.TempDir()
	journal, err := openDesktopJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.file.Close()
	w := discoveryWriter{journal: journal}
	e := &runEntry{view: RunView{
		RunID:             "run",
		EvidenceDir:       dir,
		DiscoveryProgress: &DiscoveryProgress{MaxModelSteps: discoveryMaxModelSteps, MaxActions: discoveryMaxActions},
	}}

	s, p, _, o := reconciliationFixture(t)
	rect := []uint32{2, 3, 4, 5}
	o.CapturedAtMillis = 1_500
	o.TreeAtMillis = 1_500
	o.ChangedRect = &rect
	o.VerifiedAtMillis = 1_800
	safe, err := computer.Sanitize(o, p)
	if err != nil {
		t.Fatal(err)
	}

	updateDiscoveryObservationTelemetry(e.view.DiscoveryProgress, safe)
	if e.view.DiscoveryProgress.LastVerifiedAtMS != 1_800 {
		t.Fatalf("LastVerifiedAtMS = %d, want 1800", e.view.DiscoveryProgress.LastVerifiedAtMS)
	}
	if len(e.view.DiscoveryProgress.LastChangedRect) != 4 || e.view.DiscoveryProgress.LastChangedRect[0] != 2 {
		t.Fatalf("LastChangedRect = %v, want [2 3 4 5]", e.view.DiscoveryProgress.LastChangedRect)
	}

	if err := w.record(e, computer.Record{Kind: "observation", Stage: "discovery_capture", Epoch: s.Epoch, Observation: &safe}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var line struct {
		Observation struct {
			ChangedRect []uint32 `json:"changed_rect"`
			VerifiedT   uint64   `json:"verified_t"`
		} `json:"observation"`
	}
	if err := json.Unmarshal(raw, &line); err != nil {
		t.Fatalf("unmarshal journal line: %v", err)
	}
	if line.Observation.VerifiedT != 1_800 || len(line.Observation.ChangedRect) != 4 {
		t.Fatalf("journal line missing delta metadata: %s", raw)
	}
}
