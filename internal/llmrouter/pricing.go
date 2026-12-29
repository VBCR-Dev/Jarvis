package llmrouter

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

// DefaultPriceRevision names the conservative Gemini standard rate table for
// backward compatibility with existing campaign reports and discovery records.
const DefaultPriceRevision = "google-standard-2027-conservative-2026-09-09"

// MultiProviderPriceRevision names the multi-provider conservative rate table
// used when non-Gemini providers are metered.
const MultiProviderPriceRevision = "jarvis-multiprovider-conservative-2026-12-29"

// CampaignLedgerSoftCap is the default campaign spend soft cap in nano-USD ($25).
const CampaignLedgerSoftCap int64 = 25_000_000_000

// GeminiCampaignPrices are the conservative Gemini standard rates in nano-USD
// per token. Cached input is charged at the full input rate so a charge can
// only be over-stated.
var GeminiCampaignPrices = budget.Prices{Rates: budget.Rates{
	Input:      1500,
	Output:     7500,
	CacheWrite: 1500,
	CacheRead:  1500,
}}

var providerDefaultPrices = map[string]budget.Prices{
	ProviderGemini: GeminiCampaignPrices,
	ProviderAnthropic: {Rates: budget.Rates{
		Input:      3000,
		Output:     15000,
		CacheWrite: 3750,
		CacheRead:  300,
	}},
	ProviderBedrock: {Rates: budget.Rates{
		Input:      3000,
		Output:     15000,
		CacheWrite: 3750,
		CacheRead:  300,
	}},
	ProviderXAI: {Rates: budget.Rates{
		Input:      3000,
		Output:     15000,
		CacheWrite: 3000,
		CacheRead:  750,
	}},
	ProviderOpenAICompat: {Rates: budget.Rates{
		Input:      2500,
		Output:     10000,
		CacheWrite: 2500,
		CacheRead:  1250,
	}},
	// Local inference has no external vendor bill; Manvi's budget.Rates.Validate
	// requires strictly positive rates, so use 1 nano-USD/token nominal metering.
	ProviderLocal: {Rates: budget.Rates{
		Input:      1,
		Output:     1,
		CacheWrite: 1,
		CacheRead:  1,
	}},
}

// DefaultPricesForProvider returns the conservative fallback price table for
// provider. All returned rates are strictly positive and pass Prices.Validate().
func DefaultPricesForProvider(provider string) budget.Prices {
	if p, ok := providerDefaultPrices[strings.ToLower(strings.TrimSpace(provider))]; ok {
		return p
	}
	return GeminiCampaignPrices
}

// PriceRevisionForProvider returns the active price revision label for provider.
func PriceRevisionForProvider(cfg Config, provider string) string {
	p := strings.ToLower(strings.TrimSpace(provider))
	if pc, ok := cfg.Providers[p]; ok && strings.TrimSpace(pc.PriceRevision) != "" {
		return strings.TrimSpace(pc.PriceRevision)
	}
	if strings.TrimSpace(cfg.PriceRevision) != "" {
		return strings.TrimSpace(cfg.PriceRevision)
	}
	if p == "" || p == ProviderGemini || p == ProviderFixture {
		return DefaultPriceRevision
	}
	return MultiProviderPriceRevision
}

// CampaignLedgerPath returns the campaign ledger path under root.
// It uses .local/llm-campaign.json for new workspaces, while preserving
// backward compatibility with an existing .local/gemini-campaign.json when
// .local/llm-campaign.json does not yet exist.
func CampaignLedgerPath(root string) string {
	modern := filepath.Join(root, ".local", "llm-campaign.json")
	if _, err := os.Stat(modern); err == nil {
		return modern
	}
	legacy := filepath.Join(root, ".local", "gemini-campaign.json")
	if _, err := os.Stat(legacy); err == nil {
		return legacy
	}
	return modern
}

// OpenCampaignLedger opens the shared campaign budget ledger under root,
// waiting for its file lock no longer than ctx allows.
func OpenCampaignLedger(ctx context.Context, root string, softCap int64) (*budget.Ledger, error) {
	if softCap <= 0 {
		softCap = CampaignLedgerSoftCap
	}
	return budget.Open(ctx, CampaignLedgerPath(root), softCap)
}

// MeteredProvider wraps any llm.Provider with a budget.Pricer rate table while
// preserving transport.AttemptGatedProvider and optional budget hooks.
type MeteredProvider struct {
	Inner          llm.Provider
	OverridePrices *budget.Prices
	FallbackPrices budget.Prices
	PreferFallback bool
}

var (
	_ llm.Provider                   = (*MeteredProvider)(nil)
	_ budget.Pricer                  = (*MeteredProvider)(nil)
	_ transport.AttemptGatedProvider = (*MeteredProvider)(nil)
	_ budget.MaxTokensReporter       = (*MeteredProvider)(nil)
	_ budget.UnbilledRejector        = (*MeteredProvider)(nil)
	_ budget.SearchBounder           = (*MeteredProvider)(nil)
)

// Name delegates to the wrapped provider.
func (m *MeteredProvider) Name() string { return m.Inner.Name() }

// Capability delegates to the wrapped provider.
func (m *MeteredProvider) Capability(model string) (llm.Capability, bool) {
	return m.Inner.Capability(model)
}

// Stream delegates to the wrapped provider.
func (m *MeteredProvider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	return m.Inner.Stream(ctx, req)
}

// AttemptGateSupported preserves the underlying adapter's admission gate declaration.
func (m *MeteredProvider) AttemptGateSupported() bool {
	if gated, ok := m.Inner.(transport.AttemptGatedProvider); ok {
		return gated.AttemptGateSupported()
	}
	return false
}

// AppliedMaxTokens delegates when the underlying provider reports its applied cap.
func (m *MeteredProvider) AppliedMaxTokens(req llm.Request) int {
	if reporter, ok := m.Inner.(budget.MaxTokensReporter); ok {
		return reporter.AppliedMaxTokens(req)
	}
	if req.MaxTokens > 0 {
		return req.MaxTokens
	}
	if cap, ok := m.Inner.Capability(req.Model); ok && cap.MaxOutputTokens > 0 {
		return cap.MaxOutputTokens
	}
	return 0
}

// RejectionUnbilled delegates when the underlying provider classifies unbilled rejections.
func (m *MeteredProvider) RejectionUnbilled(status int) bool {
	if rejector, ok := m.Inner.(budget.UnbilledRejector); ok {
		return rejector.RejectionUnbilled(status)
	}
	return false
}

// MaxSearches delegates when the underlying provider bounds web search requests.
func (m *MeteredProvider) MaxSearches(req llm.Request) int {
	if bounder, ok := m.Inner.(budget.SearchBounder); ok {
		return bounder.MaxSearches(req)
	}
	return 0
}

// PriceOf answers budget.Pricer using configured overrides, the underlying
// adapter's price catalogue (when available), or the conservative fallback table.
func (m *MeteredProvider) PriceOf(model string) (budget.Prices, bool) {
	if m.OverridePrices != nil {
		return *m.OverridePrices, true
	}
	if !m.PreferFallback {
		if pricer, ok := m.Inner.(budget.Pricer); ok {
			if p, found := pricer.PriceOf(model); found {
				return p, true
			}
		}
	}
	if err := m.FallbackPrices.Validate(); err == nil {
		return m.FallbackPrices, true
	}
	return GeminiCampaignPrices, true
}

func pricesFromConfig(cfg *PriceRatesConfig) *budget.Prices {
	if cfg == nil {
		return nil
	}
	in := cfg.Input
	out := cfg.Output
	cw := cfg.CacheWrite
	cr := cfg.CacheRead
	if cw <= 0 {
		cw = in
	}
	if cr <= 0 {
		cr = in
	}
	p := budget.Prices{Rates: budget.Rates{
		Input:      in,
		Output:     out,
		CacheWrite: cw,
		CacheRead:  cr,
	}}
	if err := p.Validate(); err != nil {
		return nil
	}
	return &p
}
