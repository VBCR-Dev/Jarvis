package app

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// Two stores on one file stand for two processes: they share no mutex.
func TestTaskMemoryKeepsEveryProcessesUpdates(t *testing.T) {
	root := t.TempDir()
	const each = 20
	var wg sync.WaitGroup
	for p := range 2 {
		wg.Go(func() {
			s := newTaskMemoryStore(root)
			for i := range each {
				if err := s.UpsertEntry(TaskMemoryEntry{CapabilityID: fmt.Sprintf("cap.%d.%d", p, i), Revision: "1"}, nil); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	entries, err := newTaskMemoryStore(root).Entries()
	if err != nil || len(entries) != 2*each {
		t.Fatalf("%d entries survived, want %d (%v)", len(entries), 2*each, err)
	}
}

// Every update used to fail for good once the file had passed its read bound.
func TestTaskMemoryStaysReadableWhenItGrows(t *testing.T) {
	s := newTaskMemoryStore(t.TempDir())
	doc := taskMemoryDoc{SchemaVersion: taskMemorySchemaVersion, Entries: []TaskMemoryEntry{{CapabilityID: "cap", Revision: "1"}}}
	for i := range 20 {
		doc.Trajectories = append(doc.Trajectories, TrajectoryRecord{RunID: fmt.Sprintf("run-%02d", i), Task: strings.Repeat("x", 1<<20)})
	}
	if err := writeJSON(s.path, doc); err != nil { // as an earlier version left it
		t.Fatal(err)
	}
	if err := s.AppendTrajectory(TrajectoryRecord{RunID: "run-new", Task: "t"}, nil); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(s.path)
	if err != nil || info.Size() > maxTaskMemoryBytes {
		t.Fatalf("store is %d bytes, %v", info.Size(), err)
	}
	entries, err := s.Entries()
	if err != nil || len(entries) != 1 {
		t.Fatalf("entries %+v, %v", entries, err)
	}
	recs, err := s.Trajectories()
	if err != nil || len(recs) < 10 || recs[len(recs)-1].RunID != "run-new" || recs[len(recs)-2].RunID != "run-19" {
		t.Fatalf("%d trajectories, %v", len(recs), err)
	}
}

// The two Apps stand for a workbench and a second process on one checkout.
func TestReplayTelemetryFromTwoProcessesIsNotLost(t *testing.T) {
	root, a := setupRouterWorkspace(t)
	entry := registerExampleCapability(t, a, root, "examples/balance.json", false, nil)
	b, err := New(t.Context(), Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	p, err := a.Compile(filepath.Join(root, "examples", "balance.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := a.taskMemory.UpsertEntry(TaskMemoryEntry{Tenant: "north", CapabilityID: entry.ID, Revision: entry.Revision, CapabilitySHA256: entry.SHA256}, nil); err != nil {
		t.Fatal(err)
	}
	const each = 10
	var wg sync.WaitGroup
	for _, app := range []*App{a, b} {
		wg.Go(func() {
			for range each {
				if _, err := app.RecordReplayTelemetry(p, true, true, 0, nil); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	st := a.storedStability(entry.ID, entry.Revision, entry.SHA256)
	if st == nil || st.Runs != 2*each {
		t.Fatalf("stability %+v, want %d runs", st, 2*each)
	}
}
