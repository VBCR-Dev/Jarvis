package app

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func pageObservation() computer.Observation {
	value := "$1.00"
	return computer.Observation{
		ID: "page-1", Epoch: 1, Complete: true,
		Surface: computer.DOMFrameSurface("https://bank.example", "main", "Bank page"),
		Nodes:   []computer.Node{{ID: "n1", Role: "button", Name: "Search", Enabled: true, Handle: computer.DOMBackendIDHandle(4)}, {ID: "n2", Role: "text_field", Name: "Balance", Value: &value}},
	}
}

func assertNoImage(t *testing.T, content llm.Content) {
	t.Helper()
	for _, block := range content {
		if _, ok := block.(llm.ImageBlock); ok {
			t.Fatal("an image was sent for a surface that has none")
		}
	}
}

// A page or script surface has no screenshot. Nothing on the way from a capture
// to the evidence, the model or a client may assume one.
func TestSurfaceWithoutAScreenshotIsHandledEverywhere(t *testing.T) {
	o := pageObservation()
	dir := t.TempDir()
	journal := openTestJournal(t, dir)
	recorded, artifacts, err := journal.append(computer.Record{Kind: "observation", Epoch: 1, Observation: &o}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(artifacts) != 1 || recorded.Observation.Screenshot != nil {
		t.Fatalf("journal invented a screenshot: artifacts=%+v", artifacts)
	}
	if _, err := os.Stat(filepath.Join(dir, "frame-000001.png")); !os.IsNotExist(err) {
		t.Fatalf("an image file was written: %v", err)
	}

	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	e := &runEntry{view: RunView{RunID: "page", EvidenceDir: dir}}
	a.runs["page"] = e
	for _, lookup := range []string{"scan", "index"} {
		got, err := a.frame(context.Background(), "page", o.ID)
		if err != nil || got.Screenshot != nil || !got.Surface.SameIdentity(o.Surface) {
			t.Fatalf("%s: frame = %+v, %v", lookup, got, err)
		}
	}

	if err := e.appendRecord(computer.Record{Kind: "observation", Observation: &o}); err != nil {
		t.Fatal(err)
	}
	if got := omitObservationScreenshot(&o, viewOptions{OmitScreenshot: true}); got.Screenshot != nil {
		t.Fatal("the run view invented a screenshot")
	}
	result, _ := formatDiscoveryObservationResult(o, &lumaFrameGate{})
	if result.IsError {
		t.Fatal(result.Text)
	}
	assertNoImage(t, result.Content)
	if _, _, err := controlAt(&o, 1, 1); err == nil {
		t.Fatal("a point named a control on a surface without pixels")
	}

	clean, guard := a.memoryCleaner(computer.PrivacyPolicy{})
	surface := o.Surface
	kept, err := sanitizeObservationForMemory(o, computer.PrivacyPolicy{Surface: &surface}, clean, guard)
	if err != nil || kept.Screenshot != nil || kept.Surface.Title != "Bank page" {
		t.Fatalf("memory = %+v, %v", kept, err)
	}
}

func TestRecordingAFrameLeavesTheCapturedImageAlone(t *testing.T) {
	want := base64.StdEncoding.EncodeToString([]byte("png-1"))
	o := testFrameObservation("obs-1", "Bank", []byte("png-1"))
	journal := openTestJournal(t, t.TempDir())
	record := computer.Record{Kind: "observation", Epoch: 1, Observation: o}
	if _, _, err := journal.append(record, 1); err != nil {
		t.Fatal(err)
	}
	e := &runEntry{}
	if err := e.appendRecord(record); err != nil {
		t.Fatal(err)
	}
	formatDiscoveryObservationResult(*o, nil)
	omitObservationScreenshot(o, viewOptions{OmitScreenshot: true})
	if o.Screenshot.Base64 != want {
		t.Fatal("a reader cleared the image of the shared capture")
	}
}

func TestFrameReadsEvidenceWrittenBeforeTaggedSurfaces(t *testing.T) {
	dir := t.TempDir()
	tree := `{"observation_id":"old-1","epoch":1,"complete":true,"window":{"pid":7,"window_id":9,"title":"Old bank","process_identity":"bank","bounds":{"x":0,"y":0,"width":10,"height":20},"foreground":true,"scale":1},"nodes":[{"id":"n","role":"button","name":"Back","native_path":[0,2]}],"screenshot":{"mime_type":"image/png","base64":"","width":1,"height":1}}`
	for name, body := range map[string]string{"frame-000001.json": tree, "frame-000001.png": "png"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	a.runs["old"] = &runEntry{view: RunView{RunID: "old", EvidenceDir: dir}}
	got, err := a.frame(context.Background(), "old", "old-1")
	if err != nil {
		t.Fatal(err)
	}
	if w, ok := got.Surface.OSWindow(); !ok || w.PID != 7 || w.Title != "Old bank" {
		t.Fatalf("surface = %+v", got.Surface)
	}
	if !got.Nodes[0].Handle.Equal(computer.OSPathHandle(0, 2)) || got.Screenshot == nil || got.Screenshot.Base64 == "" {
		t.Fatalf("frame lost its node path or image: %+v", got)
	}
}
