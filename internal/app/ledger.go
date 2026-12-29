package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/bharathvbcr/Jarvis/internal/llmrouter"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/gemini"
)

// campaignPriceRevision names the default conservative rate table in discovery records.
const campaignPriceRevision = llmrouter.DefaultPriceRevision

// campaignLedgerPrices are the conservative Gemini standard rates used for
// assisted recovery and discovery campaign accounting, in nano-USD per token.
var campaignLedgerPrices = llmrouter.GeminiCampaignPrices

const campaignLedgerSoftCap = llmrouter.CampaignLedgerSoftCap

// campaignGemini is the Gemini adapter with the campaign's price table.
type campaignGemini struct{ *gemini.Adapter }

// PriceOf answers budget.Pricer for every model the campaign may use.
func (*campaignGemini) PriceOf(string) (budget.Prices, bool) { return campaignLedgerPrices, true }

func campaignLedgerPath(root string) string {
	return llmrouter.CampaignLedgerPath(root)
}

// openCampaignLedger opens the campaign ledger, waiting for its file lock no
// longer than ctx allows.
func openCampaignLedger(ctx context.Context, root string) (*budget.Ledger, error) {
	return llmrouter.OpenCampaignLedger(ctx, root, campaignLedgerSoftCap)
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
