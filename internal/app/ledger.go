package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"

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

// Conservative Gemini Live multimodal token rates in nano-USD per token.
const (
	campaignLiveAudioInputRate  int64 = 3000  // $3.00 / 1M audio input tokens
	campaignLiveAudioOutputRate int64 = 12000 // $12.00 / 1M audio output tokens
	campaignLiveVideoInputRate  int64 = 3000  // $3.00 / 1M video/frame input tokens
)

// LiveMediaUsage holds per-modality token counts from a Gemini Live session
// turn for campaign budget metering.
type LiveMediaUsage struct {
	TextInputTokens   int `json:"text_input_tokens,omitempty"`
	TextOutputTokens  int `json:"text_output_tokens,omitempty"`
	AudioInputTokens  int `json:"audio_input_tokens,omitempty"`
	AudioOutputTokens int `json:"audio_output_tokens,omitempty"`
	VideoInputTokens  int `json:"video_input_tokens,omitempty"`
}

// ComputeLiveMediaChargeNanoUSD computes the conservative nano-USD charge for
// live text, audio, and video tokens.
func ComputeLiveMediaChargeNanoUSD(u LiveMediaUsage) (int64, error) {
	if u.TextInputTokens < 0 || u.TextOutputTokens < 0 ||
		u.AudioInputTokens < 0 || u.AudioOutputTokens < 0 ||
		u.VideoInputTokens < 0 {
		return 0, errors.New("live media token counts must be non-negative")
	}
	charge := int64(u.TextInputTokens)*campaignLedgerPrices.Input +
		int64(u.TextOutputTokens)*campaignLedgerPrices.Output +
		int64(u.AudioInputTokens)*campaignLiveAudioInputRate +
		int64(u.AudioOutputTokens)*campaignLiveAudioOutputRate +
		int64(u.VideoInputTokens)*campaignLiveVideoInputRate
	return charge, nil
}

// RecordLiveUsage reserves and settles a Gemini Live multimodal usage increment
// against the shared campaign ledger, returning the settled charge in nano-USD.
func RecordLiveUsage(ctx context.Context, ledger *budget.Ledger, model, sessionID string, u LiveMediaUsage) (int64, error) {
	if ledger == nil {
		return 0, errors.New("campaign ledger is required")
	}
	charge, err := ComputeLiveMediaChargeNanoUSD(u)
	if err != nil {
		return 0, err
	}
	if charge == 0 {
		return 0, nil
	}
	promptTokens := u.TextInputTokens + u.AudioInputTokens + u.VideoInputTokens
	outputTokens := u.TextOutputTokens + u.AudioOutputTokens
	attemptID, err := ledger.Reserve(ctx, budget.ReserveRequest{
		Provider:      "gemini",
		Model:         model,
		AmountNanoUSD: charge,
		PromptTokens:  promptTokens,
		OutputTokens:  outputTokens,
		SessionID:     sessionID,
	})
	if err != nil {
		return 0, err
	}
	if err := ledger.TransportResult(ctx, attemptID, transport.AttemptResult{
		State:  transport.AttemptAccepted,
		Status: 101,
	}, false); err != nil {
		return 0, err
	}
	settled, err := ledger.Settle(ctx, budget.SettleRequest{
		AttemptID: attemptID,
		Provider:  "gemini",
		Model:     model,
		Usage: llm.Usage{
			InputTokens:  promptTokens,
			OutputTokens: outputTokens,
		},
		ChargeNanoUSD: charge,
		SessionID:     sessionID,
	})
	if err != nil {
		return 0, err
	}
	return settled, nil
}

const campaignLedgerSoftCap = 25_000_000_000

// campaignGemini is the Gemini adapter with the campaign's price table. Manvi's
// budget.Provider takes prices from the provider it meters, and the adapter
// publishes none.
type campaignGemini struct{ *gemini.Adapter }

// PriceOf answers budget.Pricer for every model the campaign may use.
func (*campaignGemini) PriceOf(string) (budget.Prices, bool) { return campaignLedgerPrices, true }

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
