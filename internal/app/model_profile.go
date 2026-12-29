package app

import (
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// ModelProfileSchemaVersion is the current schema version for workspace model profiles.
const ModelProfileSchemaVersion = 1

// ModelRole identifies whether a model configuration serves discovery planning
// or bounded recovery/verification decisions.
type ModelRole string

const (
	RolePlanner ModelRole = "planner"
	RoleDecider ModelRole = "decider"
)

// Supported planner and decider provider/backend identifiers.
const (
	ProviderGemini       = "gemini"
	ProviderAnthropic    = "anthropic"
	ProviderBedrock      = "bedrock"
	ProviderXAI          = "xai"
	ProviderLocal        = "local"
	ProviderOpenAICompat = "openaicompat"
	ProviderOpenRouter   = "openrouter"
	ProviderFixture      = "fixture"

	DeciderKindLLM   = "llm"
	DeciderKindJev   = "jev"
	DeciderKindLappi = "lappi"

	DeciderWireSystemOne = ""
	DeciderWireGemini    = "gemini"

	defaultOpenRouterDecisionsEndpoint = "https://openrouter.ai/api/alpha/decisions"
	defaultOpenRouterDecisionsModel    = "typesafe/jev-1.13"
	openRouterCanonicalHost            = "openrouter.ai"
)

// ModelProfile separates Jarvis's model layer into independent planner
// (multi-step workflow discovery) and decider (bounded recovery/verification)
// roles. When no custom profile is configured, both roles default to
// gemini / gemini-3.8-flash.
type ModelProfile struct {
	SchemaVersion int           `json:"schema_version"`
	Planner       PlannerConfig `json:"planner"`
	Decider       DeciderConfig `json:"decider"`
}

// PlannerConfig configures the multimodal planner used by App.Discover.
type PlannerConfig struct {
	Provider         string  `json:"provider"`
	Model            string  `json:"model"`
	Endpoint         string  `json:"endpoint,omitempty"`
	Region           string  `json:"region,omitempty"`
	KeyEnv           string  `json:"key_env,omitempty"`
	DailyCapUSD      float64 `json:"daily_cap_usd,omitempty"`
	InputUSDPerMTok  float64 `json:"input_usd_per_mtok,omitempty"`
	OutputUSDPerMTok float64 `json:"output_usd_per_mtok,omitempty"`
}

// DeciderBackendConfig configures one bounded multiple-choice decider backend
// (an LLM provider adapter, a Vani-style HTTP Decisions API backend, or a Lappi
// Unix-socket backend).
type DeciderBackendConfig struct {
	Name             string  `json:"name,omitempty"`
	Kind             string  `json:"kind,omitempty"`
	Provider         string  `json:"provider,omitempty"`
	Model            string  `json:"model,omitempty"`
	Endpoint         string  `json:"endpoint,omitempty"`
	Socket           string  `json:"socket,omitempty"`
	Wire             string  `json:"wire,omitempty"`
	Region           string  `json:"region,omitempty"`
	KeyEnv           string  `json:"key_env,omitempty"`
	DailyCapUSD      float64 `json:"daily_cap_usd,omitempty"`
	InputUSDPerMTok  float64 `json:"input_usd_per_mtok,omitempty"`
	OutputUSDPerMTok float64 `json:"output_usd_per_mtok,omitempty"`
	TimeoutMS        int64   `json:"timeout_ms,omitempty"`
}

// DeciderConfig configures the decider router used by App.Assist and bounded
// verification choices. Operators may configure either a single inline backend
// or an ordered Backends fallback chain, plus an optional non-acting Shadow
// backend.
type DeciderConfig struct {
	DeciderBackendConfig
	Backends      []DeciderBackendConfig `json:"backends,omitempty"`
	Shadow        *DeciderBackendConfig  `json:"shadow,omitempty"`
	TimeoutMS     int64                  `json:"timeout_ms,omitempty"`
	ShadowGraceMS int64                  `json:"shadow_grace_ms,omitempty"`
}

// ModelProfileSummary is a safe, credential-free summary exposed by jarvis doctor.
type ModelProfileSummary struct {
	PlannerProvider string   `json:"planner_provider"`
	PlannerModel    string   `json:"planner_model"`
	DeciderBackends []string `json:"decider_backends"`
	ShadowBackend   string   `json:"shadow_backend,omitempty"`
}

// DefaultModelProfile returns the backward-compatible default workspace profile
// (gemini / gemini-3.8-flash for both planner and decider).
func DefaultModelProfile() ModelProfile {
	return ModelProfile{
		SchemaVersion: ModelProfileSchemaVersion,
		Planner: PlannerConfig{
			Provider: ProviderGemini,
			Model:    DiscoveryModel,
		},
		Decider: DeciderConfig{
			DeciderBackendConfig: DeciderBackendConfig{
				Name:     "gemini",
				Kind:     DeciderKindLLM,
				Provider: ProviderGemini,
				Model:    DiscoveryModel,
			},
		},
	}
}

func modelProfilePath(root string) string {
	return filepath.Join(root, ".local", "model-profile.json")
}

// LoadModelProfile loads <root>/.local/model-profile.json if present, or
// returns DefaultModelProfile() when the file does not exist.
func LoadModelProfile(root string) (ModelProfile, error) {
	path := modelProfilePath(root)
	raw, err := readBounded(path, 1<<20)
	if errors.Is(err, os.ErrNotExist) {
		return DefaultModelProfile(), nil
	}
	if err != nil {
		return ModelProfile{}, err
	}
	var p ModelProfile
	if err := workflow.DecodeStrict(raw, &p); err != nil {
		return ModelProfile{}, fmt.Errorf("model profile %s: %w", path, err)
	}
	p, err = p.NormalizeAndValidate()
	if err != nil {
		return ModelProfile{}, fmt.Errorf("model profile %s: %w", path, err)
	}
	return p, nil
}

// SaveModelProfile validates and atomically persists p to <root>/.local/model-profile.json.
func SaveModelProfile(root string, p ModelProfile) (ModelProfile, error) {
	normalized, err := p.NormalizeAndValidate()
	if err != nil {
		return ModelProfile{}, err
	}
	if err := writeJSON(modelProfilePath(root), normalized); err != nil {
		return ModelProfile{}, err
	}
	return normalized, nil
}

// splitProviderModel splits optional "provider:model" shorthand when model is empty.
func splitProviderModel(provider, model string) (string, string) {
	p := strings.TrimSpace(provider)
	m := strings.TrimSpace(model)
	if m == "" {
		if lhs, rhs, ok := strings.Cut(p, ":"); ok && lhs != "" && rhs != "" {
			return strings.ToLower(strings.TrimSpace(lhs)), strings.TrimSpace(rhs)
		}
	}
	return strings.ToLower(p), m
}

// NormalizeAndValidate applies defaults and validates every planner and decider
// setting, including loopback-only plain HTTP and strict host-to-key constraints.
func (p ModelProfile) NormalizeAndValidate() (ModelProfile, error) {
	if p.SchemaVersion == 0 {
		p.SchemaVersion = ModelProfileSchemaVersion
	}
	if p.SchemaVersion != ModelProfileSchemaVersion {
		return ModelProfile{}, fmt.Errorf("model profile schema_version %d, want %d", p.SchemaVersion, ModelProfileSchemaVersion)
	}
	planner, err := p.Planner.normalizeAndValidate()
	if err != nil {
		return ModelProfile{}, fmt.Errorf("planner: %w", err)
	}
	decider, err := p.Decider.normalizeAndValidate()
	if err != nil {
		return ModelProfile{}, fmt.Errorf("decider: %w", err)
	}
	return ModelProfile{
		SchemaVersion: p.SchemaVersion,
		Planner:       planner,
		Decider:       decider,
	}, nil
}

func (c PlannerConfig) normalizeAndValidate() (PlannerConfig, error) {
	c.Provider, c.Model = splitProviderModel(c.Provider, c.Model)
	if c.Provider == "" {
		c.Provider = ProviderGemini
	}
	switch c.Provider {
	case ProviderGemini, ProviderAnthropic, ProviderBedrock, ProviderXAI, ProviderLocal, ProviderOpenAICompat, ProviderFixture:
	default:
		return PlannerConfig{}, fmt.Errorf("unsupported planner provider %q", c.Provider)
	}
	if c.Model == "" {
		if c.Provider == ProviderGemini || c.Provider == ProviderFixture {
			c.Model = DiscoveryModel
		} else {
			return PlannerConfig{}, fmt.Errorf("model is required for planner provider %q", c.Provider)
		}
	}
	if c.Endpoint != "" {
		u, err := validateEndpointURL(c.Endpoint)
		if err != nil {
			return PlannerConfig{}, err
		}
		c.Endpoint = u.String()
	} else if c.Provider == ProviderOpenAICompat {
		return PlannerConfig{}, errors.New("endpoint is required for openaicompat provider")
	}
	if err := validateSpendBounds(c.DailyCapUSD, c.InputUSDPerMTok, c.OutputUSDPerMTok); err != nil {
		return PlannerConfig{}, err
	}
	return c, nil
}

func (c DeciderConfig) normalizeAndValidate() (DeciderConfig, error) {
	if c.TimeoutMS < 0 {
		return DeciderConfig{}, errors.New("timeout_ms must be non-negative")
	}
	if c.ShadowGraceMS < 0 {
		return DeciderConfig{}, errors.New("shadow_grace_ms must be non-negative")
	}
	if len(c.Backends) > 0 {
		out := make([]DeciderBackendConfig, len(c.Backends))
		seen := map[string]bool{}
		for i, b := range c.Backends {
			nb, err := b.normalizeAndValidate(fmt.Sprintf("backend-%d", i+1))
			if err != nil {
				return DeciderConfig{}, fmt.Errorf("backends[%d]: %w", i, err)
			}
			if seen[nb.Name] {
				return DeciderConfig{}, fmt.Errorf("duplicate decider backend name %q", nb.Name)
			}
			seen[nb.Name] = true
			out[i] = nb
		}
		c.Backends = out
	} else {
		// Single inline backend shorthand; defaults to gemini / gemini-3.8-flash.
		if c.DeciderBackendConfig.Kind == "" && c.DeciderBackendConfig.Provider == "" && c.DeciderBackendConfig.Model == "" && c.DeciderBackendConfig.Endpoint == "" && c.DeciderBackendConfig.Socket == "" {
			c.DeciderBackendConfig = DefaultModelProfile().Decider.DeciderBackendConfig
		}
		nb, err := c.DeciderBackendConfig.normalizeAndValidate("primary")
		if err != nil {
			return DeciderConfig{}, err
		}
		c.DeciderBackendConfig = nb
	}
	if c.Shadow != nil {
		ns, err := c.Shadow.normalizeAndValidate("shadow")
		if err != nil {
			return DeciderConfig{}, fmt.Errorf("shadow: %w", err)
		}
		c.Shadow = &ns
	}
	return c, nil
}

func (b DeciderBackendConfig) normalizeAndValidate(defaultName string) (DeciderBackendConfig, error) {
	b.Provider, b.Model = splitProviderModel(b.Provider, b.Model)
	b.Kind = strings.ToLower(strings.TrimSpace(b.Kind))
	b.Wire = strings.ToLower(strings.TrimSpace(b.Wire))
	if b.Kind == "" {
		switch {
		case b.Socket != "":
			b.Kind = DeciderKindLappi
		case b.Provider == ProviderOpenRouter:
			b.Kind = DeciderKindJev
		default:
			b.Kind = DeciderKindLLM
		}
	}
	switch b.Kind {
	case DeciderKindLLM:
		if b.Provider == "" {
			b.Provider = ProviderGemini
		}
		switch b.Provider {
		case ProviderGemini, ProviderAnthropic, ProviderBedrock, ProviderXAI, ProviderLocal, ProviderOpenAICompat:
		default:
			return DeciderBackendConfig{}, fmt.Errorf("unsupported llm decider provider %q", b.Provider)
		}
		if b.Model == "" {
			if b.Provider == ProviderGemini {
				b.Model = DiscoveryModel
			} else {
				return DeciderBackendConfig{}, fmt.Errorf("model is required for decider provider %q", b.Provider)
			}
		}
		if b.Endpoint != "" {
			u, err := validateEndpointURL(b.Endpoint)
			if err != nil {
				return DeciderBackendConfig{}, err
			}
			b.Endpoint = u.String()
		} else if b.Provider == ProviderOpenAICompat {
			return DeciderBackendConfig{}, errors.New("endpoint is required for openaicompat decider")
		}
	case DeciderKindJev:
		if b.Endpoint == "" {
			b.Endpoint = defaultOpenRouterDecisionsEndpoint
		}
		u, err := validateEndpointURL(b.Endpoint)
		if err != nil {
			return DeciderBackendConfig{}, err
		}
		b.Endpoint = u.String()
		if b.Model == "" {
			b.Model = defaultOpenRouterDecisionsModel
		}
		if b.Wire != DeciderWireSystemOne && b.Wire != "systemone" && b.Wire != DeciderWireGemini {
			return DeciderBackendConfig{}, fmt.Errorf("unsupported jev wire %q", b.Wire)
		}
		if b.Wire == "systemone" {
			b.Wire = DeciderWireSystemOne
		}
		if b.Provider == "" {
			switch {
			case b.Wire == DeciderWireGemini:
				b.Provider = ProviderGemini
			case strings.EqualFold(u.Hostname(), openRouterCanonicalHost):
				b.Provider = ProviderOpenRouter
			case isLoopbackHost(u.Hostname()):
				b.Provider = ProviderLocal
			default:
				b.Provider = ProviderOpenAICompat
			}
		}
	case DeciderKindLappi:
		b.Socket = strings.TrimSpace(b.Socket)
		if b.Socket == "" {
			return DeciderBackendConfig{}, errors.New("lappi decider requires an absolute Unix socket path")
		}
		if !filepath.IsAbs(b.Socket) {
			return DeciderBackendConfig{}, fmt.Errorf("lappi socket %q must be an absolute path", b.Socket)
		}
		if b.Provider == "" {
			b.Provider = DeciderKindLappi
		}
		if b.Model == "" {
			b.Model = "lappi"
		}
	default:
		return DeciderBackendConfig{}, fmt.Errorf("unsupported decider kind %q (must be llm, jev, or lappi)", b.Kind)
	}
	if b.TimeoutMS < 0 {
		return DeciderBackendConfig{}, errors.New("timeout_ms must be non-negative")
	}
	if err := validateSpendBounds(b.DailyCapUSD, b.InputUSDPerMTok, b.OutputUSDPerMTok); err != nil {
		return DeciderBackendConfig{}, err
	}
	b.Name = strings.TrimSpace(b.Name)
	if b.Name == "" {
		if b.Provider != "" {
			b.Name = b.Provider
		} else {
			b.Name = defaultName
		}
	}
	return b, nil
}

func validateSpendBounds(dailyCapUSD, inPerMTok, outPerMTok float64) error {
	if math.IsNaN(dailyCapUSD) || math.IsInf(dailyCapUSD, 0) || dailyCapUSD < 0 {
		return errors.New("daily_cap_usd must be a finite non-negative amount")
	}
	if math.IsNaN(inPerMTok) || math.IsInf(inPerMTok, 0) || inPerMTok < 0 || inPerMTok > 1000 {
		return errors.New("input_usd_per_mtok must be within [0, 1000]")
	}
	if math.IsNaN(outPerMTok) || math.IsInf(outPerMTok, 0) || outPerMTok < 0 || outPerMTok > 1000 {
		return errors.New("output_usd_per_mtok must be within [0, 1000]")
	}
	return nil
}

// EffectiveBackends returns the ordered primary+fallback decider chain.
func (c DeciderConfig) EffectiveBackends() []DeciderBackendConfig {
	if len(c.Backends) > 0 {
		return append([]DeciderBackendConfig(nil), c.Backends...)
	}
	return []DeciderBackendConfig{c.DeciderBackendConfig}
}

// Summary returns a credential-free summary for jarvis doctor.
func (p ModelProfile) Summary() ModelProfileSummary {
	backends := p.Decider.EffectiveBackends()
	names := make([]string, len(backends))
	for i, b := range backends {
		names[i] = fmt.Sprintf("%s:%s", b.Provider, b.Model)
	}
	out := ModelProfileSummary{
		PlannerProvider: p.Planner.Provider,
		PlannerModel:    p.Planner.Model,
		DeciderBackends: names,
	}
	if p.Decider.Shadow != nil {
		out.ShadowBackend = fmt.Sprintf("%s:%s", p.Decider.Shadow.Provider, p.Decider.Shadow.Model)
	}
	return out
}

// ReferencedProviders returns the sorted deduplicated list of providers
// referenced across planner, decider primary/fallback chain, and shadow.
func (p ModelProfile) ReferencedProviders() []string {
	set := map[string]bool{}
	add := func(provider string) {
		provider = strings.ToLower(strings.TrimSpace(provider))
		if provider != "" && provider != ProviderFixture {
			set[provider] = true
		}
	}
	add(p.Planner.Provider)
	for _, b := range p.Decider.EffectiveBackends() {
		add(b.Provider)
	}
	if p.Decider.Shadow != nil {
		add(p.Decider.Shadow.Provider)
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// providerRequiresCredential reports whether provider requires a configured API
// credential for live operation. Local servers, Lappi sockets, and replay
// fixtures operate without a remote API key.
func providerRequiresCredential(provider string) bool {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case ProviderLocal, DeciderKindLappi, ProviderFixture, "":
		return false
	default:
		return true
	}
}

// providerCredentialLabel returns a human-friendly label and remediation env var
// hint for jarvis doctor and readiness errors.
func providerCredentialMeta(provider string) (label, envHint string) {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case ProviderGemini:
		return "Gemini", "GEMINI_API_KEY"
	case ProviderAnthropic:
		return "Anthropic", "ANTHROPIC_API_KEY"
	case ProviderBedrock:
		return "Amazon Bedrock", "AWS_BEARER_TOKEN_BEDROCK or AWS_ACCESS_KEY_ID/AWS_SECRET_ACCESS_KEY"
	case ProviderXAI:
		return "xAI", "XAI_API_KEY"
	case ProviderOpenRouter:
		return "OpenRouter", "OPENROUTER_API_KEY"
	case ProviderOpenAICompat:
		return "OpenAI-compatible", "OPENAI_API_KEY"
	case ProviderLocal:
		return "Local model", "LOCAL_API_KEY (optional)"
	case DeciderKindLappi:
		return "Lappi socket", "none (local Unix socket)"
	default:
		return provider, "jarvis.key.set"
	}
}

// validateEndpointURL enforces loopback-only plain HTTP and forbids URL
// credentials or fragments, matching vani/decide/jev/jev.go:checkEndpoint.
func validateEndpointURL(endpoint string) (*url.URL, error) {
	trimmed := strings.TrimSpace(endpoint)
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("endpoint %q is not a valid URL", endpoint)
	}
	switch {
	case u.User != nil:
		return nil, errors.New("endpoint must not carry credentials in the URL; use jarvis.key.set or key_env")
	case !u.IsAbs() || u.Host == "" || u.Hostname() == "":
		return nil, fmt.Errorf("endpoint %q must be an absolute http(s) URL with a host", endpoint)
	case u.Fragment != "" || strings.Contains(trimmed, "#"):
		return nil, fmt.Errorf("endpoint %q must not contain a fragment", endpoint)
	case u.Scheme == "https":
	case u.Scheme == "http" && isLoopbackHost(u.Hostname()):
	case u.Scheme == "http":
		return nil, fmt.Errorf("endpoint %q: plain http is only allowed on loopback (localhost, 127.0.0.0/8, ::1)", endpoint)
	default:
		return nil, fmt.Errorf("endpoint %q: scheme must be https (or http on loopback)", endpoint)
	}
	return u, nil
}

// isLoopbackHost is true for "localhost" and loopback IP literals only. It
// never performs DNS resolution ("127.0.0.1.example.com" is not loopback).
func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// canonicalProviderHost returns the default vendor hostname for a hosted
// provider so default environment keys are never silently forwarded to an
// unrelated host.
func canonicalProviderHost(provider string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case ProviderGemini:
		return "generativelanguage.googleapis.com"
	case ProviderAnthropic:
		return "api.anthropic.com"
	case ProviderXAI:
		return "api.x.ai"
	case ProviderOpenRouter:
		return openRouterCanonicalHost
	default:
		return ""
	}
}

// hostAllowsEnvKey enforces strict host-to-key binding: a default vendor
// environment key may only travel to that vendor's canonical host. Non-canonical
// endpoints require an explicit per-backend credential (jarvis.key.set or
// explicit key_env).
func hostAllowsEnvKey(provider, endpoint, keySource string) bool {
	if endpoint == "" {
		return true
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	// Explicit workbench-memory or custom env var keys are bound by the operator.
	if keySource == "workbench-memory" || keySource == "test" {
		return true
	}
	if canonical := canonicalProviderHost(provider); canonical != "" {
		return strings.EqualFold(host, canonical)
	}
	// For local servers, OPENAI_API_KEY is only allowed on loopback.
	if provider == ProviderLocal && keySource == "OPENAI_API_KEY" {
		return isLoopbackHost(host)
	}
	return true
}

// validKeySetProvider reports whether jarvis.key.set accepts provider as a
// credential slot name.
func validKeySetProvider(provider string) bool {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case ProviderGemini, ProviderAnthropic, ProviderBedrock, ProviderXAI, ProviderLocal, ProviderOpenAICompat, ProviderOpenRouter:
		return true
	default:
		return false
	}
}
