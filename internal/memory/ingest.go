package memory

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/evidence"
	"github.com/bharathvbcr/Manvi/manvi/computer"
)

// ProfileRecord represents a reviewed desktop profile snapshot in app_profiles.
type ProfileRecord struct {
	Application  string   `json:"application"`
	Tenant       string   `json:"tenant"`
	WindowTitle  string   `json:"window_title"`
	PolicySHA256 string   `json:"policy_sha256"`
	Platforms    []string `json:"platforms"`
}

// RunRecord represents a persisted run summary in runs.
type RunRecord struct {
	RunID              string    `json:"run_id"`
	Application        string    `json:"application"`
	Tenant             string    `json:"tenant"`
	Kind               string    `json:"kind"`
	CapabilityID       string    `json:"capability_id,omitempty"`
	CapabilityRevision string    `json:"capability_revision,omitempty"`
	Phase              string    `json:"phase"`
	Outcome            string    `json:"outcome,omitempty"`
	Finished           bool      `json:"finished"`
	TimedOut           bool      `json:"timed_out,omitempty"`
	ErrorText          string    `json:"error_text,omitempty"`
	Operator           string    `json:"operator,omitempty"`
	EvidenceDir        string    `json:"evidence_dir,omitempty"`
	FrameCount         int       `json:"frame_count"`
	StartedAt          time.Time `json:"started_at"`
	FinishedAt         time.Time `json:"finished_at"`
}

// FrameSnapshot pairs a frame file prefix with its already-sanitized
// accessibility tree observation. Screenshot.Base64 must be empty.
type FrameSnapshot struct {
	FramePrefix string
	Observation computer.Observation
}

// QuirkRecord represents a control quirk, drift observation, or recovery note.
type QuirkRecord struct {
	ID          int64     `json:"id,omitempty"`
	Application string    `json:"application"`
	Tenant      string    `json:"tenant"`
	Kind        string    `json:"kind"`
	Cue         string    `json:"cue"`
	Description string    `json:"description"`
	Confidence  float64   `json:"confidence"`
	SourceRunID string    `json:"source_run_id,omitempty"`
	CreatedAt   time.Time `json:"created_at,omitempty"`
	UpdatedAt   time.Time `json:"updated_at,omitempty"`
	DecayAt     time.Time `json:"decay_at,omitempty"`
}

// SelectorOutcome records a single selector hit, fallback hit, or failure
// observation for selector_stats accounting and drift quirk derivation.
type SelectorOutcome struct {
	Target        string
	StrategyIndex uint64
	Fallback      bool
	Failed        bool
	Kind          string
	Reason        string
}

// RunIngestion bundles all sanitized artifacts from a finished run to persist
// atomically into SQLite.
type RunIngestion struct {
	Profile          *ProfileRecord
	Run              RunRecord
	Frames           []FrameSnapshot
	LocatorHits      []evidence.LocatorHit
	SelectorOutcomes []SelectorOutcome
	Recoveries       []evidence.RecoveryApplied
	Quirks           []QuirkRecord
	Guard            WriteGuard
}

// UpsertProfile records or updates a reviewed desktop profile in app_profiles.
func (s *Store) UpsertProfile(ctx context.Context, p ProfileRecord, guard WriteGuard) error {
	if p.Application == "" || p.Tenant == "" {
		return errors.New("profile application and tenant are required")
	}
	for field, val := range map[string]string{
		"application":   p.Application,
		"tenant":        p.Tenant,
		"window_title":  p.WindowTitle,
		"policy_sha256": p.PolicySHA256,
	} {
		if err := guard.ValidateText(field, val); err != nil {
			return err
		}
	}
	platformsJSON, err := json.Marshal(p.Platforms)
	if err != nil {
		return err
	}
	now := time.Now().UTC().Format(timeLayout)
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO app_profiles (application, tenant, window_title, policy_sha256, platforms_json, updated_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(application, tenant) DO UPDATE SET
			window_title = excluded.window_title,
			policy_sha256 = excluded.policy_sha256,
			platforms_json = excluded.platforms_json,
			updated_at = excluded.updated_at
	`, p.Application, p.Tenant, p.WindowTitle, p.PolicySHA256, string(platformsJSON), now)
	return err
}

// UpsertQuirk inserts or updates a quirk record with confidence and decay bounds.
func (s *Store) UpsertQuirk(ctx context.Context, q QuirkRecord, guard WriteGuard) (int64, error) {
	if err := validateQuirk(&q, guard); err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	id, err := upsertQuirkTx(ctx, tx, q)
	if err != nil {
		return 0, err
	}
	if err := pruneQuirksTx(ctx, tx, q.Application); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return id, nil
}

// IngestRun atomically persists a finished run's profile, summary, redacted UI
// nodes, selector hits, recovery quirks, and drift quirks.
func (s *Store) IngestRun(ctx context.Context, in RunIngestion) error {
	if in.Run.RunID == "" || in.Run.Application == "" || in.Run.Tenant == "" {
		return errors.New("run_id, application, and tenant are required for ingestion")
	}
	// Validate every payload BEFORE opening a transaction.
	if in.Profile != nil {
		for field, val := range map[string]string{
			"profile.application":  in.Profile.Application,
			"profile.tenant":       in.Profile.Tenant,
			"profile.window_title": in.Profile.WindowTitle,
		} {
			if err := in.Guard.ValidateText(field, val); err != nil {
				return err
			}
		}
	}
	// Jarvis generates these; a short watched value may occur in one by chance.
	for field, val := range map[string]string{
		"run.run_id":       in.Run.RunID,
		"run.evidence_dir": in.Run.EvidenceDir,
	} {
		if err := (WriteGuard{}).ValidateText(field, val); err != nil {
			return err
		}
	}
	for field, val := range map[string]string{
		"run.application":         in.Run.Application,
		"run.tenant":              in.Run.Tenant,
		"run.kind":                in.Run.Kind,
		"run.capability_id":       in.Run.CapabilityID,
		"run.capability_revision": in.Run.CapabilityRevision,
		"run.phase":               in.Run.Phase,
		"run.outcome":             in.Run.Outcome,
		"run.error_text":          in.Run.ErrorText,
		"run.operator":            in.Run.Operator,
	} {
		if err := in.Guard.ValidateText(field, val); err != nil {
			return err
		}
	}
	for i, f := range in.Frames {
		if f.Observation.Screenshot != nil && f.Observation.Screenshot.Base64 != "" {
			return fmt.Errorf("%w: frame %d carries non-empty screenshot base64", ErrScreenshotRejected, i)
		}
		if err := in.Guard.ValidateText("frame.prefix", f.FramePrefix); err != nil {
			return err
		}
		if err := in.Guard.ValidateText("frame.observation_id", f.Observation.ID); err != nil {
			return err
		}
		if err := in.Guard.ValidateText("frame.window_title", f.Observation.Surface.Title); err != nil {
			return err
		}
		for _, n := range f.Observation.Nodes {
			if err := validateNode(n, in.Guard); err != nil {
				return err
			}
		}
	}
	for _, h := range in.LocatorHits {
		if err := in.Guard.ValidateText("locator.target", h.Target); err != nil {
			return err
		}
	}
	for _, o := range in.SelectorOutcomes {
		if err := in.Guard.ValidateText("selector.target", o.Target); err != nil {
			return err
		}
		if err := in.Guard.ValidateText("selector.kind", o.Kind); err != nil {
			return err
		}
		if err := in.Guard.ValidateText("selector.reason", o.Reason); err != nil {
			return err
		}
	}
	quirks := append([]QuirkRecord(nil), in.Quirks...)
	for _, rec := range in.Recoveries {
		cue := fmt.Sprintf("recovery:%s", rec.ID)
		desc := fmt.Sprintf("Recovery %s triggered during step %s.", rec.ID, rec.StepID)
		quirks = append(quirks, QuirkRecord{
			Application: in.Run.Application,
			Tenant:      in.Run.Tenant,
			Kind:        "recovery",
			Cue:         cue,
			Description: desc,
			Confidence:  0.75,
			SourceRunID: in.Run.RunID,
		})
	}
	// Derive drift quirks from fallback strategy hits and selector failures.
	seenDrift := map[string]bool{}
	for _, q := range quirks {
		if q.Kind == "drift" && q.Cue != "" {
			seenDrift[q.Cue] = true
		}
	}
	for _, h := range in.LocatorHits {
		cue := fmt.Sprintf("drift:%s", h.Target)
		if h.StrategyIndex > 0 && h.Target != "" && !seenDrift[cue] {
			seenDrift[cue] = true
			quirks = append(quirks, QuirkRecord{
				Application: in.Run.Application,
				Tenant:      in.Run.Tenant,
				Kind:        "drift",
				Cue:         cue,
				Description: fmt.Sprintf("Target %q required fallback strategy rung %d; primary selector may have drifted.", h.Target, h.StrategyIndex),
				Confidence:  0.70,
				SourceRunID: in.Run.RunID,
			})
		}
	}
	quirks = appendDriftQuirksFromOutcomes(quirks, seenDrift, in.Run.Application, in.Run.Tenant, in.Run.RunID, in.SelectorOutcomes)
	for i := range quirks {
		if err := validateQuirk(&quirks[i], in.Guard); err != nil {
			return err
		}
	}

	now := time.Now().UTC()
	startedAt := in.Run.StartedAt
	if startedAt.IsZero() {
		startedAt = now
	}
	finishedAt := in.Run.FinishedAt
	if finishedAt.IsZero() {
		finishedAt = now
	}
	frameCount := in.Run.FrameCount
	if frameCount == 0 && len(in.Frames) > 0 {
		frameCount = len(in.Frames)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if in.Profile != nil {
		platformsJSON, err := json.Marshal(in.Profile.Platforms)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO app_profiles (application, tenant, window_title, policy_sha256, platforms_json, updated_at)
			VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT(application, tenant) DO UPDATE SET
				window_title = excluded.window_title,
				policy_sha256 = excluded.policy_sha256,
				platforms_json = excluded.platforms_json,
				updated_at = excluded.updated_at
		`, in.Profile.Application, in.Profile.Tenant, in.Profile.WindowTitle, in.Profile.PolicySHA256, string(platformsJSON), now.Format(timeLayout)); err != nil {
			return fmt.Errorf("upsert app_profiles: %w", err)
		}
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO runs (
			run_id, application, tenant, kind, capability_id, capability_revision,
			phase, outcome, finished, timed_out, error_text, operator, evidence_dir,
			frame_count, started_at, finished_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(run_id) DO UPDATE SET
			phase = excluded.phase,
			outcome = excluded.outcome,
			finished = excluded.finished,
			timed_out = excluded.timed_out,
			error_text = excluded.error_text,
			frame_count = excluded.frame_count,
			finished_at = excluded.finished_at
	`,
		in.Run.RunID, in.Run.Application, in.Run.Tenant, in.Run.Kind,
		in.Run.CapabilityID, in.Run.CapabilityRevision, in.Run.Phase, in.Run.Outcome,
		boolToInt(in.Run.Finished), boolToInt(in.Run.TimedOut), in.Run.ErrorText,
		in.Run.Operator, in.Run.EvidenceDir, frameCount,
		startedAt.UTC().Format(timeLayout), finishedAt.UTC().Format(timeLayout),
	); err != nil {
		return fmt.Errorf("upsert runs: %w", err)
	}

	if len(in.LocatorHits) > 0 || len(in.SelectorOutcomes) > 0 {
		seenAt := finishedAt.UTC().Format(timeLayout)
		for _, h := range in.LocatorHits {
			if h.Target == "" {
				continue
			}
			fallbackInc := 0
			if h.StrategyIndex > 0 {
				fallbackInc = 1
			}
			if err := upsertSelectorStatTx(ctx, tx, in.Run.Application, in.Run.Tenant, h.Target, h.StrategyIndex, 1, fallbackInc, 0, in.Run.RunID, seenAt); err != nil {
				return fmt.Errorf("upsert selector_stats: %w", err)
			}
		}
		for _, o := range in.SelectorOutcomes {
			if err := upsertSelectorOutcomeTx(ctx, tx, in.Run.Application, in.Run.Tenant, in.Run.RunID, seenAt, o); err != nil {
				return fmt.Errorf("upsert selector_stats: %w", err)
			}
		}
	}

	for _, q := range quirks {
		if _, err := upsertQuirkTx(ctx, tx, q); err != nil {
			return fmt.Errorf("upsert quirk: %w", err)
		}
	}

	if err := pruneBoundedTx(ctx, tx, in.Run.Application); err != nil {
		return fmt.Errorf("prune bounded tables: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return s.ingestFrames(ctx, in, finishedAt)
}

// ingestBatchNodes bounds one transaction of nodes, so a long run neither loses
// everything at its deadline nor holds the database from other processes.
const ingestBatchNodes = 2000

// ingestFrames adds the nodes of a run that is already recorded. Only the newest
// frames are written, since the per-application cap would drop the others again.
func (s *Store) ingestFrames(ctx context.Context, in RunIngestion, finishedAt time.Time) error {
	frames := in.Frames
	nodes := 0
	for i := len(frames) - 1; i >= 0; i-- {
		if nodes += len(frames[i].Observation.Nodes); nodes >= DefaultMaxNodesPerApp {
			frames = frames[i:]
			break
		}
	}
	for len(frames) > 0 {
		n := 0
		for size := 0; n < len(frames) && size < ingestBatchNodes; n++ {
			size += len(frames[n].Observation.Nodes)
		}
		if err := s.ingestFrameBatch(ctx, in.Run, frames[:n], finishedAt); err != nil {
			return err
		}
		frames = frames[n:]
	}
	return nil
}

func (s *Store) ingestFrameBatch(ctx context.Context, run RunRecord, frames []FrameSnapshot, finishedAt time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO ui_nodes (
			run_id, application, tenant, observation_id, frame_prefix,
			node_id, role, name, identifier, ancestor_name, ui_path,
			enabled, editable, value_redacted, seen_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`)
	if err != nil {
		return fmt.Errorf("prepare ui_nodes insert: %w", err)
	}
	defer stmt.Close()
	seenAt := finishedAt.UTC().Format(timeLayout)
	for _, f := range frames {
		paths, ancestors := buildNodePaths(f.Observation.Surface.Title, f.Observation.Nodes)
		for i, n := range f.Observation.Nodes {
			idStr := ""
			if n.Identifier != nil {
				idStr = *n.Identifier
			}
			valStr := ""
			if n.Value != nil {
				valStr = *n.Value
			}
			if _, err := stmt.ExecContext(ctx,
				run.RunID, run.Application, run.Tenant,
				f.Observation.ID, f.FramePrefix,
				n.ID, n.Role, n.Name, idStr, ancestors[i], paths[i],
				boolToInt(n.Enabled), boolToInt(n.Editable), valStr, seenAt,
			); err != nil {
				return fmt.Errorf("insert ui_node: %w", err)
			}
		}
	}
	if err := pruneBoundedTx(ctx, tx, run.Application); err != nil {
		return fmt.Errorf("prune bounded tables: %w", err)
	}
	return tx.Commit()
}

// RecordSelectorOutcomes atomically persists standalone selector telemetry
// (such as App.Drift checks or replay drift pauses) into selector_stats and
// app_quirks while enforcing bounded per-application caps.
func (s *Store) RecordSelectorOutcomes(ctx context.Context, application, tenant, runID string, outcomes []SelectorOutcome, quirks []QuirkRecord, guard WriteGuard) error {
	application = strings.TrimSpace(application)
	tenant = strings.TrimSpace(tenant)
	if application == "" || tenant == "" {
		return errors.New("application and tenant are required for selector telemetry")
	}
	if len(outcomes) == 0 && len(quirks) == 0 {
		return nil
	}
	for field, val := range map[string]string{
		"selector.application": application,
		"selector.tenant":      tenant,
	} {
		if err := guard.ValidateText(field, val); err != nil {
			return err
		}
	}
	if err := (WriteGuard{}).ValidateText("selector.run_id", runID); err != nil {
		return err
	}
	for _, o := range outcomes {
		if err := guard.ValidateText("selector.target", o.Target); err != nil {
			return err
		}
		if err := guard.ValidateText("selector.kind", o.Kind); err != nil {
			return err
		}
		if err := guard.ValidateText("selector.reason", o.Reason); err != nil {
			return err
		}
	}
	allQuirks := append([]QuirkRecord(nil), quirks...)
	seenDrift := map[string]bool{}
	for _, q := range allQuirks {
		if q.Kind == "drift" && q.Cue != "" {
			seenDrift[q.Cue] = true
		}
	}
	allQuirks = appendDriftQuirksFromOutcomes(allQuirks, seenDrift, application, tenant, runID, outcomes)
	for i := range allQuirks {
		if err := validateQuirk(&allQuirks[i], guard); err != nil {
			return err
		}
	}

	seenAt := time.Now().UTC().Format(timeLayout)
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	for _, o := range outcomes {
		if err := upsertSelectorOutcomeTx(ctx, tx, application, tenant, runID, seenAt, o); err != nil {
			return fmt.Errorf("upsert selector_stats: %w", err)
		}
	}
	for _, q := range allQuirks {
		if _, err := upsertQuirkTx(ctx, tx, q); err != nil {
			return fmt.Errorf("upsert quirk: %w", err)
		}
	}
	if err := pruneSelectorsTx(ctx, tx, application); err != nil {
		return fmt.Errorf("prune selector_stats: %w", err)
	}
	if err := pruneQuirksTx(ctx, tx, application); err != nil {
		return fmt.Errorf("prune app_quirks: %w", err)
	}
	return tx.Commit()
}

func appendDriftQuirksFromOutcomes(quirks []QuirkRecord, seenDrift map[string]bool, application, tenant, runID string, outcomes []SelectorOutcome) []QuirkRecord {
	for _, o := range outcomes {
		if o.Target == "" {
			continue
		}
		cue := fmt.Sprintf("drift:%s", o.Target)
		if seenDrift[cue] {
			continue
		}
		if o.Failed {
			seenDrift[cue] = true
			desc := fmt.Sprintf("Target %q selector rung %d failed", o.Target, o.StrategyIndex)
			if o.Kind != "" {
				desc += fmt.Sprintf(" (%s)", o.Kind)
			}
			if o.Reason != "" {
				desc += ": " + o.Reason
			}
			desc += "."
			quirks = append(quirks, QuirkRecord{
				Application: application,
				Tenant:      tenant,
				Kind:        "drift",
				Cue:         cue,
				Description: desc,
				Confidence:  0.80,
				SourceRunID: runID,
			})
		} else if o.Fallback || o.StrategyIndex > 0 {
			seenDrift[cue] = true
			quirks = append(quirks, QuirkRecord{
				Application: application,
				Tenant:      tenant,
				Kind:        "drift",
				Cue:         cue,
				Description: fmt.Sprintf("Target %q required fallback strategy rung %d; primary selector may have drifted.", o.Target, o.StrategyIndex),
				Confidence:  0.70,
				SourceRunID: runID,
			})
		}
	}
	return quirks
}

func upsertSelectorOutcomeTx(ctx context.Context, tx *sql.Tx, application, tenant, runID, seenAt string, o SelectorOutcome) error {
	if o.Target == "" {
		return nil
	}
	if o.Failed {
		return upsertSelectorStatTx(ctx, tx, application, tenant, o.Target, o.StrategyIndex, 0, 0, 1, runID, seenAt)
	}
	fallbackInc := 0
	if o.Fallback || o.StrategyIndex > 0 {
		fallbackInc = 1
	}
	return upsertSelectorStatTx(ctx, tx, application, tenant, o.Target, o.StrategyIndex, 1, fallbackInc, 0, runID, seenAt)
}

func upsertSelectorStatTx(ctx context.Context, tx *sql.Tx, application, tenant, target string, strategyIndex uint64, hitsInc, fallbackInc, failInc int, runID, seenAt string) error {
	initScore := 0.0
	if hitsInc > 0 {
		initScore = initialReliability(strategyIndex)
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO selector_stats (
			application, tenant, target, strategy_index,
			hits, fallback_hits, failures, reliability_score,
			last_run_id, last_seen_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(application, tenant, target, strategy_index) DO UPDATE SET
			hits = selector_stats.hits + excluded.hits,
			fallback_hits = selector_stats.fallback_hits + excluded.fallback_hits,
			failures = selector_stats.failures + excluded.failures,
			reliability_score = MAX(0.0, CAST(selector_stats.hits + excluded.hits - (selector_stats.fallback_hits + excluded.fallback_hits) * 0.25 AS REAL)
				/ CAST(selector_stats.hits + excluded.hits + selector_stats.failures + excluded.failures AS REAL)),
			last_run_id = CASE
				WHEN excluded.last_run_id != '' THEN excluded.last_run_id
				ELSE selector_stats.last_run_id
			END,
			last_seen_at = excluded.last_seen_at
	`,
		application, tenant, target, int64(strategyIndex),
		hitsInc, fallbackInc, failInc, initScore,
		runID, seenAt,
	)
	return err
}

func initialReliability(strategyIndex uint64) float64 {
	if strategyIndex == 0 {
		return 1.0
	}
	return 0.75
}

func validateNode(n computer.Node, guard WriteGuard) error {
	for field, val := range map[string]string{
		"node.id":   n.ID,
		"node.role": n.Role,
		"node.name": n.Name,
	} {
		if err := guard.ValidateText(field, val); err != nil {
			return err
		}
	}
	if n.Identifier != nil {
		if err := guard.ValidateText("node.identifier", *n.Identifier); err != nil {
			return err
		}
	}
	if n.Value != nil {
		if err := guard.ValidateText("node.value", *n.Value); err != nil {
			return err
		}
	}
	return nil
}

func validateQuirk(q *QuirkRecord, guard WriteGuard) error {
	q.Application = strings.TrimSpace(q.Application)
	q.Tenant = strings.TrimSpace(q.Tenant)
	q.Kind = strings.TrimSpace(q.Kind)
	q.Cue = strings.TrimSpace(q.Cue)
	q.Description = strings.TrimSpace(q.Description)
	if q.Application == "" || q.Tenant == "" || q.Cue == "" || q.Description == "" {
		return errors.New("quirk requires application, tenant, cue, and description")
	}
	if q.Kind == "" {
		q.Kind = "quirk"
	}
	switch q.Kind {
	case "quirk", "recovery", "drift", "manual":
	default:
		return fmt.Errorf("unsupported quirk kind %q", q.Kind)
	}
	if math.IsNaN(q.Confidence) || q.Confidence <= 0 {
		q.Confidence = 0.5
	}
	if q.Confidence > 1 {
		q.Confidence = 1
	}
	now := time.Now().UTC()
	if q.CreatedAt.IsZero() {
		q.CreatedAt = now
	}
	if q.UpdatedAt.IsZero() {
		q.UpdatedAt = now
	}
	if q.DecayAt.IsZero() {
		q.DecayAt = now.Add(DefaultQuirkTTL)
	}
	for field, val := range map[string]string{
		"quirk.application": q.Application,
		"quirk.tenant":      q.Tenant,
		"quirk.cue":         q.Cue,
		"quirk.description": q.Description,
	} {
		if err := guard.ValidateText(field, val); err != nil {
			return err
		}
	}
	return nil
}

func upsertQuirkTx(ctx context.Context, tx *sql.Tx, q QuirkRecord) (int64, error) {
	created := q.CreatedAt.UTC().Format(timeLayout)
	updated := q.UpdatedAt.UTC().Format(timeLayout)
	decay := q.DecayAt.UTC().Format(timeLayout)
	_, err := tx.ExecContext(ctx, `
		INSERT INTO app_quirks (
			application, tenant, kind, cue, description,
			confidence, source_run_id, created_at, updated_at, decay_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(application, tenant, kind, cue) DO UPDATE SET
			description = excluded.description,
			confidence = CASE
				WHEN excluded.confidence > app_quirks.confidence THEN excluded.confidence
				ELSE MIN(1.0, app_quirks.confidence + 0.05)
			END,
			source_run_id = CASE
				WHEN excluded.source_run_id != '' THEN excluded.source_run_id
				ELSE app_quirks.source_run_id
			END,
			updated_at = excluded.updated_at,
			decay_at = excluded.decay_at
	`, q.Application, q.Tenant, q.Kind, q.Cue, q.Description, q.Confidence, q.SourceRunID, created, updated, decay)
	if err != nil {
		return 0, err
	}
	var id int64
	if err := tx.QueryRowContext(ctx, `
		SELECT id FROM app_quirks WHERE application = ? AND tenant = ? AND kind = ? AND cue = ?
	`, q.Application, q.Tenant, q.Kind, q.Cue).Scan(&id); err != nil {
		return 0, err
	}
	return id, nil
}

func pruneBoundedTx(ctx context.Context, tx *sql.Tx, application string) error {
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM runs WHERE run_id IN (
			SELECT run_id FROM runs ORDER BY started_at DESC LIMIT -1 OFFSET ?
		)
	`, DefaultMaxRuns); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM ui_nodes WHERE id IN (
			SELECT id FROM ui_nodes WHERE application = ? ORDER BY id DESC LIMIT -1 OFFSET ?
		)
	`, application, DefaultMaxNodesPerApp); err != nil {
		return err
	}
	if err := pruneSelectorsTx(ctx, tx, application); err != nil {
		return err
	}
	return pruneQuirksTx(ctx, tx, application)
}

func pruneSelectorsTx(ctx context.Context, tx *sql.Tx, application string) error {
	_, err := tx.ExecContext(ctx, `
		DELETE FROM selector_stats WHERE rowid IN (
			SELECT rowid FROM selector_stats WHERE application = ?
			ORDER BY last_seen_at DESC, (hits + failures) DESC, target ASC, strategy_index ASC
			LIMIT -1 OFFSET ?
		)
	`, application, DefaultMaxSelectorsPerApp)
	return err
}

func pruneQuirksTx(ctx context.Context, tx *sql.Tx, application string) error {
	_, err := tx.ExecContext(ctx, `
		DELETE FROM app_quirks WHERE id IN (
			SELECT id FROM app_quirks WHERE application = ?
			ORDER BY confidence DESC, updated_at DESC
			LIMIT -1 OFFSET ?
		)
	`, application, DefaultMaxQuirksPerApp)
	return err
}

func buildNodePaths(windowTitle string, nodes []computer.Node) ([]string, []string) {
	byID := make(map[string]computer.Node, len(nodes))
	for _, n := range nodes {
		if n.ID != "" {
			byID[n.ID] = n
		}
	}
	paths := make([]string, len(nodes))
	ancestors := make([]string, len(nodes))
	for i, n := range nodes {
		var segments []string
		visited := map[string]bool{}
		cur := n
		ancestor := ""
		for depth := 0; depth < 16; depth++ {
			seg := nodeSegment(cur)
			if seg != "" {
				segments = append(segments, seg)
			}
			if cur.Parent == nil || *cur.Parent == "" || visited[*cur.Parent] {
				break
			}
			visited[*cur.Parent] = true
			parent, ok := byID[*cur.Parent]
			if !ok {
				break
			}
			if ancestor == "" && parent.Name != "" {
				ancestor = parent.Name
			}
			cur = parent
		}
		if windowTitle != "" {
			segments = append(segments, "window:"+windowTitle)
		}
		for l, r := 0, len(segments)-1; l < r; l, r = l+1, r-1 {
			segments[l], segments[r] = segments[r], segments[l]
		}
		paths[i] = strings.Join(segments, " > ")
		ancestors[i] = ancestor
	}
	return paths, ancestors
}

func nodeSegment(n computer.Node) string {
	role := n.Role
	if role == "" {
		role = "node"
	}
	var b strings.Builder
	b.WriteString(role)
	if n.Name != "" {
		b.WriteByte(':')
		b.WriteString(n.Name)
	}
	if n.Identifier != nil && *n.Identifier != "" {
		b.WriteString(" [")
		b.WriteString(*n.Identifier)
		b.WriteByte(']')
	}
	return b.String()
}

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}
