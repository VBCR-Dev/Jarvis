package llmrouter

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const (
	ProviderAnthropic    = "anthropic"
	ProviderBedrock      = "bedrock"
	ProviderGemini       = "gemini"
	ProviderLocal        = "local"
	ProviderOpenAICompat = "openaicompat"
	ProviderXAI          = "xai"
	ProviderFixture      = "fixture"

	RoleDiscovery = "discovery"
	RoleAssist    = "assist"

	DefaultProvider = ProviderGemini
	DefaultModel    = "gemini-3.8-flash"

	// ProvidersConfigRelPath is the optional workspace provider configuration path.
	ProvidersConfigRelPath = ".local/providers.json"
)

// AllProviders lists every provider name supported by the gateway in
// deterministic order.
var AllProviders = []string{
	ProviderAnthropic,
	ProviderBedrock,
	ProviderGemini,
	ProviderLocal,
	ProviderOpenAICompat,
	ProviderXAI,
	ProviderFixture,
}

// LiveProviders lists the six non-replay Manvi adapters.
var LiveProviders = []string{
	ProviderAnthropic,
	ProviderBedrock,
	ProviderGemini,
	ProviderLocal,
	ProviderOpenAICompat,
	ProviderXAI,
}

// Config configures provider profiles, per-role defaults, and pricing tables.
// It is loaded from <root>/.local/providers.json when present.
type Config struct {
	DefaultProvider string                    `json:"default_provider,omitempty"`
	DefaultModel    string                    `json:"default_model,omitempty"`
	Roles           map[string]RoleConfig     `json:"roles,omitempty"`
	Providers       map[string]ProviderConfig `json:"providers,omitempty"`
	PriceRevision   string                    `json:"price_revision,omitempty"`
	SoftCapNanoUSD  int64                     `json:"soft_cap_nano_usd,omitempty"`
}

// RoleConfig assigns a provider and model to a Jarvis role ("discovery", "assist").
type RoleConfig struct {
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
}

// ProviderConfig holds optional adapter settings for one provider slot.
type ProviderConfig struct {
	BaseURL           string            `json:"base_url,omitempty"`
	Region            string            `json:"region,omitempty"`
	Endpoint          string            `json:"endpoint,omitempty"`
	Workspace         string            `json:"workspace,omitempty"`
	CredentialSlot    string            `json:"credential_slot,omitempty"`
	DefaultModel      string            `json:"default_model,omitempty"`
	ContextWindow     int               `json:"context_window,omitempty"`
	MaxOutputTokens   int               `json:"max_output_tokens,omitempty"`
	SupportsTools     *bool             `json:"supports_tools,omitempty"`
	SupportsImages    *bool             `json:"supports_images,omitempty"`
	SupportsReasoning *bool             `json:"supports_reasoning,omitempty"`
	AssumeModelServed bool              `json:"assume_model_served,omitempty"`
	Prices            *PriceRatesConfig `json:"prices,omitempty"`
	PriceRevision     string            `json:"price_revision,omitempty"`
}

// PriceRatesConfig overrides nano-USD per-token rates for a provider.
type PriceRatesConfig struct {
	Input      int64 `json:"input,omitempty"`
	Output     int64 `json:"output,omitempty"`
	CacheWrite int64 `json:"cache_write,omitempty"`
	CacheRead  int64 `json:"cache_read,omitempty"`
}

// ProvidersConfigPath returns the path to the optional workspace provider config.
func ProvidersConfigPath(root string) string {
	return filepath.Join(root, ".local", "providers.json")
}

// LoadConfig reads <root>/.local/providers.json if it exists. Missing files
// return a zero Config and nil error.
func LoadConfig(root string) (Config, error) {
	if strings.TrimSpace(root) == "" {
		return Config{}, nil
	}
	path := ProvidersConfigPath(root)
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Config{}, nil
		}
		return Config{}, fmt.Errorf("read provider config %s: %w", path, err)
	}
	var cfg Config
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("decode provider config %s: %w", path, err)
	}
	if cfg.DefaultProvider != "" {
		norm, err := NormalizeProvider(cfg.DefaultProvider)
		if err != nil {
			return Config{}, fmt.Errorf("provider config default_provider: %w", err)
		}
		cfg.DefaultProvider = norm
	}
	for role, rc := range cfg.Roles {
		if rc.Provider != "" {
			norm, err := NormalizeProvider(rc.Provider)
			if err != nil {
				return Config{}, fmt.Errorf("provider config role %q: %w", role, err)
			}
			rc.Provider = norm
			cfg.Roles[role] = rc
		}
	}
	for name := range cfg.Providers {
		if _, err := NormalizeProvider(name); err != nil {
			return Config{}, fmt.Errorf("provider config providers[%q]: %w", name, err)
		}
	}
	return cfg, nil
}

// NormalizeProvider validates and canonicalizes a provider name.
// Empty defaults to "gemini".
func NormalizeProvider(name string) (string, error) {
	n := strings.ToLower(strings.TrimSpace(name))
	if n == "" {
		return DefaultProvider, nil
	}
	if slices.Contains(AllProviders, n) {
		return n, nil
	}
	return "", fmt.Errorf("provider %q unsupported; must be one of %s", name, strings.Join(AllProviders, ", "))
}

// NormalizeCredentialProvider validates a credential slot name for jarvis.key.set.
// Empty defaults to "gemini". Fixture is rejected because it takes no credentials.
func NormalizeCredentialProvider(name string) (string, error) {
	n := strings.ToLower(strings.TrimSpace(name))
	if n == "" {
		return DefaultProvider, nil
	}
	if slices.Contains(LiveProviders, n) {
		return n, nil
	}
	return "", fmt.Errorf("credential provider %q unsupported; must be one of %s", name, strings.Join(LiveProviders, ", "))
}

// IsLive reports whether provider is a live (non-fixture) LLM provider.
func IsLive(provider string) bool {
	n := strings.ToLower(strings.TrimSpace(provider))
	return n != ProviderFixture && slices.Contains(LiveProviders, n)
}

// DefaultModelForProvider returns the default model ID for a provider.
func DefaultModelForProvider(provider string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "", ProviderGemini, ProviderFixture:
		return DefaultModel
	case ProviderAnthropic:
		return "claude-sonnet-5-5"
	case ProviderBedrock:
		return "anthropic.claude-3-7-sonnet-20250219-v1:0"
	case ProviderXAI:
		return "grok-4.6"
	case ProviderLocal:
		return "local-default"
	case ProviderOpenAICompat:
		return "gpt-4o"
	default:
		return DefaultModel
	}
}

// RequiresCredential reports whether a provider requires an explicit API key
// credential before starting a run. Local servers and Bedrock (which supports
// ambient AWS credentials/profiles) are optional at admission time.
func RequiresCredential(provider string) bool {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case ProviderFixture, ProviderLocal, ProviderBedrock:
		return false
	default:
		return true
	}
}

// CredentialSlotFor returns the credentials.Resolver slot name for a provider.
func (c Config) CredentialSlotFor(provider string) string {
	if pc, ok := c.Providers[provider]; ok && strings.TrimSpace(pc.CredentialSlot) != "" {
		return strings.TrimSpace(pc.CredentialSlot)
	}
	return provider
}
