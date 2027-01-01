package app

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"runtime"

	"github.com/bharathvbcr/Jarvis/internal/evidence"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
	"github.com/bharathvbcr/Manvi/manvi/workflow/catalog"
)

const (
	// defaultMaxQualificationWorkers bounds concurrent background qualification jobs.
	defaultMaxQualificationWorkers = 2

	qualificationSourceOfflineDryRun = "qualify_dry_run"
)

// scheduleQualification submits a newly distilled catalog revision to the
// bounded background qualification worker tracked by App.background.
// It never promotes a capability; promotion remains human-only via catalog_gate.go.
func (a *App) scheduleQualification(entry catalog.Entry) {
	if a.ctx.Err() != nil {
		return
	}
	a.background.start(func(bgCtx context.Context) {
		ctx, cancel := context.WithCancel(a.ctx)
		defer cancel()
		stopBg := context.AfterFunc(bgCtx, cancel)
		defer stopBg()

		sem := a.qualifySem
		if sem != nil {
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
		}
		a.qualifyRevision(ctx, entry)
	})
}

// qualifyRevision performs non-mutating pre-approval verification checks on a
// distilled capability revision, updates its stability metadata, and logs
// readiness for human promotion. It skips live desktop execution for mutating
// capabilities or when no interactive desktop session is available, falling
// back to offline compile, contract, and policy dry-run checks.
func (a *App) qualifyRevision(ctx context.Context, entry catalog.Entry) {
	if ctx.Err() != nil {
		return
	}
	current, err := a.Catalog().Get(entry.ID, entry.Revision)
	if err != nil || current.SHA256 != entry.SHA256 || current.Status == catalog.StatusRevoked {
		return
	}

	prog, err := a.Compile(current.Path)
	if err != nil {
		slog.Warn("background qualification compile failed",
			"capability_id", current.ID,
			"revision", current.Revision,
			"error", err,
		)
		return
	}
	if prog.Digest() != current.SHA256 {
		slog.Warn("background qualification digest mismatch",
			"capability_id", current.ID,
			"revision", current.Revision,
		)
		return
	}

	if ctx.Err() != nil {
		return
	}

	passed, checkMode, reason := a.runNonMutatingQualificationChecks(ctx, current, prog)
	if ctx.Err() != nil {
		return
	}

	st, stErr := a.recordQualificationStability(prog, passed, qualificationSourceOfflineDryRun)
	if stErr != nil {
		slog.Warn("background qualification failed to record stability",
			"capability_id", current.ID,
			"revision", current.Revision,
			"error", stErr,
		)
		return
	}

	if passed {
		slog.Info("distilled revision passed pre-approval qualification; ready for human promotion",
			"capability_id", current.ID,
			"revision", current.Revision,
			"mode", checkMode,
			"read_only", isReadOnlyCapability(prog.Capability()),
			"runs", st.Runs,
			"success_rate", st.SuccessRate,
			"status", current.Status,
		)
	} else {
		slog.Warn("distilled revision failed pre-approval qualification",
			"capability_id", current.ID,
			"revision", current.Revision,
			"mode", checkMode,
			"reason", reason,
			"runs", st.Runs,
			"success_rate", st.SuccessRate,
		)
	}
}

func (a *App) runNonMutatingQualificationChecks(ctx context.Context, entry catalog.Entry, prog *workflow.Program) (passed bool, mode string, reason string) {
	capDoc := prog.Capability()
	readOnly := isReadOnlyCapability(capDoc)
	if !readOnly {
		mode = "offline_dry_run_mutating"
	} else if !a.hasInteractiveDesktopSession() {
		mode = "offline_dry_run_headless"
	} else {
		// Even when a desktop session is available, keep background
		// qualification strictly non-mutating without disturbing live windows.
		mode = "offline_dry_run"
	}

	if ctx.Err() != nil {
		return false, mode, ctx.Err().Error()
	}

	// Find associated task-memory metadata (tenant, companion contract path).
	var memEntry *TaskMemoryEntry
	if entries, err := a.taskMemory.Entries(); err == nil {
		for i := range entries {
			e := &entries[i]
			if e.CapabilityID == entry.ID && e.Revision == entry.Revision && (entry.SHA256 == "" || e.CapabilitySHA256 == entry.SHA256) {
				cp := e.clone()
				memEntry = &cp
				break
			}
		}
	}

	// Verify companion acceptance contract if present on disk.
	contractPath := ""
	if memEntry != nil && memEntry.ContractPath != "" {
		contractPath = memEntry.ContractPath
	} else if rel, err := companionContractRelPath(entry.ID, entry.Revision); err == nil {
		if _, statErr := os.Stat(a.resolve(rel)); statErr == nil {
			contractPath = rel
		}
	}
	if contractPath != "" {
		raw, err := readBounded(a.resolve(contractPath), workflow.MaxArtifactBytes)
		if err != nil {
			return false, mode, "companion contract unreadable: " + err.Error()
		}
		var doc evidence.Contract
		if err := workflow.DecodeStrict(raw, &doc); err != nil {
			return false, mode, "companion contract invalid: " + err.Error()
		}
		if doc.SchemaVersion != 1 || len(doc.Criteria) == 0 {
			return false, mode, "companion contract missing schema_version=1 or criteria"
		}
	}

	// Verify capability still satisfies the tenant's reviewed policy when tenant is known.
	if memEntry != nil && memEntry.Tenant != "" {
		binding, err := a.profile(memEntry.Tenant)
		if err != nil {
			return false, mode, "tenant profile unavailable: " + err.Error()
		}
		if err := validateProgram(prog, binding.Profile, binding.Policy, false); err != nil {
			return false, mode, "policy validation failed: " + err.Error()
		}
	}

	return true, mode, ""
}

// hasInteractiveDesktopSession reports whether a local broker binary and an
// interactive desktop display session appear to be available.
func (a *App) hasInteractiveDesktopSession() bool {
	if a.cfg.Broker == "" {
		return false
	}
	info, err := os.Stat(a.cfg.Broker)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	switch runtime.GOOS {
	case "darwin", "windows":
		return true
	default:
		return os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != ""
	}
}

// recordQualificationStability folds a background qualification result into
// the revision's catalog.Stability without modifying approval status.
func (a *App) recordQualificationStability(p *workflow.Program, succeeded bool, source string) (catalog.Stability, error) {
	if p == nil {
		return catalog.Stability{}, errors.New("compiled program required")
	}
	c := p.Capability()
	sha := p.Digest()

	unlock, err := a.lockStability()
	if err != nil {
		return catalog.Stability{}, err
	}
	defer unlock()

	prior := a.storedStability(c.ID, c.Revision, sha)
	next := foldStability(prior, succeeded, succeeded, 0, nil)
	if source != "" {
		next.Source = source
	}
	// Catalog keeps stability only on its current pointer; draft revisions hold
	// their stability metrics in task memory until promoted by a human.
	_ = a.Catalog().SetStability(c.ID, c.Revision, sha, next)
	if err := a.taskMemory.UpdateStability(c.ID, c.Revision, sha, next); err != nil {
		return next, err
	}
	return next, nil
}
