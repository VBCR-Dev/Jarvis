package app

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/session"
)

const defaultShadowGrace = 250 * time.Millisecond

// DeciderRouterAnswer is the merged outcome of a DeciderRouter.Route call.
type DeciderRouterAnswer struct {
	Primary       DeciderSlotReading   `json:"primary"`
	CostUSD       float64              `json:"cost_usd,omitempty"`
	Shadow        *DeciderSlotReading  `json:"shadow,omitempty"`
	ShadowCostUSD float64              `json:"shadow_cost_usd,omitempty"`
	Attempts      []DeciderSlotReading `json:"attempts,omitempty"`
	PublicEvents  []session.Event      `json:"-"`
	// Steps, ToolCalls and Usage total the primary chain's model turns.
	Steps     int       `json:"-"`
	ToolCalls int       `json:"-"`
	Usage     llm.Usage `json:"-"`
}

// authLatch remembers the backends whose key a provider rejected, so Jarvis asks
// each of them only once per key. The App owns one for the whole process and
// clears it when a key or the profile changes.
type authLatch struct {
	mu   sync.Mutex
	seen map[string]bool
}

func (l *authLatch) set(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.seen == nil {
		l.seen = map[string]bool{}
	}
	l.seen[key] = true
}

func (l *authLatch) has(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.seen[key]
}

func (l *authLatch) clear() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seen = nil
}

func authKey(name, provider, model string) string {
	return name + "\x00" + provider + "\x00" + model
}

func backendAuthKey(b DeciderBackend) string { return authKey(b.Name(), b.Provider(), b.Model()) }

// DeciderRouter asks primary backends in order (falling back on unavailable,
// failed, refused, abstained, or budget-exhausted readings) and optionally
// evaluates a non-acting shadow backend concurrently.
//
// Shadow isolation guarantees:
//   - Shadow readings never alter Primary.
//   - Shadow backends never receive computer.Control senders or mutate run state.
//   - Shadow execution is bounded by ShadowGrace and ctx so it never blocks the
//     primary recovery deadline.
type DeciderRouter struct {
	Shadow      DeciderBackend
	Timeout     time.Duration
	ShadowGrace time.Duration
	OnDisagree  func(primary, shadow DeciderSlotReading)

	backends     []DeciderBackend
	rejected     *authLatch
	shadowErrors atomic.Int64
}

// NewDeciderRouter builds an ordered router over backends.
func NewDeciderRouter(backends ...DeciderBackend) *DeciderRouter {
	return &DeciderRouter{
		backends: append([]DeciderBackend(nil), backends...),
		rejected: &authLatch{},
	}
}

// ShadowErrors returns the count of shadow evaluations that failed or timed out.
func (r *DeciderRouter) ShadowErrors() int64 {
	return r.shadowErrors.Load()
}

func callDeciderBackend(ctx context.Context, b DeciderBackend, q DeciderQuestion) (res DeciderBackendResult, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("decider: backend %q panicked", b.Name())
		}
	}()
	return b.Decide(ctx, q)
}

func cleanDeciderCost(c float64) float64 {
	if math.IsNaN(c) || math.IsInf(c, 0) || c < 0 {
		return 0
	}
	return c
}

type shadowOutcome struct {
	res DeciderBackendResult
	err error
}

// Route evaluates q across the ordered primary chain and optional shadow backend.
func (r *DeciderRouter) Route(ctx context.Context, q DeciderQuestion) (DeciderRouterAnswer, error) {
	if len(q.Options) == 0 {
		return DeciderRouterAnswer{}, errors.New("decider: at least one allowlisted option is required")
	}
	if r.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, r.Timeout)
		defer cancel()
	}

	var (
		shadowCh     chan shadowOutcome
		shadowCancel context.CancelFunc
	)
	if r.Shadow != nil && !r.rejected.has(backendAuthKey(r.Shadow)) {
		var shadowCtx context.Context
		shadowCtx, shadowCancel = context.WithCancel(ctx)
		defer shadowCancel()
		shadowCh = make(chan shadowOutcome, 1)
		go func() {
			res, err := callDeciderBackend(shadowCtx, r.Shadow, q)
			shadowCh <- shadowOutcome{res: res, err: err}
		}()
	}

	var (
		primary      DeciderSlotReading
		havePrimary  bool
		totalCost    float64
		attempts     []DeciderSlotReading
		publicEvents []session.Event
		steps, calls int
		usage        llm.Usage
	)

	for _, b := range r.backends {
		if ctx.Err() != nil {
			break
		}
		if r.rejected.has(backendAuthKey(b)) {
			rd := sanitizeDeciderReading(q.Options, DeciderSlotReading{Reading: DeciderNotAsked, Detail: "auth"}, b.Name(), b.Provider(), b.Model(), b.PriceRevision())
			attempts = append(attempts, rd)
			if !havePrimary {
				primary = rd
				havePrimary = true
			}
			continue
		}
		res, err := callDeciderBackend(ctx, b, q)
		totalCost += cleanDeciderCost(res.CostUSD)
		steps, calls = steps+res.Steps, calls+res.ToolCalls
		addUsage(&usage, res.Usage)
		if len(res.PublicEvents) > 0 {
			publicEvents = append(publicEvents, res.PublicEvents...)
		}
		if err != nil {
			if errors.Is(err, ErrDeciderAuth) {
				r.rejected.set(backendAuthKey(b))
			}
			detail := res.Reading.Detail
			if detail == "" {
				if ctx.Err() != nil {
					detail = "deadline"
				} else {
					detail = "error"
				}
			}
			rd := sanitizeDeciderReading(q.Options, DeciderSlotReading{Reading: DeciderUnavailable, Detail: detail}, b.Name(), b.Provider(), b.Model(), b.PriceRevision())
			attempts = append(attempts, rd)
			primary = rd
			havePrimary = true
			continue
		}
		rd := sanitizeDeciderReading(q.Options, res.Reading, b.Name(), b.Provider(), b.Model(), b.PriceRevision())
		attempts = append(attempts, rd)
		if rd.Reading == DeciderAnswered {
			primary = rd
			havePrimary = true
			break
		}
		// Keep a more informative earlier reading over a later NotAsked.
		if !havePrimary || rd.Reading != DeciderNotAsked || primary.Reading == DeciderNotAsked {
			primary = rd
			havePrimary = true
		}
	}

	if !havePrimary {
		if ctx.Err() != nil {
			primary = DeciderSlotReading{Reading: DeciderUnavailable, Detail: "deadline"}
		} else {
			primary = DeciderSlotReading{Reading: DeciderNotAsked, Detail: "no_backend"}
		}
	}

	out := DeciderRouterAnswer{
		Primary:      primary,
		CostUSD:      totalCost,
		Attempts:     attempts,
		PublicEvents: publicEvents,
		Steps:        steps,
		ToolCalls:    calls,
		Usage:        usage,
	}

	if shadowCh != nil {
		r.collectShadow(ctx, q, &out, shadowCh, shadowCancel)
	} else if r.Shadow != nil {
		rd := sanitizeDeciderReading(q.Options, DeciderSlotReading{Reading: DeciderNotAsked, Detail: "auth"}, r.Shadow.Name(), r.Shadow.Provider(), r.Shadow.Model(), r.Shadow.PriceRevision())
		out.Shadow = &rd
	}
	return out, nil
}

func (r *DeciderRouter) collectShadow(ctx context.Context, q DeciderQuestion, out *DeciderRouterAnswer, ch <-chan shadowOutcome, cancelShadow context.CancelFunc) {
	defer cancelShadow()
	grace := r.ShadowGrace
	if grace <= 0 {
		grace = defaultShadowGrace
	}
	var res shadowOutcome
	select {
	case res = <-ch:
	default:
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case res = <-ch:
		case <-timer.C:
			r.shadowErrors.Add(1)
			cancelShadow()
			rd := sanitizeDeciderReading(q.Options, DeciderSlotReading{Reading: DeciderUnavailable, Detail: "deadline"}, r.Shadow.Name(), r.Shadow.Provider(), r.Shadow.Model(), r.Shadow.PriceRevision())
			out.Shadow = &rd
			return
		case <-ctx.Done():
			r.shadowErrors.Add(1)
			cancelShadow()
			rd := sanitizeDeciderReading(q.Options, DeciderSlotReading{Reading: DeciderUnavailable, Detail: "deadline"}, r.Shadow.Name(), r.Shadow.Provider(), r.Shadow.Model(), r.Shadow.PriceRevision())
			out.Shadow = &rd
			return
		}
	}

	out.ShadowCostUSD = cleanDeciderCost(res.res.CostUSD)
	if res.err != nil {
		r.shadowErrors.Add(1)
		if errors.Is(res.err, ErrDeciderAuth) {
			r.rejected.set(backendAuthKey(r.Shadow))
		}
		detail := res.res.Reading.Detail
		if detail == "" {
			detail = "error"
		}
		rd := sanitizeDeciderReading(q.Options, DeciderSlotReading{Reading: DeciderUnavailable, Detail: detail}, r.Shadow.Name(), r.Shadow.Provider(), r.Shadow.Model(), r.Shadow.PriceRevision())
		out.Shadow = &rd
		return
	}
	sh := sanitizeDeciderReading(q.Options, res.res.Reading, r.Shadow.Name(), r.Shadow.Provider(), r.Shadow.Model(), r.Shadow.PriceRevision())
	out.Shadow = &sh
	if (sh.Reading == DeciderAnswered || sh.Reading == DeciderAbstained) && (sh.Reading != out.Primary.Reading || sh.Value != out.Primary.Value) {
		if r.OnDisagree != nil {
			func() {
				defer func() {
					if recover() != nil {
						r.shadowErrors.Add(1)
					}
				}()
				r.OnDisagree(out.Primary, sh)
			}()
		}
	}
}
