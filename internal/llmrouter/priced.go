package llmrouter

import (
	"context"
	"errors"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

// pricedProvider gives an adapter Jarvis's price table and removes keys from its
// errors. Every optional interface the budget and the agent loop probe for is
// forwarded: a wrapper that hid one would silently change the reservation or the
// history the model is sent.
type pricedProvider struct {
	inner  llm.Provider
	prices budget.Prices
	scrub  func(string) string
}

var (
	_ budget.Pricer                  = (*pricedProvider)(nil)
	_ budget.MaxTokensReporter       = (*pricedProvider)(nil)
	_ budget.UnbilledRejector        = (*pricedProvider)(nil)
	_ budget.SearchBounder           = (*pricedProvider)(nil)
	_ transport.AttemptGatedProvider = (*pricedProvider)(nil)
	_ llm.ReasoningReplayer          = (*pricedProvider)(nil)
)

func (p *pricedProvider) Name() string { return p.inner.Name() }
func (p *pricedProvider) Capability(model string) (llm.Capability, bool) {
	return p.inner.Capability(model)
}
func (p *pricedProvider) PriceOf(string) (budget.Prices, bool) {
	return p.prices, p.prices.Validate() == nil
}

func (p *pricedProvider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	s, err := p.inner.Stream(ctx, req)
	if err != nil {
		return nil, p.clean(err)
	}
	return &scrubbedStream{Stream: s, clean: p.clean}, nil
}

func (p *pricedProvider) AttemptGateSupported() bool {
	g, ok := p.inner.(transport.AttemptGatedProvider)
	return ok && g.AttemptGateSupported()
}

func (p *pricedProvider) AppliedMaxTokens(req llm.Request) int {
	if r, ok := p.inner.(budget.MaxTokensReporter); ok {
		return r.AppliedMaxTokens(req)
	}
	if req.MaxTokens > 0 {
		return req.MaxTokens
	}
	c, _ := p.inner.Capability(req.Model)
	return c.MaxOutputTokens
}

func (p *pricedProvider) RejectionUnbilled(status int) bool {
	r, ok := p.inner.(budget.UnbilledRejector)
	return ok && r.RejectionUnbilled(status)
}

func (p *pricedProvider) MaxSearches(req llm.Request) int {
	if b, ok := p.inner.(budget.SearchBounder); ok {
		return b.MaxSearches(req)
	}
	return 0
}

func (p *pricedProvider) ReplayableOn(from, to string) bool {
	if r, ok := p.inner.(llm.ReasoningReplayer); ok {
		return r.ReplayableOn(from, to)
	}
	return from == to // Manvi's default for an adapter that does not say
}

func (p *pricedProvider) HostedFrame(req llm.Request) string { return llm.HostedFrameOf(p.inner, req) }

func (p *pricedProvider) clean(err error) error {
	if err == nil || p.scrub == nil {
		return err
	}
	if text := p.scrub(err.Error()); text != err.Error() {
		return &scrubbedError{text: text, err: err}
	}
	return err
}

// scrubbedError prints without the key and still answers errors.Is and
// errors.As. It has no Unwrap, so a printer that walks the chain stops here.
type scrubbedError struct {
	text string
	err  error
}

func (e *scrubbedError) Error() string        { return e.text }
func (e *scrubbedError) Is(target error) bool { return errors.Is(e.err, target) }
func (e *scrubbedError) As(target any) bool   { return errors.As(e.err, target) }

type scrubbedStream struct {
	llm.Stream
	clean func(error) error
}

func (s *scrubbedStream) Next() (llm.Chunk, error) {
	c, err := s.Stream.Next()
	return c, s.clean(err)
}

func (s *scrubbedStream) Response() (llm.Response, error) {
	r, err := s.Stream.Response()
	return r, s.clean(err)
}

// UsageSoFar lets the budget settle a stream that was cut short.
func (s *scrubbedStream) UsageSoFar() (llm.Usage, bool) {
	if r, ok := s.Stream.(llm.UsageReporter); ok {
		return r.UsageSoFar()
	}
	return llm.Usage{}, false
}
