package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/evidence"
	"github.com/bharathvbcr/Jarvis/internal/memory"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/serve"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

const memoryOpTimeout = 3 * time.Second

// MemoryStore opens (lazily) and returns Jarvis's dedicated SQLite memory store
// at .local/memory/jarvis-memory.sqlite.
func (a *App) MemoryStore() (*memory.Store, error) {
	a.memoryMu.Lock()
	defer a.memoryMu.Unlock()
	if a.memoryClosed {
		return nil, errors.New("memory store is closed")
	}
	if a.memory != nil {
		return a.memory, nil
	}
	store, err := memory.Open(a.cfg.Root)
	if err != nil {
		return nil, err
	}
	a.memory = store
	return store, nil
}

func (a *App) closeMemoryStore() error {
	a.memoryMu.Lock()
	store := a.memory
	a.memory = nil
	a.memoryClosed = true
	a.memoryMu.Unlock()
	if store == nil {
		return nil
	}
	return store.Close()
}

func (a *App) memoryCleaner(privacy computer.PrivacyPolicy) (func(string) string, memory.WriteGuard) {
	scrubber := credentials.NewScrubber()
	if a.credentials != nil {
		scrubber.WatchAll(a.credentials)
	}
	watched := append([]string(nil), privacy.Watched...)
	clean := func(text string) string {
		if text == "" {
			return ""
		}
		return redactWatched(scrubber.Clean(text), watched)
	}
	guard := memory.WriteGuard{
		Watched: watched,
		Check: func(field, value string) error {
			if scrubber.Clean(value) != value {
				return memory.ErrSecretRejected
			}
			return nil
		},
	}
	return clean, guard
}

// minimal1x1PNGBase64 is a valid 1x1 transparent PNG used only so
// computer.Sanitize can run its full node/sensitive-target/watched-string
// redaction on screenshot-stripped frame-NNNNNN.json observations; the result's
// Screenshot.Base64 is immediately cleared before any memory write.
const minimal1x1PNGBase64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNkYAAAAAYAAjCB0C8AAAAASUVORK5CYII="

func sanitizeObservationForMemory(o computer.Observation, privacy computer.PrivacyPolicy, clean func(string) string) (computer.Observation, error) {
	// Never feed real screenshots into memory sanitization; supply a 1x1
	// placeholder so computer.Sanitize runs its full node redaction pipeline.
	o.Screenshot.Base64 = minimal1x1PNGBase64
	o.Screenshot.MIMEType = "image/png"
	o.Screenshot.Width = 1
	o.Screenshot.Height = 1
	sanitized, err := computer.Sanitize(o, privacy)
	if err != nil {
		return computer.Observation{}, err
	}
	sanitized.Screenshot.Base64 = ""
	sanitized.Window.Title = clean(sanitized.Window.Title)
	for i := range sanitized.Nodes {
		// Identities are cleaned with the text: one that happens to contain a
		// watched value would make the store refuse the whole run.
		sanitized.Nodes[i].ID = clean(sanitized.Nodes[i].ID)
		if sanitized.Nodes[i].Parent != nil {
			v := clean(*sanitized.Nodes[i].Parent)
			sanitized.Nodes[i].Parent = &v
		}
		sanitized.Nodes[i].Name = clean(sanitized.Nodes[i].Name)
		if sanitized.Nodes[i].Identifier != nil {
			v := clean(*sanitized.Nodes[i].Identifier)
			sanitized.Nodes[i].Identifier = &v
		}
		if sanitized.Nodes[i].Value != nil {
			v := clean(*sanitized.Nodes[i].Value)
			sanitized.Nodes[i].Value = &v
		}
	}
	return sanitized, nil
}

// readFramesForMemory reads redacted frame-NNNNNN.json files from an evidence
// directory without modifying any files under evidence/private/<run_id>/.
func readFramesForMemory(dir string, privacy computer.PrivacyPolicy, clean func(string) string) []memory.FrameSnapshot {
	if dir == "" {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, "frame-") && strings.HasSuffix(name, ".json") {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	frames := make([]memory.FrameSnapshot, 0, len(names))
	for _, name := range names {
		prefix := strings.TrimSuffix(name, ".json")
		if !validFramePrefix(prefix) {
			continue
		}
		raw, err := readBounded(filepath.Join(dir, name), 2<<20)
		if err != nil {
			continue
		}
		var obs computer.Observation
		if err := json.Unmarshal(raw, &obs); err != nil {
			continue
		}
		sanitized, err := sanitizeObservationForMemory(obs, privacy, clean)
		if err != nil {
			continue
		}
		frames = append(frames, memory.FrameSnapshot{
			FramePrefix: prefix,
			Observation: sanitized,
		})
	}
	return frames
}

// truncateForMemory keeps an error inside the store's per-field bound.
func truncateForMemory(s string) string {
	if len(s) > 2048 {
		return strings.ToValidUTF8(s[:2048], "") + "..."
	}
	return s
}

// ingestFinishedRun persists a finished replay or discovery run's redacted UI
// nodes, locator hits, recoveries, and run summary into SQLite. It uses a
// bounded timeout and never modifies evidence/private/<run_id>/ files.
//
// Memory is a convenience, never evidence: a failure to record is dropped so it
// cannot change a run's result.
func (a *App) ingestFinishedRun(runCtx context.Context, e *runEntry, binding tenantBinding, kind string, recorder *Recorder, failure error) {
	if e == nil {
		return
	}
	timedOut := errors.Is(runCtx.Err(), context.DeadlineExceeded) || errors.Is(failure, context.DeadlineExceeded)
	errorText := ""
	if failure != nil {
		errorText = failure.Error()
	}
	store, err := a.MemoryStore()
	if err != nil {
		return
	}
	e.mu.Lock()
	view := e.view
	startedAt := e.startedAt
	privacy := e.privacy
	appName := e.application
	tenant := e.tenant
	e.mu.Unlock()

	if appName == "" {
		appName = binding.Profile.Application
	}
	if appName == "" {
		appName = view.Capability.Application
	}
	if tenant == "" {
		tenant = binding.Profile.Tenant
	}
	if appName == "" || tenant == "" {
		return
	}

	clean, guard := a.memoryCleaner(privacy)
	frames := readFramesForMemory(view.EvidenceDir, privacy, clean)

	var hits []evidence.LocatorHit
	var recoveries []evidence.RecoveryApplied
	outcome := view.State.Outcome
	if recorder != nil {
		recorder.mu.Lock()
		bundle := recorder.bundle
		recorder.mu.Unlock()
		for _, h := range bundle.LocatorHits {
			h.Target = clean(h.Target)
			hits = append(hits, h)
		}
		for _, rec := range bundle.Recoveries {
			rec.ID = clean(rec.ID)
			rec.StepID = clean(rec.StepID)
			recoveries = append(recoveries, rec)
		}
		if outcome == "" && bundle.Outcome != nil {
			outcome = bundle.Outcome.ID
		}
	}

	phase := string(view.State.Phase)
	if failure != nil && view.State.Phase != workflow.Unknown && view.State.Phase != workflow.Cancelled {
		phase = string(workflow.Failed)
	}

	var profileRec *memory.ProfileRecord
	if binding.Profile.Application != "" && binding.Profile.Tenant != "" {
		profileRec = &memory.ProfileRecord{
			Application:  clean(binding.Profile.Application),
			Tenant:       clean(binding.Profile.Tenant),
			WindowTitle:  clean(binding.Profile.WindowTitle),
			PolicySHA256: binding.PolicySHA256,
			Platforms:    append([]string(nil), binding.Profile.Platforms...),
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), memoryOpTimeout)
	defer cancel()
	_ = store.IngestRun(ctx, memory.RunIngestion{
		Profile: profileRec,
		Run: memory.RunRecord{
			RunID:              view.RunID,
			Application:        clean(appName),
			Tenant:             clean(tenant),
			Kind:               kind,
			CapabilityID:       clean(view.Capability.ID),
			CapabilityRevision: clean(view.Capability.Revision),
			Phase:              phase,
			Outcome:            clean(outcome),
			Finished:           true,
			TimedOut:           timedOut,
			ErrorText:          clean(truncateForMemory(errorText)),
			Operator:           view.Operator,
			EvidenceDir:        view.EvidenceDir,
			FrameCount:         len(frames),
			StartedAt:          startedAt,
			FinishedAt:         time.Now().UTC(),
		},
		Frames:      frames,
		LocatorHits: hits,
		Recoveries:  recoveries,
		Guard:       guard,
	})
}

func (a *App) recordAssistOutcomeQuirk(e *runEntry, targetName string, admitted bool, failure error) {
	if e == nil {
		return
	}
	store, err := a.MemoryStore()
	if err != nil {
		return
	}
	e.mu.Lock()
	runID := e.view.RunID
	appName := e.application
	if appName == "" {
		appName = e.view.Capability.Application
	}
	tenant := e.tenant
	privacy := e.privacy
	e.mu.Unlock()
	if appName == "" {
		return
	}
	if tenant == "" {
		tenant = "default"
	}
	clean, guard := a.memoryCleaner(privacy)
	cue := "assist:recovery"
	desc := "Assisted recovery did not admit a safe action."
	conf := 0.55
	if admitted && targetName != "" {
		cue = "assist:" + strings.ToLower(targetName)
		desc = "Assisted recovery admitted safe button " + targetName + " while paused."
		conf = 0.80
	} else if failure != nil {
		desc = "Assisted recovery failed: " + clean(failure.Error())
		conf = 0.50
	}
	ctx, cancel := context.WithTimeout(context.Background(), memoryOpTimeout)
	defer cancel()
	_, _ = store.UpsertQuirk(ctx, memory.QuirkRecord{
		Application: clean(appName),
		Tenant:      clean(tenant),
		Kind:        "recovery",
		Cue:         clean(cue),
		Description: clean(desc),
		Confidence:  conf,
		SourceRunID: runID,
	}, guard)
}

func (a *App) memoryPromptContext(ctx context.Context, application, tenant, query string, clean func(string) string) string {
	if application == "" {
		return ""
	}
	store, err := a.MemoryStore()
	if err != nil {
		return ""
	}
	qctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	res, err := store.QueryContext(qctx, memory.QueryOptions{
		Application:  application,
		Tenant:       tenant,
		Query:        query,
		MaxQuirks:    6,
		MaxSelectors: 8,
		MaxPaths:     8,
	})
	if err != nil {
		return ""
	}
	block := memory.FormatPromptContext(res, memory.DefaultPromptMaxBytes)
	if block == "" {
		return ""
	}
	if clean != nil {
		return clean(block)
	}
	return block
}

type memoryQuirkPutRequest struct {
	Application string  `json:"application"`
	Tenant      string  `json:"tenant"`
	Kind        string  `json:"kind,omitempty"`
	Cue         string  `json:"cue"`
	Description string  `json:"description"`
	Confidence  float64 `json:"confidence,omitempty"`
	SourceRunID string  `json:"source_run_id,omitempty"`
	DecayDays   int     `json:"decay_days,omitempty"`
}

type memoryQuirkPutResponse struct {
	ID int64 `json:"id"`
}

func (a *App) configureMemory(register opRegistrar) error {
	ops := map[string]serve.Handler{
		"jarvis.memory.query": handler(func(ctx context.Context, p memory.QueryOptions) (memory.ContextResult, error) {
			store, err := a.MemoryStore()
			if err != nil {
				return memory.ContextResult{}, err
			}
			return store.QueryContext(ctx, p)
		}),
		"jarvis.memory.runs": handler(func(ctx context.Context, p memory.RunFilter) (memory.RunListResult, error) {
			store, err := a.MemoryStore()
			if err != nil {
				return memory.RunListResult{}, err
			}
			return store.ListRuns(ctx, p)
		}),
		"jarvis.memory.selectors": handler(func(ctx context.Context, p memory.SelectorFilter) (struct {
			Selectors []memory.SelectorStat `json:"selectors"`
		}, error) {
			store, err := a.MemoryStore()
			if err != nil {
				return struct {
					Selectors []memory.SelectorStat `json:"selectors"`
				}{}, err
			}
			list, err := store.ListSelectors(ctx, p)
			return struct {
				Selectors []memory.SelectorStat `json:"selectors"`
			}{list}, err
		}),
		"jarvis.memory.quirk.put": handler(func(ctx context.Context, p memoryQuirkPutRequest) (memoryQuirkPutResponse, error) {
			if strings.TrimSpace(p.Application) == "" || strings.TrimSpace(p.Tenant) == "" {
				return memoryQuirkPutResponse{}, errors.New("application and tenant are required")
			}
			store, err := a.MemoryStore()
			if err != nil {
				return memoryQuirkPutResponse{}, err
			}
			clean, guard := a.memoryCleaner(computer.PrivacyPolicy{})
			rec := memory.QuirkRecord{
				Application: clean(p.Application),
				Tenant:      clean(p.Tenant),
				Kind:        p.Kind,
				Cue:         clean(p.Cue),
				Description: clean(p.Description),
				Confidence:  p.Confidence,
				SourceRunID: clean(p.SourceRunID),
			}
			if rec.Kind == "" {
				rec.Kind = "manual"
			}
			if p.DecayDays > 0 {
				rec.DecayAt = time.Now().UTC().Add(time.Duration(p.DecayDays) * 24 * time.Hour)
			}
			id, err := store.UpsertQuirk(ctx, rec, guard)
			return memoryQuirkPutResponse{ID: id}, err
		}),
		"jarvis.memory.purge": handler(func(ctx context.Context, p memory.PurgeOptions) (memory.PurgeResult, error) {
			store, err := a.MemoryStore()
			if err != nil {
				return memory.PurgeResult{}, err
			}
			return store.Purge(ctx, p)
		}),
		"jarvis.memory.export-lessons": handler(func(ctx context.Context, p memory.ExportOptions) (memory.ExportResult, error) {
			store, err := a.MemoryStore()
			if err != nil {
				return memory.ExportResult{}, err
			}
			return store.ExportLessonsMarkdown(ctx, a.cfg.Root, p)
		}),
	}
	for name, h := range ops {
		if err := register(name, h); err != nil {
			return err
		}
	}
	return nil
}
