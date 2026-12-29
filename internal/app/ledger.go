package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/bharathvbcr/Jarvis/internal/llmadapter"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/gemini"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

// campaignPriceRevision names the rate table below in the discovery record.
const campaignPriceRevision = "google-standard-2027-conservative-2026-09-09"

// campaignLedgerPrices are the conservative Gemini standard rates used for
// assisted recovery and discovery campaign accounting, in nano-USD per token.
// Cached input is charged at the full input rate and reasoning is added on top
// of output, so a charge can only be over-stated.
var campaignLedgerPrices = budget.Prices{Rates: budget.Rates{
	Input:      1500,
	Output:     7500,
	CacheWrite: 1500,
	CacheRead:  1500,
}}

const campaignLedgerSoftCap = 25_000_000_000

// campaignGemini is the Gemini adapter with the campaign's price table. Manvi's
// budget.Provider takes prices from the provider it meters, and the adapter
// publishes none.
type campaignGemini struct{ *gemini.Adapter }

// PriceOf answers budget.Pricer for every model the campaign may use.
func (*campaignGemini) PriceOf(string) (budget.Prices, bool) { return campaignLedgerPrices, true }

// vendorModelPrices returns conservative per-token rates (in nano-USD/token)
// for a billable cloud vendor/model pair. Local and loopback servers return
// (budget.Prices{}, false) so they record zero cloud spend.
func vendorModelPrices(vendor, model, baseURL string) (budget.Prices, bool) {
	v := strings.ToLower(strings.TrimSpace(vendor))
	m := strings.ToLower(strings.TrimSpace(model))

	switch v {
	case llmadapter.VendorOllama, llmadapter.VendorLMStudio, llmadapter.VendorVLLM, llmadapter.VendorFixture:
		return budget.Prices{}, false
	case llmadapter.VendorOpenAICompatible:
		if baseURL == "" || llmadapter.IsLoopbackURL(baseURL) {
			return budget.Prices{}, false
		}
		return budget.Prices{Rates: budget.Rates{
			Input:      2000,
			Output:     8000,
			CacheWrite: 2000,
			CacheRead:  2000,
		}}, true
	case llmadapter.VendorGemini:
		return campaignLedgerPrices, true
	case llmadapter.VendorOpenAI:
		switch {
		case strings.Contains(m, "mini") || strings.Contains(m, "nano"):
			return budget.Prices{Rates: budget.Rates{
				Input:      400,
				Output:     1600,
				CacheWrite: 400,
				CacheRead:  400,
			}}, true
		case strings.Contains(m, "gpt-4.1"):
			return budget.Prices{Rates: budget.Rates{
				Input:      2000,
				Output:     8000,
				CacheWrite: 2000,
				CacheRead:  2000,
			}}, true
		default:
			return budget.Prices{Rates: budget.Rates{
				Input:      3000,
				Output:     12000,
				CacheWrite: 3000,
				CacheRead:  3000,
			}}, true
		}
	case llmadapter.VendorAnthropic:
		switch {
		case strings.Contains(m, "opus"):
			return budget.Prices{Rates: budget.Rates{
				Input:      15000,
				Output:     75000,
				CacheWrite: 18750,
				CacheRead:  1500,
			}}, true
		case strings.Contains(m, "haiku"):
			return budget.Prices{Rates: budget.Rates{
				Input:      1000,
				Output:     5000,
				CacheWrite: 1250,
				CacheRead:  100,
			}}, true
		default:
			return budget.Prices{Rates: budget.Rates{
				Input:      3000,
				Output:     15000,
				CacheWrite: 3750,
				CacheRead:  300,
			}}, true
		}
	case llmadapter.VendorOpenRouter:
		switch {
		case strings.Contains(m, "gemini"):
			return campaignLedgerPrices, true
		case strings.Contains(m, "opus"):
			return budget.Prices{Rates: budget.Rates{
				Input:      15000,
				Output:     75000,
				CacheWrite: 15000,
				CacheRead:  15000,
			}}, true
		default:
			return budget.Prices{Rates: budget.Rates{
				Input:      3000,
				Output:     15000,
				CacheWrite: 3000,
				CacheRead:  3000,
			}}, true
		}
	default:
		return budget.Prices{}, false
	}
}

// campaignMeteredProvider attaches multi-vendor pricing to any llm.Provider
// while forwarding transport and budget interfaces to the inner adapter.
type campaignMeteredProvider struct {
	inner   llm.Provider
	vendor  string
	baseURL string
}

var (
	_ llm.Provider                   = (*campaignMeteredProvider)(nil)
	_ budget.Pricer                  = (*campaignMeteredProvider)(nil)
	_ transport.AttemptGatedProvider = (*campaignMeteredProvider)(nil)
	_ budget.MaxTokensReporter       = (*campaignMeteredProvider)(nil)
	_ budget.UnbilledRejector        = (*campaignMeteredProvider)(nil)
)

func (p *campaignMeteredProvider) Name() string { return p.inner.Name() }
func (p *campaignMeteredProvider) Capability(model string) (llm.Capability, bool) {
	return p.inner.Capability(model)
}
func (p *campaignMeteredProvider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	return p.inner.Stream(ctx, req)
}
func (p *campaignMeteredProvider) PriceOf(model string) (budget.Prices, bool) {
	return vendorModelPrices(p.vendor, model, p.baseURL)
}
func (p *campaignMeteredProvider) AttemptGateSupported() bool {
	if g, ok := p.inner.(transport.AttemptGatedProvider); ok {
		return g.AttemptGateSupported()
	}
	return false
}
func (p *campaignMeteredProvider) AppliedMaxTokens(req llm.Request) int {
	if r, ok := p.inner.(budget.MaxTokensReporter); ok {
		return r.AppliedMaxTokens(req)
	}
	if req.MaxTokens > 0 {
		return req.MaxTokens
	}
	if cap, ok := p.inner.Capability(req.Model); ok && cap.MaxOutputTokens > 0 {
		return cap.MaxOutputTokens
	}
	return 8192
}
func (p *campaignMeteredProvider) RejectionUnbilled(status int) bool {
	if r, ok := p.inner.(budget.UnbilledRejector); ok {
		return r.RejectionUnbilled(status)
	}
	return false
}
func (p *campaignMeteredProvider) ReplayableOn(fromModel, toModel string) bool {
	if r, ok := p.inner.(llm.ReasoningReplayer); ok {
		return r.ReplayableOn(fromModel, toModel)
	}
	return fromModel == toModel
}

// wrapProviderWithBudget wraps billable cloud providers with budget.Provider so
// spend is metered against the shared campaign ledger, while leaving local
// zero-cost providers unbilled.
func wrapProviderWithBudget(spec llmadapter.ModelSpec, inner llm.Provider, ledger *budget.Ledger) llm.Provider {
	if ledger == nil || !spec.IsBillable() {
		return inner
	}
	if _, priced := vendorModelPrices(spec.Vendor, spec.Model, spec.BaseURL); !priced {
		return inner
	}
	return &budget.Provider{
		Inner:  &campaignMeteredProvider{inner: inner, vendor: spec.Vendor, baseURL: spec.BaseURL},
		Ledger: ledger,
	}
}

func campaignLedgerPath(root string) string {
	return filepath.Join(root, ".local", "gemini-campaign.json")
}

// openCampaignLedger opens the campaign ledger, waiting for its file lock no
// longer than ctx allows.
func openCampaignLedger(ctx context.Context, root string) (*budget.Ledger, error) {
	return budget.Open(ctx, campaignLedgerPath(root), campaignLedgerSoftCap)
}

func discoveryBudgetSummary(snap budget.Snapshot) DiscoveryBudgetSummary {
	committed := snap.CommittedNanoUSD()
	inFlight := snap.InFlightNanoUSD()
	remaining := max(campaignLedgerSoftCap-committed, 0)
	return DiscoveryBudgetSummary{
		CommittedNanoUSD: committed,
		InFlightNanoUSD:  inFlight,
		SoftCapNanoUSD:   campaignLedgerSoftCap,
		RemainingNanoUSD: remaining,
		CommittedUSD:     budget.USD(committed),
		RemainingUSD:     budget.USD(remaining),
	}
}

// CampaignBudget reports current campaign ledger spend against the soft cap.
type CampaignBudget struct {
	LedgerPath       string           `json:"ledger_path"`
	Exists           bool             `json:"exists"`
	PriceRevision    string           `json:"price_revision"`
	SoftCapNanoUSD   int64            `json:"soft_cap_nano_usd"`
	SoftCapUSD       string           `json:"soft_cap_usd"`
	SpentNanoUSD     int64            `json:"spent_nano_usd"`
	RetainedNanoUSD  int64            `json:"retained_nano_usd"`
	InFlightNanoUSD  int64            `json:"in_flight_nano_usd"`
	CommittedNanoUSD int64            `json:"committed_nano_usd"`
	RemainingNanoUSD int64            `json:"remaining_nano_usd"`
	CommittedUSD     string           `json:"committed_usd"`
	InFlightUSD      string           `json:"in_flight_usd"`
	RemainingUSD     string           `json:"remaining_usd"`
	SettledAttempts  int64            `json:"settled_attempts"`
	RetainedAttempts int64            `json:"retained_attempts"`
	RefusedAttempts  int64            `json:"refused_attempts"`
	InFlightAttempts int              `json:"in_flight_attempts"`
	Overruns         int64            `json:"overruns"`
	InFlight         []budget.Attempt `json:"in_flight"`
}

// InspectCampaignBudget reads the campaign ledger without enforcing a limit or
// creating missing files. When .local/gemini-campaign.json does not yet exist,
// it returns a zeroed report with the campaign soft cap.
func InspectCampaignBudget(ctx context.Context, root string) (CampaignBudget, error) {
	if err := ctx.Err(); err != nil {
		return CampaignBudget{}, err
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return CampaignBudget{}, err
	}
	path := campaignLedgerPath(absRoot)
	var snap budget.Snapshot
	exists := false
	if _, statErr := os.Stat(path); statErr == nil {
		exists = true
		snap, err = budget.Inspect(ctx, path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				exists = false
				snap = budget.Snapshot{InFlight: []budget.Attempt{}}
			} else {
				return CampaignBudget{}, err
			}
		}
	} else if errors.Is(statErr, os.ErrNotExist) {
		snap = budget.Snapshot{InFlight: []budget.Attempt{}}
	} else {
		return CampaignBudget{}, statErr
	}
	if snap.InFlight == nil {
		snap.InFlight = []budget.Attempt{}
	}
	committed := snap.CommittedNanoUSD()
	inFlight := snap.InFlightNanoUSD()
	remaining := max(campaignLedgerSoftCap-committed, 0)
	return CampaignBudget{
		LedgerPath:       path,
		Exists:           exists,
		PriceRevision:    campaignPriceRevision,
		SoftCapNanoUSD:   campaignLedgerSoftCap,
		SoftCapUSD:       budget.USD(campaignLedgerSoftCap),
		SpentNanoUSD:     snap.SpentNanoUSD,
		RetainedNanoUSD:  snap.RetainedNanoUSD,
		InFlightNanoUSD:  inFlight,
		CommittedNanoUSD: committed,
		RemainingNanoUSD: remaining,
		CommittedUSD:     budget.USD(committed),
		InFlightUSD:      budget.USD(inFlight),
		RemainingUSD:     budget.USD(remaining),
		SettledAttempts:  snap.Settled,
		RetainedAttempts: snap.RetainedAttempts,
		RefusedAttempts:  snap.RefusedAttempts,
		InFlightAttempts: len(snap.InFlight),
		Overruns:         snap.Overruns,
		InFlight:         snap.InFlight,
	}, nil
}

// CampaignBudget inspects the campaign ledger under the app root.
func (a *App) CampaignBudget(ctx context.Context) (CampaignBudget, error) {
	return InspectCampaignBudget(ctx, a.cfg.Root)
}
