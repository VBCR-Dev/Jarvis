package llmadapter

import (
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
)

const (
	VendorGemini           = "gemini"
	VendorOpenAI           = "openai"
	VendorAnthropic        = "anthropic"
	VendorOpenRouter       = "openrouter"
	VendorOllama           = "ollama"
	VendorLMStudio         = "lmstudio"
	VendorVLLM             = "vllm"
	VendorOpenAICompatible = "openai-compatible"
	VendorFixture          = "fixture"

	DefaultGeminiModel     = "gemini-3.8-flash"
	DefaultOpenAIModel     = "gpt-4.1"
	DefaultAnthropicModel  = "claude-sonnet-4-5"
	DefaultOpenRouterModel = "google/gemini-3.8-flash"
)

// VendorInfo describes a supported model vendor in the registry.
type VendorInfo struct {
	Name           string
	CredentialKey  string
	EnvVars        []string
	BaseURLEnvVars []string
	DefaultModel   string
	DefaultBaseURL string
	Keyless        bool
	Local          bool
	Billable       bool
	Live           bool
}

var vendorRegistry = map[string]VendorInfo{
	VendorGemini: {
		Name:           VendorGemini,
		CredentialKey:  VendorGemini,
		EnvVars:        []string{"GEMINI_API_KEY", "GOOGLE_API_KEY"},
		BaseURLEnvVars: []string{"GEMINI_BASE_URL"},
		DefaultModel:   DefaultGeminiModel,
		DefaultBaseURL: "https://generativelanguage.googleapis.com",
		Keyless:        false,
		Local:          false,
		Billable:       true,
		Live:           true,
	},
	VendorOpenAI: {
		Name:           VendorOpenAI,
		CredentialKey:  VendorOpenAI,
		EnvVars:        []string{"OPENAI_API_KEY"},
		BaseURLEnvVars: []string{"OPENAI_BASE_URL"},
		DefaultModel:   DefaultOpenAIModel,
		DefaultBaseURL: "https://api.openai.com/v1",
		Keyless:        false,
		Local:          false,
		Billable:       true,
		Live:           true,
	},
	VendorAnthropic: {
		Name:           VendorAnthropic,
		CredentialKey:  VendorAnthropic,
		EnvVars:        []string{"ANTHROPIC_API_KEY"},
		BaseURLEnvVars: []string{"ANTHROPIC_BASE_URL"},
		DefaultModel:   DefaultAnthropicModel,
		DefaultBaseURL: "https://api.anthropic.com",
		Keyless:        false,
		Local:          false,
		Billable:       true,
		Live:           true,
	},
	VendorOpenRouter: {
		Name:           VendorOpenRouter,
		CredentialKey:  VendorOpenRouter,
		EnvVars:        []string{"OPENROUTER_API_KEY"},
		BaseURLEnvVars: []string{"OPENROUTER_BASE_URL"},
		DefaultModel:   DefaultOpenRouterModel,
		DefaultBaseURL: "https://openrouter.ai/api/v1",
		Keyless:        false,
		Local:          false,
		Billable:       true,
		Live:           true,
	},
	VendorOllama: {
		Name:           VendorOllama,
		CredentialKey:  VendorOpenAICompatible,
		EnvVars:        []string{"OPENAI_COMPATIBLE_API_KEY", "LOCAL_API_KEY"},
		BaseURLEnvVars: []string{"OLLAMA_BASE_URL", "OLLAMA_HOST"},
		DefaultModel:   "qwen2.5-vl:7b",
		DefaultBaseURL: "http://127.0.0.1:11434/v1",
		Keyless:        true,
		Local:          true,
		Billable:       false,
		Live:           true,
	},
	VendorLMStudio: {
		Name:           VendorLMStudio,
		CredentialKey:  VendorOpenAICompatible,
		EnvVars:        []string{"OPENAI_COMPATIBLE_API_KEY", "LOCAL_API_KEY"},
		BaseURLEnvVars: []string{"LMSTUDIO_BASE_URL"},
		DefaultModel:   "local-model",
		DefaultBaseURL: "http://127.0.0.1:1234/v1",
		Keyless:        true,
		Local:          true,
		Billable:       false,
		Live:           true,
	},
	VendorVLLM: {
		Name:           VendorVLLM,
		CredentialKey:  VendorOpenAICompatible,
		EnvVars:        []string{"OPENAI_COMPATIBLE_API_KEY", "LOCAL_API_KEY"},
		BaseURLEnvVars: []string{"VLLM_BASE_URL"},
		DefaultModel:   "local-model",
		DefaultBaseURL: "http://127.0.0.1:8000/v1",
		Keyless:        true,
		Local:          true,
		Billable:       false,
		Live:           true,
	},
	VendorOpenAICompatible: {
		Name:           VendorOpenAICompatible,
		CredentialKey:  VendorOpenAICompatible,
		EnvVars:        []string{"OPENAI_COMPATIBLE_API_KEY", "LOCAL_API_KEY"},
		BaseURLEnvVars: []string{"OPENAI_COMPATIBLE_BASE_URL", "OPENAI_BASE_URL"},
		DefaultModel:   "local-model",
		DefaultBaseURL: "http://127.0.0.1:8000/v1",
		Keyless:        true,
		Local:          false,
		Billable:       false,
		Live:           true,
	},
	VendorFixture: {
		Name:         VendorFixture,
		DefaultModel: DefaultGeminiModel,
		Keyless:      true,
		Local:        true,
		Billable:     false,
		Live:         false,
	},
}

// SupportedVendors returns all valid provider names in deterministic order.
func SupportedVendors() []string {
	return []string{
		VendorGemini,
		VendorOpenAI,
		VendorAnthropic,
		VendorOpenRouter,
		VendorOllama,
		VendorLMStudio,
		VendorVLLM,
		VendorOpenAICompatible,
		VendorFixture,
	}
}

// CredentialVendors returns the canonical vendor names accepted for credential storage.
func CredentialVendors() []string {
	return []string{
		VendorGemini,
		VendorOpenAI,
		VendorAnthropic,
		VendorOpenRouter,
		VendorOpenAICompatible,
	}
}

// LookupVendor returns the VendorInfo for a canonical vendor name.
func LookupVendor(vendor string) (VendorInfo, bool) {
	info, ok := vendorRegistry[strings.ToLower(strings.TrimSpace(vendor))]
	return info, ok
}

// ModelSpec is a resolved vendor, model, and optional base URL target.
type ModelSpec struct {
	Vendor  string `json:"vendor"`
	Model   string `json:"model"`
	BaseURL string `json:"base_url,omitempty"`
}

// String formats ModelSpec as "vendor:model" (or "fixture" for fixture).
func (s ModelSpec) String() string {
	if s.Vendor == VendorFixture {
		return VendorFixture
	}
	if s.Model == "" {
		return s.Vendor
	}
	return s.Vendor + ":" + s.Model
}

// IsLive reports whether this spec invokes a live model endpoint.
func (s ModelSpec) IsLive() bool {
	info, ok := LookupVendor(s.Vendor)
	return ok && info.Live
}

// IsKeyless reports whether this spec may run without an API key.
func (s ModelSpec) IsKeyless() bool {
	info, ok := LookupVendor(s.Vendor)
	return ok && info.Keyless
}

// IsLocal reports whether this spec targets a local or loopback model server.
func (s ModelSpec) IsLocal() bool {
	info, ok := LookupVendor(s.Vendor)
	if !ok {
		return false
	}
	if s.BaseURL != "" && IsLoopbackURL(s.BaseURL) {
		return true
	}
	if info.Local && s.BaseURL == "" {
		return true
	}
	if info.DefaultBaseURL != "" && s.BaseURL == "" && IsLoopbackURL(info.DefaultBaseURL) {
		return true
	}
	return false
}

// IsBillable reports whether requests to this spec incur cloud spend.
func (s ModelSpec) IsBillable() bool {
	if !s.IsLive() || s.IsLocal() {
		return false
	}
	info, ok := LookupVendor(s.Vendor)
	if !ok {
		return false
	}
	if info.Billable {
		return true
	}
	// A non-loopback openai-compatible server may be a hosted remote gateway.
	return s.Vendor == VendorOpenAICompatible && s.BaseURL != "" && !IsLoopbackURL(s.BaseURL)
}

// CredentialKey returns the credentials.Resolver key for this spec's vendor.
func (s ModelSpec) CredentialKey() string {
	info, ok := LookupVendor(s.Vendor)
	if !ok {
		return ""
	}
	return info.CredentialKey
}

// NormalizeVendor validates a provider name or "vendor:model" specification and
// returns its canonical vendor name. Empty input defaults to "gemini".
func NormalizeVendor(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return VendorGemini, nil
	}
	vendorPart, _, _ := strings.Cut(trimmed, ":")
	vendor := strings.ToLower(strings.TrimSpace(vendorPart))
	if _, ok := vendorRegistry[vendor]; !ok {
		return "", fmt.Errorf("provider must be one of %s", strings.Join(SupportedVendors(), ", "))
	}
	return vendor, nil
}

// ParseModelSpec resolves a provider string (either "vendor" or "vendor:model"),
// optional model override, and optional base URL override into a canonical ModelSpec.
func ParseModelSpec(providerSpec, modelOverride, baseURLOverride string) (ModelSpec, error) {
	trimmed := strings.TrimSpace(providerSpec)
	var vendorPart, specModel string
	if trimmed == "" {
		vendorPart = VendorGemini
	} else {
		var hasColon bool
		vendorPart, specModel, hasColon = strings.Cut(trimmed, ":")
		vendorPart = strings.ToLower(strings.TrimSpace(vendorPart))
		specModel = strings.TrimSpace(specModel)
		if hasColon && specModel == "" && strings.TrimSpace(modelOverride) == "" {
			return ModelSpec{}, fmt.Errorf("model name is required after %q:", vendorPart)
		}
	}

	info, ok := vendorRegistry[vendorPart]
	if !ok {
		return ModelSpec{}, fmt.Errorf("provider must be one of %s", strings.Join(SupportedVendors(), ", "))
	}

	model := strings.TrimSpace(modelOverride)
	if model == "" {
		model = specModel
	}
	if model == "" {
		model = info.DefaultModel
	}

	baseURL := strings.TrimSpace(baseURLOverride)
	if baseURL == "" && info.Live {
		for _, envName := range info.BaseURLEnvVars {
			if val := strings.TrimSpace(os.Getenv(envName)); val != "" {
				baseURL = normalizeEnvBaseURL(info.Name, envName, val)
				break
			}
		}
	}
	if baseURL == "" && info.Live {
		baseURL = info.DefaultBaseURL
	}
	baseURL = strings.TrimRight(baseURL, "/")

	return ModelSpec{
		Vendor:  info.Name,
		Model:   model,
		BaseURL: baseURL,
	}, nil
}

func normalizeEnvBaseURL(vendor, envName, val string) string {
	val = strings.TrimRight(strings.TrimSpace(val), "/")
	if val == "" {
		return ""
	}
	if !strings.Contains(val, "://") {
		val = "http://" + val
	}
	if vendor == VendorOllama && envName == "OLLAMA_HOST" && !strings.HasSuffix(val, "/v1") {
		val += "/v1"
	}
	return val
}

// ValidateCredentialVendor validates a vendor name for credential storage.
// Empty defaults to "gemini" for backward compatibility. Local aliases
// ("ollama", "lmstudio", "vllm") map to "openai-compatible".
func ValidateCredentialVendor(raw string) (string, error) {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	if trimmed == "" {
		return VendorGemini, nil
	}
	switch trimmed {
	case VendorOllama, VendorLMStudio, VendorVLLM:
		return VendorOpenAICompatible, nil
	}
	if slices.Contains(CredentialVendors(), trimmed) {
		return trimmed, nil
	}
	return "", fmt.Errorf("credential vendor must be one of %s", strings.Join(CredentialVendors(), ", "))
}

// RegisterCredentialRequirements registers Jarvis's multi-vendor credential
// requirements on a Manvi credentials.Resolver.
func RegisterCredentialRequirements(r *credentials.Resolver) {
	if r == nil {
		return
	}
	r.Require(credentials.Requirement{
		Provider: VendorOpenAI,
		EnvVars:  []string{"OPENAI_API_KEY"},
		Doc:      "https://platform.openai.com/api-keys",
	})
	r.Require(credentials.Requirement{
		Provider: VendorOpenRouter,
		EnvVars:  []string{"OPENROUTER_API_KEY"},
		Doc:      "https://openrouter.ai/keys",
	})
	r.Require(credentials.Requirement{
		Provider: VendorOpenAICompatible,
		EnvVars:  []string{"OPENAI_COMPATIBLE_API_KEY", "LOCAL_API_KEY"},
		Doc:      "optional bearer token for OpenAI-compatible or local model servers",
		Optional: true,
	})
}
