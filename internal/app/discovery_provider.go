package app

import (
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/bharathvbcr/Jarvis/internal/llmrouter"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
)

const (
	DiscoveryProviderGemini  = "gemini"
	DiscoveryProviderFixture = "fixture"
	// discoveryProviderCatalog marks a run answered by an approved catalog
	// capability, without a model.
	discoveryProviderCatalog = "catalog"
	DiscoveryEvidenceLive    = "live"
	DiscoveryEvidenceNotLive = "not live"
)

// defaultDiscoveryFixture is the recorded tool transcript used by --provider
// fixture. It is shaped like Manvi's Gemini mock-wire / replay fixtures: ordered
// model turns with tool calls, so the discovery loop can be exercised without
// GEMINI_API_KEY.
//
// It is embedded rather than located at runtime. Deriving the path from
// runtime.Caller worked under `go test` but not in the shipped binary, which is
// built with -trimpath: the recorded file name is then the module-relative path,
// and joining it to the working directory names a file that does not exist.
//
//go:embed testdata/discovery/balance-tool-transcript.json
var defaultDiscoveryFixture []byte

const defaultDiscoveryFixtureName = "embedded:balance-tool-transcript.json"

func discoveryEvidenceClass(provider string) string {
	if provider == DiscoveryProviderFixture {
		return DiscoveryEvidenceNotLive
	}
	return DiscoveryEvidenceLive
}

func discoveryLive(provider string) bool {
	return provider != "" && provider != DiscoveryProviderFixture
}

// resolveDiscoveryFixture validates an explicitly supplied fixture path. An
// empty path means the embedded transcript, which needs no resolution.
func resolveDiscoveryFixture(path string) (string, error) {
	if path == "" {
		return "", errors.New("fixture path unavailable")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(abs); err != nil {
		return "", fmt.Errorf("discovery fixture: %w", err)
	}
	return abs, nil
}

// plannerProvider is the model a discovery run talks to, and how the evidence
// names it.
type plannerProvider struct {
	Provider      llm.Provider
	Fixture       string
	PriceRevision string
}

// openPlannerProvider opens the planner's model, or the replay transcript. The
// fixture needs no key and spends nothing.
func openPlannerProvider(cfg PlannerConfig, fixturePath string, creds *credentials.Resolver, auth budget.Authorizer, clean func(string) string) (plannerProvider, error) {
	if cfg.Provider != ProviderFixture {
		opened, err := llmrouter.Open(cfg.target(), creds, auth, clean)
		if err != nil {
			return plannerProvider{}, err
		}
		return plannerProvider{Provider: opened.Provider, PriceRevision: opened.PriceRevision}, nil
	}
	if fixturePath == "" {
		inner, err := replay.Decode(defaultDiscoveryFixture, defaultDiscoveryFixtureName)
		if err != nil {
			return plannerProvider{}, err
		}
		return plannerProvider{Provider: inner, Fixture: defaultDiscoveryFixtureName, PriceRevision: llmrouter.FixturePriceRevision}, nil
	}
	path, err := resolveDiscoveryFixture(fixturePath)
	if err != nil {
		return plannerProvider{}, err
	}
	inner, err := replay.Load(path)
	if err != nil {
		return plannerProvider{}, err
	}
	return plannerProvider{Provider: inner, Fixture: path, PriceRevision: llmrouter.FixturePriceRevision}, nil
}

// planner is the planner configuration for one request: the profile's, with the
// request's provider, model and base URL applied.
func (a *App) planner(req DiscoveryRequest) (PlannerConfig, error) {
	cfg := a.ModelProfile().Planner
	target, err := overrideTarget(cfg.target(), req.Provider, req.Model, req.BaseURL)
	if err != nil {
		return PlannerConfig{}, err
	}
	cfg = cfg.withTarget(target)
	if cfg.Provider == ProviderFixture {
		if req.BaseURL != "" {
			return PlannerConfig{}, errors.New("base_url does not apply to the fixture provider")
		}
	} else {
		if req.Fixture != "" {
			return PlannerConfig{}, errors.New("fixture requires provider fixture")
		}
		if t, err := target.Normalize(); err == nil && llmrouter.PriceOf(t).ZeroCost {
			cfg.DailyCapUSD = 0 // the profile's cap was for the model this replaces
		}
	}
	return cfg.normalizeAndValidate()
}
