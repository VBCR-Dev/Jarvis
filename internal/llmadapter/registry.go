package llmadapter

import (
	"fmt"
	"net/http"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// BuildOptions supplies runtime dependencies when constructing a provider
// from the Registry.
type BuildOptions struct {
	// Resolve returns the credential for the given credential vendor key
	// (e.g. "gemini", "openai", "anthropic", "openrouter", "openai-compatible").
	Resolve func(vendor string) (credentials.Secret, error)
	// Scrub redacts configured API keys from errors.
	Scrub func(string) string
	// HTTPClient optionally overrides the net/http.Client (primarily for tests).
	HTTPClient *http.Client
}

// Registry constructs native Go llm.Provider adapters for supported vendors.
type Registry struct{}

// NewRegistry returns the unified multi-vendor provider registry.
func NewRegistry() *Registry { return &Registry{} }

// Build constructs an llm.Provider for the given ModelSpec.
func (r *Registry) Build(spec ModelSpec, opts BuildOptions) (llm.Provider, error) {
	info, ok := LookupVendor(spec.Vendor)
	if !ok {
		return nil, fmt.Errorf("unsupported vendor %q", spec.Vendor)
	}
	if !info.Live {
		return nil, fmt.Errorf("vendor %q is not a live HTTP provider", spec.Vendor)
	}
	resolveKey := func() (credentials.Secret, error) {
		if opts.Resolve == nil {
			if info.Keyless {
				return credentials.Secret{}, nil
			}
			return credentials.Secret{}, fmt.Errorf("no credential resolver configured for %s", info.Name)
		}
		return opts.Resolve(info.CredentialKey)
	}

	switch info.Name {
	case VendorGemini:
		return NewGeminiAdapter(spec.BaseURL, resolveKey, opts.Scrub), nil
	case VendorAnthropic:
		return NewAnthropicAdapter(AnthropicOptions{
			BaseURL:    spec.BaseURL,
			Resolve:    resolveKey,
			HTTPClient: opts.HTTPClient,
			Scrub:      opts.Scrub,
		}), nil
	case VendorOpenAI, VendorOpenRouter, VendorOllama, VendorLMStudio, VendorVLLM, VendorOpenAICompatible:
		return NewOpenAICompatAdapter(OpenAICompatOptions{
			Vendor:     info.Name,
			BaseURL:    spec.BaseURL,
			Resolve:    resolveKey,
			Keyless:    info.Keyless,
			Local:      spec.IsLocal(),
			HTTPClient: opts.HTTPClient,
			Scrub:      opts.Scrub,
		}), nil
	default:
		return nil, fmt.Errorf("no adapter registered for vendor %q", info.Name)
	}
}
