package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/bharathvbcr/Jarvis/internal/voice"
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

// liveMediaUsage maps a server usage report onto priced modalities. Tokens the
// report counts but does not attribute to a modality are charged at the audio
// rate, the dearest one, so a partial breakdown cannot under-state a charge.
// Each report is charged as an increment; if the server's counts turn out to be
// cumulative within a session, that over-states and never under-states.
func liveMediaUsage(u voice.LiveUsage) LiveMediaUsage {
	out := LiveMediaUsage{
		TextInputTokens:   u.TextInputTokens,
		TextOutputTokens:  u.TextOutputTokens,
		AudioInputTokens:  u.AudioInputTokens,
		AudioOutputTokens: u.AudioOutputTokens,
		VideoInputTokens:  u.VideoInputTokens,
	}
	in := out.TextInputTokens + out.AudioInputTokens + out.VideoInputTokens
	out.AudioInputTokens += max(0, u.PromptTokens-in)
	produced := out.TextOutputTokens + out.AudioOutputTokens
	out.AudioOutputTokens += max(0, u.ResponseTokens-produced)
	// The total also counts reasoning, which neither side above includes.
	out.AudioOutputTokens += max(0, u.TotalTokens-max(u.PromptTokens, in)-max(u.ResponseTokens, produced))
	return out
}

// liveHoldNanoUSD is reserved before a live session connects and again after
// each charge. A live session reports what it used only afterwards, so the hold
// is what keeps the campaign cap enforced while tokens are still unreported.
const liveHoldNanoUSD int64 = 100_000_000

// liveMeter charges one Gemini Live session to the campaign ledger. It always
// carries one open reservation; when the ledger refuses the next one, charge
// returns the error and the session has to stop.
type liveMeter struct {
	ledger *budget.Ledger
	model  string

	mu         sync.Mutex
	id         uint64
	held       bool
	unreported bool // something billable happened since the last report
}

func newLiveMeter(ctx context.Context, ledger *budget.Ledger, model string) (*liveMeter, error) {
	if ledger == nil {
		return nil, errors.New("campaign ledger is required")
	}
	m := &liveMeter{ledger: ledger, model: model}
	return m, m.hold(ctx)
}

func (m *liveMeter) hold(ctx context.Context) error {
	id, err := m.ledger.Reserve(ctx, budget.ReserveRequest{Provider: "gemini", Model: m.model, AmountNanoUSD: liveHoldNanoUSD})
	if err != nil {
		return fmt.Errorf("reserve live voice budget: %w", err)
	}
	m.id, m.held = id, true
	return nil
}

// touch records that the session sent or received something not yet reported.
func (m *liveMeter) touch() {
	m.mu.Lock()
	m.unreported = true
	m.mu.Unlock()
}

// charge settles u against the open hold, then opens the next hold. The charge
// it returns was recorded even when err reports that the next hold was refused.
func (m *liveMeter) charge(ctx context.Context, u LiveMediaUsage) (int64, error) {
	charge, err := ComputeLiveMediaChargeNanoUSD(u)
	if err != nil {
		return 0, err
	}
	if charge == 0 {
		return 0, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.held {
		if err := m.hold(ctx); err != nil {
			return 0, err
		}
	}
	if err := m.ledger.TransportResult(ctx, m.id, transport.AttemptResult{State: transport.AttemptAccepted, Status: 101}, false); err != nil {
		return 0, err
	}
	m.held = false
	if _, err := m.ledger.Settle(ctx, budget.SettleRequest{
		AttemptID: m.id, Provider: "gemini", Model: m.model, ChargeNanoUSD: charge,
		Usage: llm.Usage{
			InputTokens:  u.TextInputTokens + u.AudioInputTokens + u.VideoInputTokens,
			OutputTokens: u.TextOutputTokens + u.AudioOutputTokens,
		},
	}); err != nil {
		return 0, err
	}
	m.unreported = false
	return charge, m.hold(ctx)
}

// close resolves the last hold: released when everything was reported, kept as
// spent when the session ended with usage the server never reported.
func (m *liveMeter) close(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.held {
		return nil
	}
	m.held = false
	state := transport.AttemptNotSent
	if m.unreported {
		state = transport.AttemptUnknown
	}
	return m.ledger.TransportResult(ctx, m.id, transport.AttemptResult{State: state}, false)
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
