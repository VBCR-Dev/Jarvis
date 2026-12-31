package app

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"

	"github.com/bharathvbcr/Jarvis/internal/evidence"
	"github.com/bharathvbcr/Manvi/manvi/computer"
)

type discoveryWriter struct {
	mu         sync.Mutex
	journal    *desktopJournal
	sequence   uint64
	artifacts  []evidence.Artifact
	lastAction string
	doneProof  *DoneProofVerdict
}

func (w *discoveryWriter) record(e *runEntry, r computer.Record) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.recordLocked(e, r)
}

func (w *discoveryWriter) recordLocked(e *runEntry, r computer.Record) error {
	if w.journal == nil {
		return errors.New("discovery desktop journal unavailable")
	}
	w.sequence++
	stored, artifacts, err := w.journal.append(r, w.sequence)
	if err != nil {
		return err
	}
	w.artifacts = append(w.artifacts, artifacts...)
	if stored.Kind == "observation" && stored.Observation != nil && len(artifacts) > 0 {
		e.recordFrame(stored.Observation.ID, artifacts[0].ID)
	}
	if r.Kind == "action_started" {
		w.lastAction = r.ActionID
	}
	return e.appendRecord(stored)
}

func (w *discoveryWriter) recordReadback(e *runEntry, verdict ReadbackVerdict, receipt *computer.Receipt, epoch uint64) error {
	reason := verdict.Status
	if verdict.Reason != "" {
		reason += ": " + verdict.Reason
	}
	rec := computer.Record{
		Kind:     "readback",
		Stage:    "discovery_readback",
		StepKind: verdict.ActionKind,
		ActionID: verdict.StepID,
		Actor:    "coordinator",
		Epoch:    epoch,
		Receipt:  receipt,
		Reason:   reason,
	}
	return w.record(e, rec)
}

func (w *discoveryWriter) recordDoneProof(e *runEntry, verdict DoneProofVerdict, epoch uint64) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.journal == nil {
		return errors.New("discovery desktop journal unavailable")
	}
	raw, err := json.MarshalIndent(verdict, "", "  ")
	if err != nil {
		return err
	}
	if err = writeAtomicSync(filepath.Join(w.journal.dir, "done-proof.json"), raw, w.journal.sync); err != nil {
		return err
	}
	artifact := evidence.Artifact{
		ID:        "done-proof",
		Path:      "done-proof.json",
		SHA256:    digest(raw),
		SizeBytes: uint64(len(raw)),
	}
	replaced := false
	for i := range w.artifacts {
		if w.artifacts[i].ID == artifact.ID {
			w.artifacts[i] = artifact
			replaced = true
			break
		}
	}
	if !replaced {
		w.artifacts = append(w.artifacts, artifact)
	}
	verdictCopy := ownedCopy(verdict)
	w.doneProof = &verdictCopy
	reason := verdict.Status
	if len(verdict.Failures) > 0 {
		reason += ": " + strings.Join(verdict.Failures, "; ")
	}
	return w.recordLocked(e, computer.Record{
		Kind:     "done_proof",
		Stage:    "discovery_done_proof",
		ActionID: verdict.ObservationID,
		Actor:    "coordinator",
		Epoch:    epoch,
		Reason:   reason,
	})
}

func (w *discoveryWriter) lastActionID() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.lastAction
}
func (w *discoveryWriter) reconciliation(report Reconciliation) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	artifact, err := storeReconciliation(w.journal.dir, report)
	if err != nil {
		return err
	}
	w.artifacts = append(w.artifacts, artifact)
	return nil
}
func (w *discoveryWriter) finish(runID string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.journal.file.Close(); err != nil {
		return err
	}
	raw, err := readBounded(filepath.Join(w.journal.dir, "events.jsonl"), 64<<20)
	if err != nil {
		return err
	}
	acceptance := "not_evaluated"
	if w.doneProof != nil {
		if w.doneProof.Passed {
			acceptance = "verified"
		} else {
			acceptance = "rejected"
		}
	}
	artifacts := append([]evidence.Artifact{}, w.artifacts...)
	artifacts = append(artifacts, evidence.Artifact{ID: "desktop-journal", Path: "events.jsonl", SHA256: digest(raw), SizeBytes: uint64(len(raw))})
	return writeJSON(filepath.Join(w.journal.dir, "desktop-artifacts.json"), struct {
		SchemaVersion int                 `json:"schema_version"`
		RunID         string              `json:"run_id"`
		Acceptance    string              `json:"acceptance"`
		Artifacts     []evidence.Artifact `json:"artifacts"`
	}{1, runID, acceptance, artifacts})
}
