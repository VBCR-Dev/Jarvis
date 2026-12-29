package llmadapter

import (
	"context"
	"io"
	"net/http"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/gemini"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

// GeminiAdapter wraps Manvi's direct-HTTP Gemini adapter with scrubbed error
// reporting and custom base URL support.
type GeminiAdapter struct {
	inner   *gemini.Adapter
	scrub   func(string) string
	baseURL string
}

var (
	_ llm.Provider                   = (*GeminiAdapter)(nil)
	_ transport.AttemptGatedProvider = (*GeminiAdapter)(nil)
	_ budget.UnbilledRejector        = (*GeminiAdapter)(nil)
)

// NewGeminiAdapter builds a GeminiAdapter using Manvi's direct-HTTP gemini.Adapter.
func NewGeminiAdapter(baseURL string, resolve func() (credentials.Secret, error), scrub func(string) string) *GeminiAdapter {
	inner := gemini.New(baseURL, resolve)
	if IsLoopbackURL(baseURL) {
		inner.SetResponseHeaderTimeout(LocalReadTimeout)
	}
	return &GeminiAdapter{
		inner:   inner,
		scrub:   scrub,
		baseURL: baseURL,
	}
}

func (a *GeminiAdapter) Name() string { return VendorGemini }

func (a *GeminiAdapter) Capability(model string) (llm.Capability, bool) {
	if cap, ok := a.inner.Capability(model); ok {
		return cap, true
	}
	if model == "" {
		return llm.Capability{}, false
	}
	return llm.Capability{
		Provider:          VendorGemini,
		Model:             model,
		ContextWindow:     1_000_000,
		MaxOutputTokens:   65_536,
		SupportsTools:     true,
		SupportsStreaming: true,
		SupportsImages:    true,
		SupportsReasoning: true,
		EffortLevels:      []string{"low", "medium", "high"},
	}, true
}

func (a *GeminiAdapter) AttemptGateSupported() bool { return a.inner.AttemptGateSupported() }

func (a *GeminiAdapter) RejectionUnbilled(status int) bool { return a.inner.RejectionUnbilled(status) }

func (a *GeminiAdapter) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	s, err := a.inner.Stream(ctx, req)
	if err != nil {
		return nil, ScrubError(err, a.scrub)
	}
	return &scrubbedStream{inner: s, scrub: a.scrub}, nil
}

// scrubbedStream wraps an llm.Stream so stream and settlement errors never leak secrets.
type scrubbedStream struct {
	inner llm.Stream
	scrub func(string) string
}

func (s *scrubbedStream) Next() (llm.Chunk, error) {
	ch, err := s.inner.Next()
	if err != nil && err != io.EOF {
		return ch, ScrubError(err, s.scrub)
	}
	return ch, err
}

func (s *scrubbedStream) Response() (llm.Response, error) {
	resp, err := s.inner.Response()
	if err != nil {
		return resp, ScrubError(err, s.scrub)
	}
	return resp, nil
}

func (s *scrubbedStream) Close() error {
	return ScrubError(s.inner.Close(), s.scrub)
}

func rejectionUnbilled(status int) bool {
	switch status {
	case http.StatusBadRequest,
		http.StatusUnauthorized,
		http.StatusPaymentRequired,
		http.StatusForbidden,
		http.StatusNotFound,
		http.StatusRequestEntityTooLarge,
		http.StatusTooManyRequests,
		http.StatusServiceUnavailable:
		return true
	}
	return false
}
