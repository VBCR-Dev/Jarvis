package app

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/bharathvbcr/Jarvis/internal/llmrouter"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
)

// Price table names recorded in the evidence; llmrouter owns the tables.
const (
	campaignPriceRevision = llmrouter.GeminiPriceRevision
	catalogPriceRevision  = llmrouter.CatalogPriceRevision
	localPriceRevision    = llmrouter.LocalPriceRevision
)

// campaignLedgerPrices are the default model's rates.
var campaignLedgerPrices = llmrouter.GeminiPrices

// campaignLedgerSoftCap bounds everything Jarvis has ever spent on models, for
// both roles and every provider together.
const campaignLedgerSoftCap = 25_000_000_000

const (
	nanoUSDPerUSD  = 1_000_000_000
	maxDailyCapUSD = 1_000_000
)

func campaignLedgerPath(root string) string {
	return filepath.Join(root, ".local", "gemini-campaign.json")
}

func sanitizeLedgerKey(key string) string {
	key = strings.ToLower(strings.TrimSpace(key))
	if key == "" {
		return "default"
	}
	var b strings.Builder
	for _, r := range key {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" {
		return "default"
	}
	return out
}

// openCampaignLedger opens the campaign ledger, waiting for its file lock no
// longer than ctx allows.
func openCampaignLedger(ctx context.Context, root string) (*budget.Ledger, error) {
	return budget.Open(ctx, campaignLedgerPath(root), campaignLedgerSoftCap)
}

func dailyLedgerPath(root string, role ModelRole, backend string) string {
	return filepath.Join(root, ".local", "spend", fmt.Sprintf("%s-%s.json", sanitizeLedgerKey(string(role)), sanitizeLedgerKey(backend)))
}

// roleAuthorizer is what one model role spends through. Every charge lands in
// the campaign ledger; a daily cap adds a second ledger that must also agree, so
// it can only tighten the campaign cap and never replace it.
func roleAuthorizer(ctx context.Context, root string, role ModelRole, backend string, dailyCapUSD float64, campaign *budget.Ledger) (budget.Authorizer, error) {
	if dailyCapUSD <= 0 {
		return campaign, nil
	}
	daily, err := budget.OpenWithLimits(ctx, dailyLedgerPath(root, role, backend), budget.Limits{
		DailyNanoUSD: max(int64(math.Floor(dailyCapUSD*nanoUSDPerUSD)), 1),
	})
	if err != nil {
		return nil, err
	}
	return budget.Stack(campaign, daily), nil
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

// BackendBudgetSummary reports one UTC day of one role and backend that has a
// daily cap. Its amounts are already part of the campaign total.
type BackendBudgetSummary struct {
	Day              string `json:"day"`
	Role             string `json:"role"`
	Backend          string `json:"backend"`
	LedgerPath       string `json:"ledger_path"`
	CommittedNanoUSD int64  `json:"committed_nano_usd"`
	CommittedUSD     string `json:"committed_usd"`
	SettledAttempts  int64  `json:"settled_attempts"`
	RetainedAttempts int64  `json:"retained_attempts"`
}

// CampaignBudget reports current campaign ledger spend against the soft cap,
// plus the daily-cap ledgers under .local/spend/.
type CampaignBudget struct {
	LedgerPath       string                 `json:"ledger_path"`
	Exists           bool                   `json:"exists"`
	PriceRevision    string                 `json:"price_revision"`
	SoftCapNanoUSD   int64                  `json:"soft_cap_nano_usd"`
	SoftCapUSD       string                 `json:"soft_cap_usd"`
	SpentNanoUSD     int64                  `json:"spent_nano_usd"`
	RetainedNanoUSD  int64                  `json:"retained_nano_usd"`
	InFlightNanoUSD  int64                  `json:"in_flight_nano_usd"`
	CommittedNanoUSD int64                  `json:"committed_nano_usd"`
	RemainingNanoUSD int64                  `json:"remaining_nano_usd"`
	CommittedUSD     string                 `json:"committed_usd"`
	InFlightUSD      string                 `json:"in_flight_usd"`
	RemainingUSD     string                 `json:"remaining_usd"`
	SettledAttempts  int64                  `json:"settled_attempts"`
	RetainedAttempts int64                  `json:"retained_attempts"`
	RefusedAttempts  int64                  `json:"refused_attempts"`
	InFlightAttempts int                    `json:"in_flight_attempts"`
	Overruns         int64                  `json:"overruns"`
	InFlight         []budget.Attempt       `json:"in_flight"`
	Backends         []BackendBudgetSummary `json:"backends,omitempty"`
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
	backends, err := inspectDailyLedgers(ctx, absRoot)
	if err != nil {
		return CampaignBudget{}, err
	}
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
		Backends:         backends,
	}, nil
}

func inspectDailyLedgers(ctx context.Context, absRoot string) ([]BackendBudgetSummary, error) {
	dir := filepath.Join(absRoot, ".local", "spend")
	files, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []BackendBudgetSummary
	for _, f := range files {
		role, backend, named := strings.Cut(strings.TrimSuffix(f.Name(), ".json"), "-")
		if !f.Type().IsRegular() || !strings.HasSuffix(f.Name(), ".json") || !named {
			continue
		}
		path := filepath.Join(dir, f.Name())
		snap, err := budget.Inspect(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("daily ledger %s: %w", f.Name(), err)
		}
		days := map[string]bool{}
		for day := range snap.Daily {
			days[day] = true
		}
		for _, a := range snap.InFlight {
			days[a.Day] = true
		}
		for day := range days {
			committed := snap.DayCommittedNanoUSD(day)
			out = append(out, BackendBudgetSummary{
				Day: day, Role: role, Backend: backend, LedgerPath: path,
				CommittedNanoUSD: committed, CommittedUSD: budget.USD(committed),
				SettledAttempts: snap.Daily[day].Settled, RetainedAttempts: snap.Daily[day].RetainedAttempts,
			})
		}
	}
	slices.SortFunc(out, func(a, b BackendBudgetSummary) int {
		if a.Day != b.Day {
			return strings.Compare(b.Day, a.Day)
		}
		if a.Role != b.Role {
			return strings.Compare(a.Role, b.Role)
		}
		return strings.Compare(a.Backend, b.Backend)
	})
	return out, nil
}

// CampaignBudget inspects the campaign ledger under the app root.
func (a *App) CampaignBudget(ctx context.Context) (CampaignBudget, error) {
	return InspectCampaignBudget(ctx, a.cfg.Root)
}
