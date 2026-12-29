package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/gemini"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

// campaignPriceRevision names the rate table below in the discovery record.
const campaignPriceRevision = "google-standard-2027-conservative-2026-09-09"

// catalogPriceRevision identifies rates loaded from Manvi's shared pricing catalog.
const (
	catalogPriceRevision = "manvi-pricing-catalog-v1"
	customPriceRevision  = "profile-custom-pricing"
	localPriceRevision   = "local-zero-cost"
	fixturePriceRevision = "fixture-zero-cost"
)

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

const nanoUSDPerUSD = 1_000_000_000

// ErrDailyBudgetExhausted is returned when a backend's daily spend cap is reached.
var ErrDailyBudgetExhausted = errors.New("daily spend cap exhausted for backend")

// campaignGemini is the Gemini adapter with the campaign's price table. Manvi's
// budget.Provider takes prices from the provider it meters, and the adapter
// publishes none.
type campaignGemini struct{ *gemini.Adapter }

// PriceOf answers budget.Pricer for every model the campaign may use.
func (*campaignGemini) PriceOf(string) (budget.Prices, bool) { return campaignLedgerPrices, true }

// pricedProvider wraps any Manvi llm.Provider with catalog/profile pricing
// while preserving AttemptGatedProvider and ReasoningReplayer capabilities.
type pricedProvider struct {
	inner         llm.Provider
	prices        budget.Prices
	priceRevision string
}

func (p *pricedProvider) Name() string { return p.inner.Name() }

func (p *pricedProvider) Capability(model string) (llm.Capability, bool) {
	return p.inner.Capability(model)
}

func (p *pricedProvider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	return p.inner.Stream(ctx, req)
}

func (p *pricedProvider) PriceOf(string) (budget.Prices, bool) {
	return p.prices, true
}

func (p *pricedProvider) AttemptGateSupported() bool {
	if g, ok := p.inner.(transport.AttemptGatedProvider); ok {
		return g.AttemptGateSupported()
	}
	return false
}

func (p *pricedProvider) ReplayableOn(fromModel, toModel string) bool {
	if rr, ok := p.inner.(llm.ReasoningReplayer); ok {
		return rr.ReplayableOn(fromModel, toModel)
	}
	return fromModel == toModel
}

// resolveModelPricing looks up pricing for (provider, model) using Manvi's
// shared pricing catalog (manvi/llm/budget/catalog.go), custom profile rates,
// or zero-cost local/fixture semantics. It returns (prices, priceRevision, zeroCost).
func resolveModelPricing(provider, model string, customInUSDPerMTok, customOutUSDPerMTok float64) (budget.Prices, string, bool) {
	prov := strings.ToLower(strings.TrimSpace(provider))
	switch prov {
	case ProviderLocal, DeciderKindLappi:
		return budget.Prices{}, localPriceRevision, true
	case ProviderFixture:
		return budget.Prices{}, fixturePriceRevision, true
	}
	if customInUSDPerMTok > 0 || customOutUSDPerMTok > 0 {
		inNano := int64(math.Round(customInUSDPerMTok * 1000))
		outNano := int64(math.Round(customOutUSDPerMTok * 1000))
		return budget.Prices{Rates: budget.Rates{
			Input:      inNano,
			Output:     outNano,
			CacheWrite: inNano,
			CacheRead:  inNano,
		}}, customPriceRevision, false
	}
	if cat, err := budget.DefaultCatalog(); err == nil && cat != nil {
		catalogProvider := prov
		if catalogProvider == ProviderGemini {
			catalogProvider = "google"
		}
		if table := cat.PricesForProvider(catalogProvider, nil); len(table) > 0 {
			if prices, ok := table[model]; ok {
				return prices, catalogPriceRevision, false
			}
		}
		// Also match exact model_id across catalog entries (e.g. openaicompat / bedrock aliases).
		for _, m := range cat.Models {
			if m.ModelID == model {
				return m.Prices(), catalogPriceRevision, false
			}
		}
	}
	return campaignLedgerPrices, campaignPriceRevision, false
}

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

func backendLedgerPath(root string, role ModelRole, backendKey string, day string) string {
	if day == "" {
		day = time.Now().UTC().Format("2006-01-02")
	}
	file := fmt.Sprintf("%s-%s.json", sanitizeLedgerKey(string(role)), sanitizeLedgerKey(backendKey))
	return filepath.Join(root, ".local", "spend", day, file)
}

func dailyCapToNanoUSD(dailyCapUSD float64) int64 {
	if dailyCapUSD <= 0 || math.IsNaN(dailyCapUSD) || math.IsInf(dailyCapUSD, 0) {
		return campaignLedgerSoftCap
	}
	n := int64(math.Round(dailyCapUSD * nanoUSDPerUSD))
	if n <= 0 {
		return 1
	}
	return n
}

// openCampaignLedger opens the legacy campaign ledger, waiting for its file
// lock no longer than ctx allows.
func openCampaignLedger(ctx context.Context, root string) (*budget.Ledger, error) {
	return budget.Open(ctx, campaignLedgerPath(root), campaignLedgerSoftCap)
}

// openBackendLedger opens a per-role, per-backend daily budget ledger under
// <root>/.local/spend/<YYYY-MM-DD>/<role>-<backend>.json.
func openBackendLedger(ctx context.Context, root string, role ModelRole, backendKey string, dailyCapUSD float64) (*budget.Ledger, error) {
	// Default Gemini planner without a custom daily cap continues to share the
	// canonical campaign ledger so existing budget tooling and tests stay aligned.
	if role == RolePlanner && sanitizeLedgerKey(backendKey) == ProviderGemini && dailyCapUSD <= 0 {
		return openCampaignLedger(ctx, root)
	}
	path := backendLedgerPath(root, role, backendKey, "")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	return budget.Open(ctx, path, dailyCapToNanoUSD(dailyCapUSD))
}

func discoveryBudgetSummary(snap budget.Snapshot) DiscoveryBudgetSummary {
	return discoveryBudgetSummaryWithCap(snap, campaignLedgerSoftCap)
}

func discoveryBudgetSummaryWithCap(snap budget.Snapshot, capNanoUSD int64) DiscoveryBudgetSummary {
	if capNanoUSD <= 0 {
		capNanoUSD = campaignLedgerSoftCap
	}
	committed := snap.CommittedNanoUSD()
	inFlight := snap.InFlightNanoUSD()
	remaining := max(capNanoUSD-committed, 0)
	return DiscoveryBudgetSummary{
		CommittedNanoUSD: committed,
		InFlightNanoUSD:  inFlight,
		SoftCapNanoUSD:   capNanoUSD,
		RemainingNanoUSD: remaining,
		CommittedUSD:     budget.USD(committed),
		RemainingUSD:     budget.USD(remaining),
	}
}

// BackendBudgetSummary reports one per-role, per-backend daily ledger snapshot.
type BackendBudgetSummary struct {
	Day              string `json:"day"`
	Role             string `json:"role"`
	Backend          string `json:"backend"`
	LedgerPath       string `json:"ledger_path"`
	CommittedNanoUSD int64  `json:"committed_nano_usd"`
	CommittedUSD     string `json:"committed_usd"`
	SettledAttempts  int64  `json:"settled_attempts"`
	RefusedAttempts  int64  `json:"refused_attempts"`
}

// CampaignBudget reports current campaign ledger spend against the soft cap,
// plus any per-role/per-backend daily spend ledgers recorded under .local/spend/.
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
	backends := inspectBackendLedgers(ctx, absRoot)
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

func inspectBackendLedgers(ctx context.Context, absRoot string) []BackendBudgetSummary {
	spendRoot := filepath.Join(absRoot, ".local", "spend")
	dayEntries, err := os.ReadDir(spendRoot)
	if err != nil {
		return nil
	}
	var out []BackendBudgetSummary
	for _, dayDir := range dayEntries {
		if !dayDir.IsDir() {
			continue
		}
		day := dayDir.Name()
		files, err := os.ReadDir(filepath.Join(spendRoot, day))
		if err != nil {
			continue
		}
		for _, f := range files {
			if f.IsDir() || !strings.HasSuffix(f.Name(), ".json") {
				continue
			}
			fullPath := filepath.Join(spendRoot, day, f.Name())
			snap, err := budget.Inspect(ctx, fullPath)
			if err != nil {
				continue
			}
			stem := strings.TrimSuffix(f.Name(), ".json")
			role, backend, _ := strings.Cut(stem, "-")
			committed := snap.CommittedNanoUSD()
			out = append(out, BackendBudgetSummary{
				Day:              day,
				Role:             role,
				Backend:          backend,
				LedgerPath:       fullPath,
				CommittedNanoUSD: committed,
				CommittedUSD:     budget.USD(committed),
				SettledAttempts:  snap.Settled,
				RefusedAttempts:  snap.RefusedAttempts,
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
	return out
}

// CampaignBudget inspects the campaign ledger under the app root.
func (a *App) CampaignBudget(ctx context.Context) (CampaignBudget, error) {
	return InspectCampaignBudget(ctx, a.cfg.Root)
}

// DailySpendTracker enforces per-backend UTC daily spend caps for decision
// backends that report dollar costs directly (mirroring vani/decide/spend.go).
// Exhausting one backend key never blocks unrelated keys or zero-cost local models.
type DailySpendTracker struct {
	path   string
	capUSD float64
	now    func() time.Time
	mu     sync.Mutex
}

type dailySpendFile struct {
	Version int                           `json:"version"`
	Days    map[string]map[string]float64 `json:"days"`
}

// NewDailySpendTracker opens a file-backed daily spend cap persisted at path.
func NewDailySpendTracker(path string, capUSD float64) (*DailySpendTracker, error) {
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("spend tracker path %q must be absolute", path)
	}
	if math.IsNaN(capUSD) || math.IsInf(capUSD, 0) || capUSD <= 0 {
		return nil, errors.New("daily cap must be a positive finite amount")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	t := &DailySpendTracker{path: path, capUSD: capUSD, now: time.Now}
	if _, err := t.load(); err != nil {
		return nil, err
	}
	return t, nil
}

func (t *DailySpendTracker) today() string {
	return t.now().UTC().Format("2006-01-02")
}

func (t *DailySpendTracker) load() (dailySpendFile, error) {
	empty := dailySpendFile{Version: 1, Days: map[string]map[string]float64{}}
	raw, err := readBounded(t.path, 1<<20)
	if errors.Is(err, os.ErrNotExist) {
		return empty, nil
	}
	if err != nil {
		return empty, err
	}
	var s dailySpendFile
	if err := json.Unmarshal(raw, &s); err != nil {
		return empty, fmt.Errorf("corrupt spend tracker file: %w", err)
	}
	if s.Version != 1 {
		return empty, fmt.Errorf("spend tracker version %d, want 1", s.Version)
	}
	if s.Days == nil {
		s.Days = map[string]map[string]float64{}
	}
	return s, nil
}

// Allow returns ErrDailyBudgetExhausted when key has reached today's cap.
func (t *DailySpendTracker) Allow(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	s, err := t.load()
	if err != nil {
		return err
	}
	if s.Days[t.today()][key] >= t.capUSD {
		return fmt.Errorf("%w (%s: $%.6f >= $%.6f)", ErrDailyBudgetExhausted, key, s.Days[t.today()][key], t.capUSD)
	}
	return nil
}

// Charge records usd spent by key for today.
func (t *DailySpendTracker) Charge(ctx context.Context, key string, usd float64) error {
	if math.IsNaN(usd) || math.IsInf(usd, 0) || usd < 0 {
		return errors.New("spend charge must be finite and non-negative")
	}
	if key == "" {
		return errors.New("spend charge requires a backend key")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	s, err := t.load()
	if err != nil {
		return err
	}
	day := t.today()
	if s.Days[day] == nil {
		s.Days[day] = map[string]float64{}
	}
	s.Days[day][key] += usd
	return writeJSON(t.path, s)
}

// SpentToday returns today's recorded USD spend for key.
func (t *DailySpendTracker) SpentToday(key string) (float64, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	s, err := t.load()
	if err != nil {
		return 0, err
	}
	return s.Days[t.today()][key], nil
}
