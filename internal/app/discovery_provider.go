package app

import (
	_ "embed"

	"github.com/bharathvbcr/Jarvis/internal/llmrouter"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/gemini"
)

const (
	DiscoveryProviderAnthropic    = llmrouter.ProviderAnthropic
	DiscoveryProviderBedrock      = llmrouter.ProviderBedrock
	DiscoveryProviderGemini       = llmrouter.ProviderGemini
	DiscoveryProviderLocal        = llmrouter.ProviderLocal
	DiscoveryProviderOpenAICompat = llmrouter.ProviderOpenAICompat
	DiscoveryProviderXAI          = llmrouter.ProviderXAI
	DiscoveryProviderFixture      = llmrouter.ProviderFixture
	DiscoveryEvidenceLive         = "live"
	DiscoveryEvidenceNotLive      = "not live"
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
	return llmrouter.NormalizeProvider(name)
}

func discoveryEvidenceClass(provider string) string {
	if provider == DiscoveryProviderFixture {
		return DiscoveryEvidenceNotLive
	}
	return DiscoveryEvidenceLive
}

func discoveryLive(provider string) bool {
	return llmrouter.IsLive(provider)
}

// resolveDiscoveryFixture validates an explicitly supplied fixture path. An
// empty path means the embedded transcript, which needs no resolution.
func resolveDiscoveryFixture(path string) (string, error) {
	return llmrouter.ResolveFixturePath(path)
}

func (a *App) llmGateway() (*llmrouter.Gateway, error) {
	return llmrouter.New(llmrouter.Options{
		Root:               a.cfg.Root,
		Credentials:        a.credentials,
		DefaultFixture:     defaultDiscoveryFixture,
		DefaultFixtureName: defaultDiscoveryFixtureName,
	})
}

func newDiscoveryLLMProvider(provider, fixturePath string, resolveGemini func() (credentials.Secret, error), ledger *budget.Ledger) (llm.Provider, string, error) {
	kind, err := normalizeDiscoveryProvider(provider)
	if err != nil {
		return nil, "", err
	}
	if kind == DiscoveryProviderGemini && resolveGemini != nil {
		return &budget.Provider{Inner: &campaignGemini{Adapter: gemini.New("", resolveGemini)}, Ledger: ledger}, "", nil
	}
	gw, err := llmrouter.New(llmrouter.Options{
		DefaultFixture:     defaultDiscoveryFixture,
		DefaultFixtureName: defaultDiscoveryFixtureName,
	})
	if err != nil {
		return nil, "", err
	}
	p, _, source, err := gw.OpenProvider(llmrouter.RoleDiscovery, kind, "", fixturePath, ledger)
	return p, source, err
}
