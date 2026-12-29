package app

import (
	_ "embed"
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
	DiscoveryProviderGemini  = "gemini"
	DiscoveryProviderFixture = "fixture"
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

func normalizeDiscoveryProvider(name string) (string, error) {
	p, _ := splitProviderModel(name, "")
	switch p {
	case "", DiscoveryProviderGemini:
		return DiscoveryProviderGemini, nil
	case ProviderAnthropic, ProviderBedrock, ProviderXAI, ProviderLocal, ProviderOpenAICompat, DiscoveryProviderFixture:
		return p, nil
	default:
		return "", fmt.Errorf("provider must be one of %s, %s, %s, %s, %s, %s, or %s",
			ProviderGemini, ProviderAnthropic, ProviderBedrock, ProviderXAI, ProviderLocal, ProviderOpenAICompat, DiscoveryProviderFixture)
	}
}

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

// resolveBoundCredential resolves the credential for provider while enforcing
// strict host-to-key binding: default vendor environment keys are never sent
// to an unrelated custom endpoint.
func resolveBoundCredential(resolver *credentials.Resolver, provider, endpoint, keyEnv string) func() (credentials.Secret, error) {
	return func() (credentials.Secret, error) {
		if keyEnv != "" {
			if raw := strings.TrimSpace(os.Getenv(keyEnv)); raw != "" {
				if strings.ContainsAny(raw, "\r\n") {
					return credentials.Secret{}, fmt.Errorf("credential in %s contains invalid line breaks", keyEnv)
				}
				return credentials.NewSecret(raw, keyEnv), nil
			}
			return credentials.Secret{}, fmt.Errorf("credential environment variable %s is not set", keyEnv)
		}
		if resolver == nil {
			return credentials.Secret{}, fmt.Errorf("%s credential unavailable", provider)
		}
		sec, err := resolver.Resolve(provider)
		if err != nil {
			return credentials.Secret{}, err
		}
		if !hostAllowsEnvKey(provider, endpoint, sec.Source()) {
			return credentials.Secret{}, fmt.Errorf("refusing to send %s credential from %s to non-canonical endpoint %q; set an explicit key via jarvis.key.set or key_env", provider, sec.Source(), endpoint)
		}
		return sec, nil
	}
}

// newManviLLMProvider builds any Manvi llm.Provider adapter with endpoint
// validation, strict host-to-key binding, and catalog-backed budget metering.
func newManviLLMProvider(cfg PlannerConfig, resolver *credentials.Resolver, ledger *budget.Ledger) (llm.Provider, string, error) {
	norm, err := cfg.normalizeAndValidate()
	if err != nil {
		return nil, "", err
	}
	prices, priceRevision, zeroCost := resolveModelPricing(norm.Provider, norm.Model, norm.InputUSDPerMTok, norm.OutputUSDPerMTok)
	credFn := resolveBoundCredential(resolver, norm.Provider, norm.Endpoint, norm.KeyEnv)

	var inner llm.Provider
	switch norm.Provider {
	case ProviderGemini:
		inner = gemini.New(norm.Endpoint, credFn)
	case ProviderAnthropic:
		inner = anthropic.New(norm.Endpoint, credFn)
	case ProviderBedrock:
		inner = bedrock.New(bedrock.Config{
			Region:   norm.Region,
			Endpoint: norm.Endpoint,
			Resolver: resolver,
		}, credFn)
	case ProviderXAI:
		inner = xai.New(norm.Endpoint, credFn)
	case ProviderLocal:
		inner = local.New(local.Config{
			BaseURL:           norm.Endpoint,
			SupportsTools:     true,
			AssumeModelServed: true,
		}, credFn)
	case ProviderOpenAICompat:
		inner = &openAICompatProvider{
			Adapter: openaicompat.New(openaicompat.Options{
				Name:             ProviderOpenAICompat,
				BaseURL:          norm.Endpoint,
				DefaultMaxTokens: 4096,
				Validate: func(req llm.Request) error {
					if strings.TrimSpace(req.Model) == "" {
						return errors.New("openaicompat: model is required")
					}
					return nil
				},
				Header: func() (http.Header, error) {
					h := http.Header{}
					sec, err := credFn()
					if err != nil {
						return nil, err
					}
					val, err := sec.Reveal()
					if err != nil {
						return nil, err
					}
					if val != "" {
						h.Set("Authorization", "Bearer "+val)
					}
					return h, nil
				},
			}),
			model: norm.Model,
		}
	default:
		return nil, "", fmt.Errorf("unsupported llm provider %q", norm.Provider)
	}

	if zeroCost || ledger == nil {
		return &pricedProvider{inner: inner, prices: prices, priceRevision: priceRevision}, priceRevision, nil
	}
	return &budget.Provider{
		Inner:  &pricedProvider{inner: inner, prices: prices, priceRevision: priceRevision},
		Ledger: ledger,
	}, priceRevision, nil
}

func newPlannerLLMProvider(cfg PlannerConfig, fixturePath string, resolver *credentials.Resolver, ledger *budget.Ledger) (llm.Provider, string, string, error) {
	kind, err := normalizeDiscoveryProvider(cfg.Provider)
	if err != nil {
		return nil, "", "", err
	}
	if kind == DiscoveryProviderFixture {
		if fixturePath == "" {
			inner, err := replay.Decode(defaultDiscoveryFixture, defaultDiscoveryFixtureName)
			if err != nil {
				return nil, "", "", err
			}
			// Replay fixtures are not AttemptGated; budget wrapping belongs only to live HTTP.
			return inner, defaultDiscoveryFixtureName, fixturePriceRevision, nil
		}
		path, err := resolveDiscoveryFixture(fixturePath)
		if err != nil {
			return nil, "", "", err
		}
		inner, err := replay.Load(path)
		if err != nil {
			return nil, "", "", err
		}
		return inner, path, fixturePriceRevision, nil
	}
	cfg.Provider = kind
	p, priceRev, err := newManviLLMProvider(cfg, resolver, ledger)
	if err != nil {
		return nil, "", "", err
	}
	return p, "", priceRev, nil
}

func newDiscoveryLLMProvider(provider, fixturePath string, resolveGemini func() (credentials.Secret, error), ledger *budget.Ledger) (llm.Provider, string, error) {
	kind, err := normalizeDiscoveryProvider(provider)
	if err != nil {
		return nil, "", err
	}
	switch kind {
	case DiscoveryProviderFixture:
		if fixturePath == "" {
			inner, err := replay.Decode(defaultDiscoveryFixture, defaultDiscoveryFixtureName)
			if err != nil {
				return nil, "", err
			}
			// Replay fixtures are not AttemptGated; budget wrapping belongs only to live Gemini HTTP.
			return inner, defaultDiscoveryFixtureName, nil
		}
		path, err := resolveDiscoveryFixture(fixturePath)
		if err != nil {
			return nil, "", err
		}
		inner, err := replay.Load(path)
		if err != nil {
			return nil, "", err
		}
		return inner, path, nil
	default:
		return &budget.Provider{Inner: &campaignGemini{Adapter: gemini.New("", resolveGemini)}, Ledger: ledger}, "", nil
	}
}

type openAICompatProvider struct {
	*openaicompat.Adapter
	model string
}

func (p *openAICompatProvider) Capability(model string) (llm.Capability, bool) {
	if strings.TrimSpace(model) == "" {
		return llm.Capability{}, false
	}
	if p.model != "" && model != p.model {
		return llm.Capability{}, false
	}
	return llm.Capability{
		Provider:          ProviderOpenAICompat,
		Model:             model,
		ContextWindow:     128_000,
		MaxOutputTokens:   4096,
		SupportsTools:     true,
		SupportsStreaming: true,
		SupportsImages:    true,
	}, true
}
