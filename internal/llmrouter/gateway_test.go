package llmrouter

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

const minimalFixtureJSON = `{
  "provider": "fixture",
  "capabilities": [
    {
      "provider": "fixture",
      "model": "gemini-3.8-flash",
      "context_window": 200000,
      "max_output_tokens": 8192,
      "supports_tools": true,
      "supports_streaming": true
    }
  ],
  "turns": []
}`

func TestGatewayRegistersAllSixAdaptersAndFixture(t *testing.T) {
	gw, err := New(Options{
		Root:               t.TempDir(),
		DefaultFixture:     []byte(minimalFixtureJSON),
		DefaultFixtureName: "test:fixture",
	})
	if err != nil {
		t.Fatalf("New gateway: %v", err)
	}
	names := gw.ProviderNames()
	for _, want := range AllProviders {
		if !slices.Contains(names, want) {
			t.Fatalf("missing registered provider %q in %v", want, names)
		}
	}
}

func TestGatewayAllLiveProvidersAreMeterableAndAttemptGated(t *testing.T) {
	root := t.TempDir()
	ledger, err := OpenCampaignLedger(t.Context(), root, 0)
	if err != nil {
		t.Fatalf("OpenCampaignLedger: %v", err)
	}
	gw, err := New(Options{
		Root:               root,
		DefaultFixture:     []byte(minimalFixtureJSON),
		DefaultFixtureName: "test:fixture",
	})
	if err != nil {
		t.Fatalf("New gateway: %v", err)
	}

	for _, providerName := range LiveProviders {
		t.Run(providerName, func(t *testing.T) {
			raw, ok := gw.Registry().Get(providerName)
			if !ok {
				t.Fatalf("provider %q not in registry", providerName)
			}
			gated, ok := raw.(transport.AttemptGatedProvider)
			if !ok || !gated.AttemptGateSupported() {
				t.Fatalf("provider %q does not preserve AttemptGateSupported()", providerName)
			}
			pricer, ok := raw.(budget.Pricer)
			if !ok {
				t.Fatalf("provider %q does not implement budget.Pricer", providerName)
			}
			resolved, err := gw.ResolveRole(RoleDiscovery, providerName, "")
			if err != nil {
				t.Fatalf("ResolveRole(%s): %v", providerName, err)
			}
			prices, ok := pricer.PriceOf(resolved.Model)
			if !ok {
				t.Fatalf("PriceOf(%s, %s) returned false", providerName, resolved.Model)
			}
			if err := prices.Validate(); err != nil {
				t.Fatalf("PriceOf(%s, %s) invalid: %v", providerName, resolved.Model, err)
			}
			bp, _, _, err := gw.OpenProvider(RoleAssist, providerName, resolved.Model, "", ledger)
			if err != nil {
				t.Fatalf("OpenProvider(%s): %v", providerName, err)
			}
			budgeted, ok := bp.(*budget.Provider)
			if !ok {
				t.Fatalf("expected *budget.Provider for %s, got %T", providerName, bp)
			}
			est, err := budgeted.Estimate(llm.Request{Model: resolved.Model, MaxTokens: 1024})
			if err != nil || est <= 0 {
				t.Fatalf("budget Estimate(%s, %s) = %d, err=%v", providerName, resolved.Model, est, err)
			}
		})
	}
}

func TestGatewayLoadsWorkspaceProvidersJSONAndResolvesPerRole(t *testing.T) {
	root := t.TempDir()
	cfgDir := filepath.Join(root, ".local")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		DefaultProvider: ProviderGemini,
		DefaultModel:    "gemini-3.8-flash",
		Roles: map[string]RoleConfig{
			RoleDiscovery: {Provider: ProviderAnthropic, Model: "claude-sonnet-5-5"},
			RoleAssist:    {Provider: ProviderXAI, Model: "grok-4.6"},
		},
		Providers: map[string]ProviderConfig{
			ProviderOpenAICompat: {
				BaseURL:      "http://127.0.0.1:8080/v1",
				DefaultModel: "qwen-2.5-coder",
				Prices:       &PriceRatesConfig{Input: 100, Output: 400},
			},
		},
	}
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ProvidersConfigPath(root), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	gw, err := New(Options{Root: root})
	if err != nil {
		t.Fatalf("New gateway: %v", err)
	}

	disc, err := gw.ResolveRole(RoleDiscovery, "", "")
	if err != nil {
		t.Fatalf("ResolveRole(discovery): %v", err)
	}
	if disc.Provider != ProviderAnthropic || disc.Model != "claude-sonnet-5-5" {
		t.Fatalf("discovery = %+v", disc)
	}

	assist, err := gw.ResolveRole(RoleAssist, "", "")
	if err != nil {
		t.Fatalf("ResolveRole(assist): %v", err)
	}
	if assist.Provider != ProviderXAI || assist.Model != "grok-4.6" {
		t.Fatalf("assist = %+v", assist)
	}

	// Explicit override takes precedence over role config.
	override, err := gw.ResolveRole(RoleDiscovery, ProviderOpenAICompat, "")
	if err != nil {
		t.Fatalf("ResolveRole(override): %v", err)
	}
	if override.Provider != ProviderOpenAICompat || override.Model != "qwen-2.5-coder" {
		t.Fatalf("override = %+v", override)
	}

	// Invalid model for Anthropic is caught before starting a run.
	if _, err := gw.ResolveRole(RoleDiscovery, ProviderAnthropic, "nonexistent-model-xyz"); err == nil {
		t.Fatal("expected capability validation error for unknown Anthropic model")
	}
}

func TestCampaignLedgerPathBackwardCompatibility(t *testing.T) {
	// Fresh root uses .local/llm-campaign.json.
	fresh := t.TempDir()
	gotFresh := CampaignLedgerPath(fresh)
	wantFresh := filepath.Join(fresh, ".local", "llm-campaign.json")
	if gotFresh != wantFresh {
		t.Fatalf("fresh path = %q, want %q", gotFresh, wantFresh)
	}

	// Existing legacy .local/gemini-campaign.json is preserved when modern file is absent.
	legacyRoot := t.TempDir()
	legacyPath := filepath.Join(legacyRoot, ".local", "gemini-campaign.json")
	if err := os.MkdirAll(filepath.Dir(legacyPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyPath, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := CampaignLedgerPath(legacyRoot); got != legacyPath {
		t.Fatalf("legacy fallback path = %q, want %q", got, legacyPath)
	}
}

func TestGatewayCredentialChecks(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("XAI_API_KEY", "")
	t.Setenv("GROK_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("OPENAICOMPAT_API_KEY", "")

	creds := credentials.NewResolver()
	gw, err := New(Options{Root: t.TempDir(), Credentials: creds})
	if err != nil {
		t.Fatal(err)
	}
	if err := gw.CheckCredential(ProviderGemini); err == nil {
		t.Fatal("expected error for missing Gemini credential")
	}
	if err := gw.CheckCredential(ProviderFixture); err != nil {
		t.Fatalf("fixture must not require credentials: %v", err)
	}
	if err := gw.CheckCredential(ProviderLocal); err != nil {
		t.Fatalf("local must not require credentials: %v", err)
	}

	creds.Set(ProviderAnthropic, credentials.NewSecret("sk-ant-test-key-0123456789", "test"))
	if err := gw.CheckCredential(ProviderAnthropic); err != nil {
		t.Fatalf("anthropic check failed after Set: %v", err)
	}
	status := gw.ProviderCredentialStatus()
	if !status[ProviderAnthropic] || status[ProviderGemini] {
		t.Fatalf("unexpected credential status: %+v", status)
	}
}

func TestOpenCampaignLedgerStopsOnCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if ledger, err := OpenCampaignLedger(ctx, t.TempDir(), 0); err == nil || ledger != nil {
		t.Fatalf("expected cancelled error, got ledger=%v err=%v", ledger, err)
	}
}
