package app

import (
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/bharathvbcr/Jarvis/internal/llmadapter"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
)

const (
	DiscoveryProviderGemini           = llmadapter.VendorGemini
	DiscoveryProviderOpenAI           = llmadapter.VendorOpenAI
	DiscoveryProviderAnthropic        = llmadapter.VendorAnthropic
	DiscoveryProviderOpenRouter       = llmadapter.VendorOpenRouter
	DiscoveryProviderOllama           = llmadapter.VendorOllama
	DiscoveryProviderLMStudio         = llmadapter.VendorLMStudio
	DiscoveryProviderVLLM             = llmadapter.VendorVLLM
	DiscoveryProviderOpenAICompatible = llmadapter.VendorOpenAICompatible
	DiscoveryProviderFixture          = llmadapter.VendorFixture
	DiscoveryEvidenceLive             = "live"
	DiscoveryEvidenceNotLive          = "not live"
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
	return llmadapter.NormalizeVendor(name)
}

func discoveryEvidenceClass(provider string) string {
	vendor, err := llmadapter.NormalizeVendor(provider)
	if err == nil && vendor == DiscoveryProviderFixture {
		return DiscoveryEvidenceNotLive
	}
	return DiscoveryEvidenceLive
}

func discoveryLive(provider string) bool {
	vendor, err := llmadapter.NormalizeVendor(provider)
	return err == nil && vendor != DiscoveryProviderFixture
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

func newDiscoveryLLMProvider(provider, fixturePath string, resolveKey func() (credentials.Secret, error), ledger *budget.Ledger) (llm.Provider, string, error) {
	spec, err := llmadapter.ParseModelSpec(provider, "", "")
	if err != nil {
		return nil, "", err
	}
	var resolve func(string) (credentials.Secret, error)
	if resolveKey != nil {
		resolve = func(string) (credentials.Secret, error) { return resolveKey() }
	}
	return newDiscoveryLLMProviderForSpec(spec, fixturePath, resolve, nil, ledger)
}

func newDiscoveryLLMProviderForSpec(spec llmadapter.ModelSpec, fixturePath string, resolve func(string) (credentials.Secret, error), scrub func(string) string, ledger *budget.Ledger) (llm.Provider, string, error) {
	if _, err := llmadapter.NormalizeVendor(spec.Vendor); err != nil {
		return nil, "", err
	}
	if spec.Vendor == DiscoveryProviderFixture {
		if fixturePath == "" {
			inner, err := replay.Decode(defaultDiscoveryFixture, defaultDiscoveryFixtureName)
			if err != nil {
				return nil, "", err
			}
			// Replay fixtures are not AttemptGated; budget wrapping belongs only to live cloud HTTP.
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
	}
	inner, err := llmadapter.NewRegistry().Build(spec, llmadapter.BuildOptions{
		Resolve: resolve,
		Scrub:   scrub,
	})
	if err != nil {
		return nil, "", err
	}
	return wrapProviderWithBudget(spec, inner, ledger), "", nil
}
