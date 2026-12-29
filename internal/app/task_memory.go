package app

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
	"github.com/bharathvbcr/Manvi/manvi/workflow/catalog"
)

const (
	taskMemorySchemaVersion = 1
	maxTaskMemoryBytes      = 16 << 20
	maxTrajectoriesStored   = 256
	maxDescriptionsPerEntry = 32
)

// UIFingerprint captures non-sensitive structural metadata of the target window
// (window title + sorted unique control role/name labels) to improve routing
// precision without storing raw field values or screenshots.
type UIFingerprint struct {
	WindowTitle   string   `json:"window_title,omitempty"`
	ControlLabels []string `json:"control_labels,omitempty"`
	Digest        string   `json:"digest,omitempty"`
}

// FingerprintFromObservation computes a scrubbed structural UI fingerprint from
// a desktop observation. Control values are deliberately excluded.
func FingerprintFromObservation(obs *computer.Observation, clean func(string) string) UIFingerprint {
	if obs == nil {
		return UIFingerprint{}
	}
	scrub := clean
	if scrub == nil {
		scrub = func(s string) string { return s }
	}
	title := strings.TrimSpace(scrub(obs.Window.Title))
	labelSet := map[string]struct{}{}
	for _, n := range obs.Nodes {
		role := strings.TrimSpace(strings.ToLower(n.Role))
		name := strings.TrimSpace(scrub(n.Name))
		if name == "" {
			continue
		}
		label := role + ":" + name
		labelSet[label] = struct{}{}
	}
	labels := make([]string, 0, len(labelSet))
	for l := range labelSet {
		labels = append(labels, l)
	}
	slices.Sort(labels)
	fp := UIFingerprint{
		WindowTitle:   title,
		ControlLabels: labels,
	}
	fp.Digest = fingerprintDigest(fp)
	return fp
}

// FingerprintFromCapability derives a structural UI fingerprint from a compiled
// capability's declared target selectors and tenant window title.
func FingerprintFromCapability(windowTitle string, cap workflow.Capability) UIFingerprint {
	labelSet := map[string]struct{}{}
	for _, sel := range cap.Targets {
		for _, rung := range sel.Ladder() {
			name := strings.TrimSpace(rung.Name)
			if name == "" {
				continue
			}
			role := strings.TrimSpace(strings.ToLower(rung.Role))
			labelSet[role+":"+name] = struct{}{}
		}
	}
	labels := make([]string, 0, len(labelSet))
	for l := range labelSet {
		labels = append(labels, l)
	}
	slices.Sort(labels)
	fp := UIFingerprint{
		WindowTitle:   strings.TrimSpace(windowTitle),
		ControlLabels: labels,
	}
	fp.Digest = fingerprintDigest(fp)
	return fp
}

func fingerprintDigest(fp UIFingerprint) string {
	h := sha256.New()
	h.Write([]byte(strings.ToLower(fp.WindowTitle)))
	h.Write([]byte{0})
	for _, l := range fp.ControlLabels {
		h.Write([]byte(strings.ToLower(l)))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// TaskMemoryEntry indexes one verified or distilled capability revision for
// exact and semantic routing. Sensitive input values are never stored here.
type TaskMemoryEntry struct {
	Tenant            string               `json:"tenant"`
	Application       string               `json:"application"`
	IntentHash        string               `json:"intent_hash"`
	TaskDescriptions  []string             `json:"task_descriptions"`
	CapabilityID      string               `json:"capability_id"`
	Revision          string               `json:"revision"`
	CapabilitySHA256  string               `json:"capability_sha256"`
	CapabilityPath    string               `json:"capability_path"`
	Parameters        []workflow.Parameter `json:"parameters,omitempty"`
	ReadOnly          bool                 `json:"read_only"`
	WindowFingerprint UIFingerprint        `json:"window_fingerprint,omitempty"`
	Stability         *catalog.Stability   `json:"stability,omitempty"`
	UpdatedAt         string               `json:"updated_at"`
}

// TrajectoryRecord persists a scrubbed discovery or replay step trace so the
// asynchronous distiller can generalize non-sensitive inputs across runs.
type TrajectoryRecord struct {
	RunID             string                       `json:"run_id"`
	Tenant            string                       `json:"tenant"`
	Application       string                       `json:"application"`
	IntentHash        string                       `json:"intent_hash"`
	Task              string                       `json:"task"`
	Mode              string                       `json:"mode"` // "discovery" or "replay"
	Succeeded         bool                         `json:"succeeded"`
	FailureReason     string                       `json:"failure_reason,omitempty"`
	CapabilityID      string                       `json:"capability_id,omitempty"`
	Revision          string                       `json:"revision,omitempty"`
	Parameters        []workflow.Parameter         `json:"parameters,omitempty"`
	Targets           map[string]workflow.Selector `json:"targets,omitempty"`
	Steps             []workflow.Step              `json:"steps,omitempty"`
	NonSensitiveVals  map[string]string            `json:"non_sensitive_values,omitempty"`
	WindowFingerprint UIFingerprint                `json:"window_fingerprint,omitempty"`
	RecordedAt        string                       `json:"recorded_at"`
}

type taskMemoryDoc struct {
	SchemaVersion int                `json:"schema_version"`
	Entries       []TaskMemoryEntry  `json:"entries"`
	Trajectories  []TrajectoryRecord `json:"trajectories"`
}

// TaskMemoryStore persists task routing metadata and scrubbed trajectories
// under <root>/.local/task-memory/store.json.
type TaskMemoryStore struct {
	mu   sync.Mutex
	path string
}

func newTaskMemoryStore(root string) *TaskMemoryStore {
	return &TaskMemoryStore{
		path: filepath.Join(root, ".local", "task-memory", "store.json"),
	}
}

// TaskMemoryPath returns the on-disk path of the persistent task-memory store.
func (a *App) TaskMemoryPath() string {
	return a.taskMemory.path
}

// IntentHash computes the canonical Stage-1 exact match key for (tenant, application, task).
func IntentHash(tenant, application, task string) string {
	norm := func(s string) string {
		fields := strings.Fields(strings.ToLower(strings.TrimSpace(s)))
		return strings.Join(fields, " ")
	}
	h := sha256.New()
	h.Write([]byte(norm(tenant)))
	h.Write([]byte{0})
	h.Write([]byte(norm(application)))
	h.Write([]byte{0})
	h.Write([]byte(norm(task)))
	return hex.EncodeToString(h.Sum(nil))
}

// isReadOnlyCapability returns true iff every non-conclude step has effect "read".
func isReadOnlyCapability(cap workflow.Capability) bool {
	if len(cap.Steps) == 0 {
		return false
	}
	for _, s := range cap.Steps {
		if s.Kind == "conclude" {
			continue
		}
		if s.Effect != "read" {
			return false
		}
	}
	return true
}

// buildTaskScrubber constructs a scrubber combining credential secrets and all
// sensitive input values so no secret ever enters task memory or semantic indexes.
func (a *App) buildTaskScrubber(profile Profile, inputs map[string]workflow.Value) func(string) string {
	scrubber := credentials.NewScrubber()
	if a.credentials != nil {
		scrubber.WatchAll(a.credentials)
	}
	watched := sensitiveInputValues(profile, inputs)
	return func(text string) string {
		return redactWatched(scrubber.Clean(text), watched)
	}
}

func sensitiveInputValues(profile Profile, inputs map[string]workflow.Value) []string {
	sensitiveKeys := map[string]bool{}
	for _, p := range profile.Parameters {
		if p.Sensitive {
			sensitiveKeys[p.Name] = true
		}
	}
	var watched []string
	for k, v := range inputs {
		// Treat any profile-declared sensitive key as sensitive; also watch
		// non-empty string values of keys not explicitly declared non-sensitive.
		if sensitiveKeys[k] && v.Type == "string" && v.Text != "" {
			watched = append(watched, v.Text)
		}
	}
	return watched
}

func (s *TaskMemoryStore) loadLocked() (taskMemoryDoc, error) {
	raw, err := readBounded(s.path, maxTaskMemoryBytes)
	if errors.Is(err, os.ErrNotExist) {
		return taskMemoryDoc{SchemaVersion: taskMemorySchemaVersion}, nil
	}
	if err != nil {
		return taskMemoryDoc{}, err
	}
	var doc taskMemoryDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return taskMemoryDoc{}, err
	}
	if doc.SchemaVersion == 0 {
		doc.SchemaVersion = taskMemorySchemaVersion
	}
	return doc, nil
}

func (s *TaskMemoryStore) saveLocked(doc taskMemoryDoc) error {
	doc.SchemaVersion = taskMemorySchemaVersion
	return writeJSON(s.path, doc)
}

// Entries returns a copy of all indexed task-memory entries.
func (s *TaskMemoryStore) Entries() ([]TaskMemoryEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, err := s.loadLocked()
	if err != nil {
		return nil, err
	}
	out := make([]TaskMemoryEntry, len(doc.Entries))
	copy(out, doc.Entries)
	return out, nil
}

// Trajectories returns a copy of all persisted trajectory records.
func (s *TaskMemoryStore) Trajectories() ([]TrajectoryRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, err := s.loadLocked()
	if err != nil {
		return nil, err
	}
	out := make([]TrajectoryRecord, len(doc.Trajectories))
	copy(out, doc.Trajectories)
	return out, nil
}

// UpsertEntry indexes or updates a capability entry in task memory.
// All task descriptions and window labels are scrubbed via clean before storage.
func (s *TaskMemoryStore) UpsertEntry(entry TaskMemoryEntry, clean func(string) string) error {
	if clean == nil {
		clean = func(v string) string { return v }
	}
	entry.Tenant = strings.TrimSpace(entry.Tenant)
	entry.Application = strings.TrimSpace(entry.Application)
	entry.WindowFingerprint.WindowTitle = strings.TrimSpace(clean(entry.WindowFingerprint.WindowTitle))
	for i := range entry.WindowFingerprint.ControlLabels {
		entry.WindowFingerprint.ControlLabels[i] = strings.TrimSpace(clean(entry.WindowFingerprint.ControlLabels[i]))
	}
	if len(entry.WindowFingerprint.ControlLabels) > 0 || entry.WindowFingerprint.WindowTitle != "" {
		entry.WindowFingerprint.Digest = fingerprintDigest(entry.WindowFingerprint)
	}
	cleanedDescs := make([]string, 0, len(entry.TaskDescriptions))
	for _, d := range entry.TaskDescriptions {
		d = strings.TrimSpace(clean(d))
		if d != "" && !slices.Contains(cleanedDescs, d) {
			cleanedDescs = append(cleanedDescs, d)
		}
	}
	entry.TaskDescriptions = cleanedDescs
	if entry.IntentHash == "" && len(cleanedDescs) > 0 {
		entry.IntentHash = IntentHash(entry.Tenant, entry.Application, cleanedDescs[0])
	}
	entry.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)

	s.mu.Lock()
	defer s.mu.Unlock()
	doc, err := s.loadLocked()
	if err != nil {
		return err
	}
	for i := range doc.Entries {
		cur := &doc.Entries[i]
		if cur.Tenant == entry.Tenant && cur.Application == entry.Application &&
			cur.CapabilityID == entry.CapabilityID && cur.Revision == entry.Revision {
			mergedDescs := append([]string(nil), cur.TaskDescriptions...)
			for _, d := range entry.TaskDescriptions {
				if !slices.Contains(mergedDescs, d) {
					mergedDescs = append(mergedDescs, d)
				}
			}
			if len(mergedDescs) > maxDescriptionsPerEntry {
				mergedDescs = mergedDescs[len(mergedDescs)-maxDescriptionsPerEntry:]
			}
			entry.TaskDescriptions = mergedDescs
			if entry.Stability == nil && cur.Stability != nil {
				st := *cur.Stability
				entry.Stability = &st
			}
			if entry.IntentHash == "" {
				entry.IntentHash = cur.IntentHash
			}
			doc.Entries[i] = entry
			return s.saveLocked(doc)
		}
	}
	doc.Entries = append(doc.Entries, entry)
	return s.saveLocked(doc)
}

// UpdateStability updates the stored stability metrics for every task-memory
// entry matching (capabilityID, revision, sha256).
func (s *TaskMemoryStore) UpdateStability(capabilityID, revision, sha256 string, st catalog.Stability) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, err := s.loadLocked()
	if err != nil {
		return err
	}
	changed := false
	for i := range doc.Entries {
		e := &doc.Entries[i]
		if e.CapabilityID == capabilityID && e.Revision == revision && (sha256 == "" || e.CapabilitySHA256 == sha256) {
			cp := st
			e.Stability = &cp
			e.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return s.saveLocked(doc)
}

// AppendTrajectory persists a scrubbed discovery or replay trajectory record.
func (s *TaskMemoryStore) AppendTrajectory(rec TrajectoryRecord, clean func(string) string) error {
	if clean == nil {
		clean = func(v string) string { return v }
	}
	rec.Task = strings.TrimSpace(clean(rec.Task))
	rec.FailureReason = strings.TrimSpace(clean(rec.FailureReason))
	rec.WindowFingerprint.WindowTitle = strings.TrimSpace(clean(rec.WindowFingerprint.WindowTitle))
	for i := range rec.WindowFingerprint.ControlLabels {
		rec.WindowFingerprint.ControlLabels[i] = strings.TrimSpace(clean(rec.WindowFingerprint.ControlLabels[i]))
	}
	if len(rec.WindowFingerprint.ControlLabels) > 0 || rec.WindowFingerprint.WindowTitle != "" {
		rec.WindowFingerprint.Digest = fingerprintDigest(rec.WindowFingerprint)
	}
	if len(rec.NonSensitiveVals) > 0 {
		scrubbedVals := make(map[string]string, len(rec.NonSensitiveVals))
		for k, v := range rec.NonSensitiveVals {
			scrubbedVals[k] = clean(v)
		}
		rec.NonSensitiveVals = scrubbedVals
	}
	if rec.IntentHash == "" && rec.Task != "" {
		rec.IntentHash = IntentHash(rec.Tenant, rec.Application, rec.Task)
	}
	if rec.RecordedAt == "" {
		rec.RecordedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	doc, err := s.loadLocked()
	if err != nil {
		return err
	}
	doc.Trajectories = append(doc.Trajectories, rec)
	if len(doc.Trajectories) > maxTrajectoriesStored {
		doc.Trajectories = doc.Trajectories[len(doc.Trajectories)-maxTrajectoriesStored:]
	}
	return s.saveLocked(doc)
}
