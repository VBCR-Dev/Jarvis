package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func TestFrameGateWithholdsOnlyFramesTheModelHas(t *testing.T) {
	_, p, _, base := reconciliationFixture(t)
	full := []uint32{0, 0, base.Screenshot.Width, base.Screenshot.Height}
	base.CapturedAtMillis, base.TreeAtMillis, base.VerifiedAtMillis = 1_000, 1_000, 1_000
	base.ChangedRect = &full
	first, err := computer.Sanitize(base, p)
	if err != nil {
		t.Fatal(err)
	}
	gate := newLumaFrameGate()
	blocks := func(o computer.Observation) llm.Content {
		t.Helper()
		res, _ := formatDiscoveryObservationResult(o, gate)
		if res.IsError {
			t.Fatal(res.Text)
		}
		return res.Content
	}
	empty := []uint32{}
	unchanged := first
	unchanged.ID, unchanged.ChangedRect, unchanged.VerifiedAtMillis = "obs-2", &empty, 1_400

	// changed_rect is relative to the broker's last capture: a frame the model
	// has not seen goes out whatever it says.
	if got := blocks(unchanged); len(got) != 2 {
		t.Fatalf("an unseen frame was withheld: %d blocks", len(got))
	}
	got := blocks(unchanged)
	if len(got) != 1 {
		t.Fatalf("a duplicate image was sent: %d blocks", len(got))
	}
	text := got[0].(llm.TextBlock).Text
	for _, want := range []string{"verified_t=1400", "changed_rect=[]", "frame_status=unchanged", "[AX DELTA]"} {
		if !strings.Contains(text, want) {
			t.Errorf("the observation misses %s: %s", want, text)
		}
	}
	heartbeat := unchanged
	heartbeat.ID, heartbeat.Heartbeat = "obs-3", true
	if got := blocks(heartbeat); len(got) != 2 {
		t.Fatalf("a heartbeat did not refresh the image: %d blocks", len(got))
	}
	// A result that never reached the model takes its tree with it.
	gate.reset()
	if got := blocks(unchanged); len(got) != 2 || !strings.HasPrefix(got[0].(llm.TextBlock).Text, "[AX SNAPSHOT]") {
		t.Fatalf("a delta was sent against a tree the model does not have: %v", got[0])
	}
}

func TestDiscoveryDeltaMetadataReachesProgressAndJournal(t *testing.T) {
	dir := t.TempDir()
	journal, err := openDesktopJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.file.Close()
	s, p, _, o := reconciliationFixture(t)
	rect := []uint32{2, 3, 4, 5}
	o.CapturedAtMillis, o.TreeAtMillis, o.ChangedRect, o.VerifiedAtMillis = 1_500, 1_500, &rect, 1_800
	safe, err := computer.Sanitize(o, p)
	if err != nil {
		t.Fatal(err)
	}
	x := &discoveryExecutor{entry: &runEntry{view: RunView{DiscoveryProgress: &DiscoveryProgress{}}}}
	x.noteScreen(safe)
	progress := x.entry.view.DiscoveryProgress
	if progress.LastVerifiedAtMS != 1_800 || !slices.Equal(progress.LastChangedRect, rect) {
		t.Fatalf("progress: %+v", progress)
	}
	(*safe.ChangedRect)[0] = 9
	if progress.LastChangedRect[0] != 2 {
		t.Fatal("progress shares the observation's rectangle")
	}
	(*safe.ChangedRect)[0] = 2
	if _, _, err := journal.append(computer.Record{Kind: "observation", Stage: "discovery_capture", Epoch: s.Epoch, Observation: &safe}, 1); err != nil {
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
		t.Fatal(err)
	}
	if line.Observation.VerifiedT != 1_800 || !slices.Equal(line.Observation.ChangedRect, rect) {
		t.Fatalf("the journal misses the delta: %s", raw)
	}
}
