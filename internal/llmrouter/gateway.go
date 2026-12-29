package llmrouter

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/anthropic"
	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/gemini"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
	"github.com/bharathvbcr/Manvi/manvi/llm/openaicompat"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/llm/xai"
)

const (
	defaultOpenAICompatBaseURL         = "https://api.openai.com/v1"
	defaultOpenAICompatContextWindow   = 128000
	defaultOpenAICompatMaxOutputTokens = 8192
)

// Options configures a Gateway instance.
type Options struct {
	Root               string
	Credentials        *credentials.Resolver
	Config             *Config
	DefaultFixture     []byte
	DefaultFixtureName string
}

// ResolvedRole describes the validated provider and model selected for a role.
type ResolvedRole struct {
	Role           string
	Provider       string
	Model          string
	CredentialSlot string
	PriceRevision  string
	Capability     llm.Capability
	Live           bool
}

// Gateway wraps Manvi's llm.Registry and instantiates all six non-replay Manvi
// adapters plus the replay fixture provider.
type Gateway struct {
	root               string
	cfg                Config
	creds              *credentials.Resolver
	registry           *llm.Registry
	defaultFixture     []byte
	defaultFixtureName string
}

// openAICompatProvider adapts *openaicompat.Adapter to llm.Provider by adding
// Capability resolution while preserving AttemptGateSupported and AppliedMaxTokens.
type openAICompatProvider struct {
	*openaicompat.Adapter
	contextWindow     int
	maxOutputTokens   int
	supportsTools     bool
	supportsImages    bool
	supportsReasoning bool
}

func (p *openAICompatProvider) Capability(model string) (llm.Capability, bool) {
	m := strings.TrimSpace(model)
	if m == "" {
		return llm.Capability{}, false
	}
	return llm.Capability{
		Provider:          p.Name(),
		Model:             m,
		ContextWindow:     p.contextWindow,
		MaxOutputTokens:   p.maxOutputTokens,
		SupportsTools:     p.supportsTools,
		SupportsStreaming: true,
		SupportsImages:    p.supportsImages,
		SupportsReasoning: p.supportsReasoning,
	}, true
}

// New constructs a Gateway with all six live Manvi adapters and the fixture
// provider registered into an llm.Registry.
func New(opts Options) (*Gateway, error) {
	var cfg Config
	if opts.Config != nil {
		cfg = *opts.Config
	} else {
		loaded, err := LoadConfig(opts.Root)
		if err != nil {
			return nil, err
		}
		cfg = loaded
	}
	creds := opts.Credentials
	if creds == nil {
		creds = credentials.NewResolver()
	}
	ensureOpenAICompatRequirement(creds)

	reg := llm.NewRegistry()
	g := &Gateway{
		root:               opts.Root,
		cfg:                cfg,
		creds:              creds,
		registry:           reg,
		defaultFixture:     opts.DefaultFixture,
		defaultFixtureName: opts.DefaultFixtureName,
	}

	if err := g.registerAll(); err != nil {
		return nil, err
	}
	return g, nil
}

func ensureOpenAICompatRequirement(creds *credentials.Resolver) {
	if creds == nil {
		return
	}
	creds.Require(credentials.Requirement{
		Provider: ProviderOpenAICompat,
		EnvVars:  []string{"OPENAI_API_KEY", "OPENAICOMPAT_API_KEY"},
		Doc:      "API key for OpenAI-compatible chat-completions endpoint",
	})
}

func (g *Gateway) resolveSecret(provider string) func() (credentials.Secret, error) {
	slot := g.cfg.CredentialSlotFor(provider)
	return func() (credentials.Secret, error) {
		return g.creds.Resolve(slot)
	}
}

func (g *Gateway) wrapMetered(provider string, inner llm.Provider) llm.Provider {
	pc := g.cfg.Providers[provider]
	return &MeteredProvider{
		Inner:          inner,
		OverridePrices: pricesFromConfig(pc.Prices),
		FallbackPrices: DefaultPricesForProvider(provider),
		PreferFallback: provider == ProviderGemini,
	}
}

func (g *Gateway) registerAll() error {
	// 1. Anthropic
	anthCfg := g.cfg.Providers[ProviderAnthropic]
	var anthAdapter llm.Provider
	if strings.TrimSpace(anthCfg.Workspace) != "" {
		a, err := anthropic.NewForWorkspace(anthCfg.BaseURL, anthCfg.Workspace, g.resolveSecret(ProviderAnthropic))
		if err != nil {
			return fmt.Errorf("llmrouter: anthropic adapter: %w", err)
		}
		anthAdapter = a
	} else {
		anthAdapter = anthropic.New(anthCfg.BaseURL, g.resolveSecret(ProviderAnthropic))
	}
	if err := g.registry.Register(g.wrapMetered(ProviderAnthropic, anthAdapter)); err != nil {
		return err
	}

	// 2. AWS Bedrock
	bedCfg := g.cfg.Providers[ProviderBedrock]
	bedAdapter := bedrock.New(bedrock.Config{
		Region:   bedCfg.Region,
		Endpoint: bedCfg.Endpoint,
		Resolver: g.creds,
	}, g.resolveSecret(ProviderBedrock))
	if err := g.registry.Register(g.wrapMetered(ProviderBedrock, bedAdapter)); err != nil {
		return err
	}

	// 3. Google Gemini
	gemCfg := g.cfg.Providers[ProviderGemini]
	gemAdapter := gemini.New(gemCfg.BaseURL, g.resolveSecret(ProviderGemini))
	if err := g.registry.Register(g.wrapMetered(ProviderGemini, gemAdapter)); err != nil {
		return err
	}

	// 4. Local OpenAI-compatible server
	locCfg := g.cfg.Providers[ProviderLocal]
	supportsTools := true
	if locCfg.SupportsTools != nil {
		supportsTools = *locCfg.SupportsTools
	}
	supportsReasoning := false
	if locCfg.SupportsReasoning != nil {
		supportsReasoning = *locCfg.SupportsReasoning
	}
	locAdapter := local.New(local.Config{
		BaseURL:              locCfg.BaseURL,
		ContextWindow:        locCfg.ContextWindow,
		MaxOutputTokens:      locCfg.MaxOutputTokens,
		SupportsTools:        supportsTools,
		SupportsReasoning:    supportsReasoning,
		TrustDeclaredContext: locCfg.ContextWindow > 0,
		AssumeModelServed:    locCfg.AssumeModelServed || true,
	}, g.resolveSecret(ProviderLocal))
	if err := g.registry.Register(g.wrapMetered(ProviderLocal, locAdapter)); err != nil {
		return err
	}

	// 5. Generic OpenAI-compatible endpoint
	oaiCfg := g.cfg.Providers[ProviderOpenAICompat]
	oaiCtx := oaiCfg.ContextWindow
	if oaiCtx <= 0 {
		oaiCtx = defaultOpenAICompatContextWindow
	}
	oaiMaxOut := oaiCfg.MaxOutputTokens
	if oaiMaxOut <= 0 {
		oaiMaxOut = defaultOpenAICompatMaxOutputTokens
	}
	oaiTools := true
	if oaiCfg.SupportsTools != nil {
		oaiTools = *oaiCfg.SupportsTools
	}
	oaiImages := true
	if oaiCfg.SupportsImages != nil {
		oaiImages = *oaiCfg.SupportsImages
	}
	oaiReasoning := false
	if oaiCfg.SupportsReasoning != nil {
		oaiReasoning = *oaiCfg.SupportsReasoning
	}
	resolveOAI := g.resolveSecret(ProviderOpenAICompat)
	oaiBase := openaicompat.New(openaicompat.Options{
		Name:                ProviderOpenAICompat,
		BaseURL:             oaiCfg.BaseURL,
		DefaultBaseURL:      defaultOpenAICompatBaseURL,
		DefaultMaxTokens:    oaiMaxOut,
		SendReasoningEffort: oaiReasoning,
		Validate: func(req llm.Request) error {
			if strings.TrimSpace(req.Model) == "" {
				return errors.New("openaicompat: model is required")
			}
			return nil
		},
		Header: func() (http.Header, error) {
			secret, err := resolveOAI()
			if err != nil {
				return nil, err
			}
			key, err := secret.Reveal()
			if err != nil {
				return nil, err
			}
			h := http.Header{}
			h.Set("Authorization", "Bearer "+key)
			return h, nil
		},
	})
	oaiAdapter := &openAICompatProvider{
		Adapter:           oaiBase,
		contextWindow:     oaiCtx,
		maxOutputTokens:   oaiMaxOut,
		supportsTools:     oaiTools,
		supportsImages:    oaiImages,
		supportsReasoning: oaiReasoning,
	}
	if err := g.registry.Register(g.wrapMetered(ProviderOpenAICompat, oaiAdapter)); err != nil {
		return err
	}

	// 6. xAI
	xaiCfg := g.cfg.Providers[ProviderXAI]
	xaiAdapter := xai.New(xaiCfg.BaseURL, g.resolveSecret(ProviderXAI))
	if err := g.registry.Register(g.wrapMetered(ProviderXAI, xaiAdapter)); err != nil {
		return err
	}

	// 7. Fixture (replay)
	if len(g.defaultFixture) > 0 {
		fixtureName := g.defaultFixtureName
		if fixtureName == "" {
			fixtureName = "embedded:fixture"
		}
		rep, err := replay.Decode(g.defaultFixture, fixtureName)
		if err != nil {
			return fmt.Errorf("llmrouter: default fixture: %w", err)
		}
		if err := g.registry.Register(rep); err != nil {
			return err
		}
	}

	return nil
}

// Registry returns the underlying Manvi llm.Registry.
func (g *Gateway) Registry() *llm.Registry { return g.registry }

// Config returns the loaded gateway configuration.
func (g *Gateway) Config() Config { return g.cfg }

// ProviderNames lists all registered providers in registration order.
func (g *Gateway) ProviderNames() []string { return g.registry.Names() }

// SoftCapNanoUSD returns the configured or default campaign spend soft cap.
func (g *Gateway) SoftCapNanoUSD() int64 {
	if g.cfg.SoftCapNanoUSD > 0 {
		return g.cfg.SoftCapNanoUSD
	}
	return CampaignLedgerSoftCap
}

// ResolveRole resolves the effective provider, model, and capability for role
// ("discovery" or "assist") using explicit overrides, per-role config, global
// config defaults, and provider defaults. It validates the model capability
// against the registered adapter before returning.
func (g *Gateway) ResolveRole(role, providerOverride, modelOverride string) (ResolvedRole, error) {
	rc := g.cfg.Roles[role]
	rawProvider := strings.TrimSpace(providerOverride)
	if rawProvider == "" {
		rawProvider = strings.TrimSpace(rc.Provider)
	}
	if rawProvider == "" {
		rawProvider = strings.TrimSpace(g.cfg.DefaultProvider)
	}
	provider, err := NormalizeProvider(rawProvider)
	if err != nil {
		return ResolvedRole{}, err
	}

	model := strings.TrimSpace(modelOverride)
	if model == "" && (providerOverride == "" || strings.EqualFold(providerOverride, rc.Provider)) {
		model = strings.TrimSpace(rc.Model)
	}
	if model == "" {
		if pc, ok := g.cfg.Providers[provider]; ok && strings.TrimSpace(pc.DefaultModel) != "" {
			model = strings.TrimSpace(pc.DefaultModel)
		}
	}
	if model == "" && (providerOverride == "" || strings.EqualFold(providerOverride, g.cfg.DefaultProvider)) {
		model = strings.TrimSpace(g.cfg.DefaultModel)
	}
	if model == "" {
		model = DefaultModelForProvider(provider)
	}

	resolved := ResolvedRole{
		Role:           role,
		Provider:       provider,
		Model:          model,
		CredentialSlot: g.cfg.CredentialSlotFor(provider),
		PriceRevision:  PriceRevisionForProvider(g.cfg, provider),
		Live:           IsLive(provider),
	}

	// Validate capability against the registered provider when available.
	if p, ok := g.registry.Get(provider); ok {
		_, cap, err := g.registry.Resolve(provider, llm.Request{Model: model, MaxTokens: 1024})
		if err != nil {
			return ResolvedRole{}, err
		}
		if !cap.SupportsTools {
			return ResolvedRole{}, fmt.Errorf("llmrouter: provider %q model %q does not support tool calls", p.Name(), model)
		}
		resolved.Capability = cap
	} else if provider != ProviderFixture {
		return ResolvedRole{}, fmt.Errorf("llmrouter: provider %q is not registered", provider)
	}
	return resolved, nil
}

// ResolveFixturePath validates an explicit fixture file path.
func ResolveFixturePath(path string) (string, error) {
	if strings.TrimSpace(path) == "" {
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

// OpenProvider resolves the role and returns a ready-to-use llm.Provider.
// Live providers are wrapped in budget.Provider backed by ledger; fixture
// returns the replay provider unwrapped along with its fixture source label.
func (g *Gateway) OpenProvider(role, providerOverride, modelOverride, fixturePath string, ledger *budget.Ledger) (llm.Provider, ResolvedRole, string, error) {
	resolved, err := g.ResolveRole(role, providerOverride, modelOverride)
	if err != nil {
		return nil, ResolvedRole{}, "", err
	}
	if resolved.Provider == ProviderFixture {
		if strings.TrimSpace(fixturePath) != "" {
			abs, err := ResolveFixturePath(fixturePath)
			if err != nil {
				return nil, ResolvedRole{}, "", err
			}
			rep, err := replay.Load(abs)
			if err != nil {
				return nil, ResolvedRole{}, "", err
			}
			return rep, resolved, abs, nil
		}
		if len(g.defaultFixture) == 0 {
			return nil, ResolvedRole{}, "", errors.New("fixture path unavailable")
		}
		name := g.defaultFixtureName
		if name == "" {
			name = "embedded:fixture"
		}
		rep, err := replay.Decode(g.defaultFixture, name)
		if err != nil {
			return nil, ResolvedRole{}, "", err
		}
		return rep, resolved, name, nil
	}

	inner, ok := g.registry.Get(resolved.Provider)
	if !ok {
		return nil, ResolvedRole{}, "", fmt.Errorf("llmrouter: provider %q is not registered", resolved.Provider)
	}
	if ledger == nil {
		return inner, resolved, "", nil
	}
	return &budget.Provider{Inner: inner, Ledger: ledger}, resolved, "", nil
}

// CheckCredential verifies that the credential required by provider is available.
func (g *Gateway) CheckCredential(provider string) error {
	norm, err := NormalizeProvider(provider)
	if err != nil {
		return err
	}
	if !RequiresCredential(norm) {
		return nil
	}
	slot := g.cfg.CredentialSlotFor(norm)
	if _, err := g.creds.Resolve(slot); err != nil {
		if norm == ProviderGemini {
			return errors.New("Gemini credential unavailable; enter it locally in the workbench or set GEMINI_API_KEY for this process")
		}
		return fmt.Errorf("%s credential unavailable for slot %q: %w", norm, slot, err)
	}
	return nil
}

// ProviderCredentialStatus reports credential availability for every live
// provider slot.
func (g *Gateway) ProviderCredentialStatus() map[string]bool {
	status := make(map[string]bool, len(LiveProviders))
	for _, provider := range LiveProviders {
		if !RequiresCredential(provider) {
			// Local and Bedrock can run without an explicit API key override;
			// report true when either an override/env key is resolved or none is required.
			slot := g.cfg.CredentialSlotFor(provider)
			_, err := g.creds.Resolve(slot)
			status[provider] = err == nil || provider == ProviderLocal
			continue
		}
		slot := g.cfg.CredentialSlotFor(provider)
		_, err := g.creds.Resolve(slot)
		status[provider] = err == nil
	}
	return status
}
