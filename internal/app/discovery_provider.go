package app

import (
	"cmp"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/bharathvbcr/Jarvis/internal/llmrouter"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
)

const (
	DiscoveryProviderGemini  = "gemini"
	DiscoveryProviderFixture = llmrouter.Fixture
	// DiscoveryProviderStreamFixture replays recorded text chunks, so line
	// commands run without a model.
	DiscoveryProviderStreamFixture = llmrouter.StreamFixture
	// discoveryProviderCatalog marks a run answered by an approved catalog
	// capability, without a model.
	discoveryProviderCatalog = "catalog"
	// discoveryProviderFastPath marks a run whose task was one plain command,
	// carried out without a planner.
	discoveryProviderFastPath = "fast-path"
	DiscoveryEvidenceLive     = "live"
	DiscoveryEvidenceNotLive  = "not live"
)

// defaultDiscoveryFixture is the recorded tool transcript used by --provider
// fixture. It is shaped like Manvi's Gemini mock-wire / replay fixtures: ordered
// model turns with tool calls, so the discovery loop can be exercised without
// GEMINI_API_KEY.
//
// It is embedded rather than located at runtime. Deriving the path from
// runtime.Caller worked under `go test` but not in the shipped binary, which is
// built with -trimpath: the recorded file name is then the module-relative path,
// and joining it to the working directory names a file that does not exist.
//
//go:embed testdata/discovery/balance-tool-transcript.json
var defaultDiscoveryFixture []byte

const defaultDiscoveryFixtureName = "embedded:balance-tool-transcript.json"

//go:embed testdata/discovery/balance-stream-lines.json
var defaultStreamingDiscoveryFixture []byte

const maxStreamFixtureBytes = 8 << 20

const defaultStreamingDiscoveryFixtureName = "embedded:balance-stream-lines.json"

func discoveryEvidenceClass(provider string) string {
	if llmrouter.IsFixture(provider) {
		return DiscoveryEvidenceNotLive
	}
	return DiscoveryEvidenceLive
}

func discoveryLive(provider string) bool {
	return provider != "" && !llmrouter.IsFixture(provider)
}

// resolveDiscoveryFixture validates an explicitly supplied fixture path. An
// empty path means the embedded transcript, which needs no resolution.
func resolveDiscoveryFixture(path string) (string, error) {
	if path == "" {
		return "", errors.New("fixture path unavailable")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(abs); err != nil {
		return "", fmt.Errorf("discovery fixture: %w", err)
	}
	return abs, nil
}

// plannerProvider is the model a discovery run talks to, and how the evidence
// names it.
type plannerProvider struct {
	Provider      llm.Provider
	Fixture       string
	PriceRevision string
}

// openPlannerProvider opens the planner's model, or the replay transcript. The
// fixture needs no key and spends nothing.
func openPlannerProvider(cfg PlannerConfig, fixturePath string, creds *credentials.Resolver, auth budget.Authorizer, clean func(string) string) (plannerProvider, error) {
	if !llmrouter.IsFixture(cfg.Provider) {
		opened, err := llmrouter.Open(cfg.target(), creds, auth, clean)
		if err != nil {
			return plannerProvider{}, err
		}
		return plannerProvider{Provider: opened.Provider, PriceRevision: opened.PriceRevision}, nil
	}
	if cfg.Provider == DiscoveryProviderStreamFixture || strings.HasSuffix(strings.ToLower(fixturePath), ".lines") {
		return openStreamFixture(fixturePath)
	}
	if fixturePath == "" {
		inner, err := replay.Decode(defaultDiscoveryFixture, defaultDiscoveryFixtureName)
		if err != nil {
			return plannerProvider{}, err
		}
		return plannerProvider{Provider: inner, Fixture: defaultDiscoveryFixtureName, PriceRevision: llmrouter.FixturePriceRevision}, nil
	}
	path, err := resolveDiscoveryFixture(fixturePath)
	if err != nil {
		return plannerProvider{}, err
	}
	inner, err := replay.Load(path)
	if err != nil {
		return plannerProvider{}, err
	}
	return plannerProvider{Provider: inner, Fixture: path, PriceRevision: llmrouter.FixturePriceRevision}, nil
}

func openStreamFixture(path string) (plannerProvider, error) {
	raw, name := defaultStreamingDiscoveryFixture, defaultStreamingDiscoveryFixtureName
	if path != "" {
		resolved, err := resolveDiscoveryFixture(path)
		if err != nil {
			return plannerProvider{}, err
		}
		if raw, err = readBounded(resolved, maxStreamFixtureBytes); err != nil {
			return plannerProvider{}, fmt.Errorf("stream fixture: %w", err)
		}
		name = resolved
	}
	inner, err := DecodeStreamLineFixture(raw, name)
	if err != nil {
		return plannerProvider{}, err
	}
	return plannerProvider{Provider: inner, Fixture: name, PriceRevision: llmrouter.FixturePriceRevision}, nil
}

// openEscalationProvider opens an isolated llm.Provider for planner escalation
// with its own budget authorizer and cache partition. Returns zero value and
// nil error when cfg is nil.
func openEscalationProvider(cfg *PlannerConfig, creds *credentials.Resolver, auth budget.Authorizer, clean func(string) string) (plannerProvider, error) {
	if cfg == nil {
		return plannerProvider{}, nil
	}
	return openPlannerProvider(*cfg, "", creds, auth, clean)
}

// discoveryEscalationPromptCacheKey isolates prompt cache partitions between
// the primary planner and the escalation target.
func discoveryEscalationPromptCacheKey(runID, provider, model string) string {
	base := "jarvis:discovery:escalation:" + DiscoveryPromptRevision
	if provider != "" || model != "" {
		base += ":" + provider + ":" + model
	}
	if runID != "" {
		base += ":" + runID
	}
	return base
}

// planner is the planner configuration for one request: the profile's, with the
// request's provider, model and base URL applied.
func (a *App) planner(req DiscoveryRequest) (PlannerConfig, error) {
	cfg := a.ModelProfile().Planner
	target, err := overrideTarget(cfg.target(), req.Provider, req.Model, req.BaseURL)
	if err != nil {
		return PlannerConfig{}, err
	}
	cfg = cfg.withTarget(target)
	if llmrouter.IsFixture(cfg.Provider) {
		if req.BaseURL != "" {
			return PlannerConfig{}, errors.New("base_url does not apply to the fixture provider")
		}
		if req.Provider != "" && cfg.Escalation != nil && !llmrouter.IsFixture(cfg.Escalation.Provider) {
			cfg.Escalation = nil
		}
	} else {
		if req.Fixture != "" {
			return PlannerConfig{}, errors.New("fixture requires provider fixture or stream-fixture")
		}
		if t, err := target.Normalize(); err == nil && llmrouter.PriceOf(t).ZeroCost {
			cfg.DailyCapUSD = 0 // the profile's cap was for the model this replaces
		}
	}
	return cfg.normalizeAndValidate()
}

// StreamLineTurn is one recorded streamed-line planner turn.
type StreamLineTurn struct {
	Chunks       []string  `json:"chunks"`
	Usage        llm.Usage `json:"usage,omitempty"`
	DropAfterIdx int       `json:"drop_after_idx,omitempty"`
	DropErr      string    `json:"drop_err,omitempty"`
	// StopReason is how the answer ended; empty means the model ended it.
	StopReason llm.StopReason `json:"stop_reason,omitempty"`
}

// StreamLineFixture is a recorded streaming-line discovery fixture.
type StreamLineFixture struct {
	Provider string           `json:"provider"`
	Models   []string         `json:"models,omitempty"`
	Turns    []StreamLineTurn `json:"turns"`
}

// StreamLineReplayProvider replays chunked text streams over llm.Provider so
// the streaming LineParser loop can be exercised deterministically offline.
type StreamLineReplayProvider struct {
	mu       sync.Mutex
	fixture  StreamLineFixture
	cursor   int
	requests []llm.Request
	// OnChunkYielded is an optional test hook called as each chunk is returned.
	OnChunkYielded func(turnIdx, chunkIdx int, chunk string)
}

// NewStreamLineReplayProvider constructs a deterministic streaming-line replay
// provider.
func NewStreamLineReplayProvider(f StreamLineFixture) *StreamLineReplayProvider {
	if f.Provider == "" {
		f.Provider = DiscoveryProviderStreamFixture
	}
	if len(f.Models) == 0 {
		f.Models = []string{DiscoveryModel}
	}
	return &StreamLineReplayProvider{fixture: f}
}

// DecodeStreamLineFixture decodes either a JSON StreamLineFixture or a plain
// newline-delimited command script into a StreamLineReplayProvider.
func DecodeStreamLineFixture(raw []byte, source string) (*StreamLineReplayProvider, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return nil, fmt.Errorf("stream fixture %s: empty", source)
	}
	if strings.HasPrefix(trimmed, "{") {
		var f StreamLineFixture
		if err := json.Unmarshal(raw, &f); err != nil {
			return nil, fmt.Errorf("stream fixture %s: %w", source, err)
		}
		if len(f.Turns) == 0 {
			return nil, fmt.Errorf("stream fixture %s: no turns", source)
		}
		return NewStreamLineReplayProvider(f), nil
	}
	// Plain text .lines fixture: split into individual line chunks.
	lines := strings.Split(string(raw), "\n")
	chunks := make([]string, 0, len(lines))
	for i, line := range lines {
		if i < len(lines)-1 {
			chunks = append(chunks, line+"\n")
		} else if line != "" {
			chunks = append(chunks, line)
		}
	}
	return NewStreamLineReplayProvider(StreamLineFixture{
		Provider: DiscoveryProviderStreamFixture,
		Turns:    []StreamLineTurn{{Chunks: chunks}},
	}), nil
}

func (p *StreamLineReplayProvider) Name() string { return p.fixture.Provider }

func (p *StreamLineReplayProvider) Capability(model string) (llm.Capability, bool) {
	for _, m := range p.fixture.Models {
		if m == model {
			return llm.Capability{
				Provider:          p.Name(),
				Model:             model,
				ContextWindow:     200000,
				MaxOutputTokens:   8192,
				SupportsTools:     true,
				SupportsStreaming: true,
				SupportsImages:    true,
			}, true
		}
	}
	return llm.Capability{}, false
}

func (p *StreamLineReplayProvider) Requests() []llm.Request {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]llm.Request, len(p.requests))
	copy(out, p.requests)
	return out
}

func (p *StreamLineReplayProvider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if p.cursor >= len(p.fixture.Turns) {
		return nil, fmt.Errorf("stream-fixture: exhausted after %d turn(s)", len(p.fixture.Turns))
	}
	turnIdx := p.cursor
	turn := p.fixture.Turns[p.cursor]
	p.cursor++
	p.requests = append(p.requests, req)
	return &streamLineReplayStream{
		ctx:            ctx,
		provider:       p.Name(),
		model:          req.Model,
		turnIdx:        turnIdx,
		turn:           turn,
		onChunkYielded: p.OnChunkYielded,
	}, nil
}

type streamLineReplayStream struct {
	ctx            context.Context
	provider       string
	model          string
	turnIdx        int
	turn           StreamLineTurn
	cursor         int
	done           bool
	closed         bool
	accumulated    strings.Builder
	onChunkYielded func(turnIdx, chunkIdx int, chunk string)
}

func (s *streamLineReplayStream) Next() (llm.Chunk, error) {
	if s.ctx != nil {
		if err := s.ctx.Err(); err != nil {
			return llm.Chunk{}, err
		}
	}
	if s.closed {
		return llm.Chunk{}, errors.New("stream-fixture: stream closed")
	}
	if s.turn.DropErr != "" && s.cursor == s.turn.DropAfterIdx {
		return llm.Chunk{}, errors.New(s.turn.DropErr)
	}
	if s.cursor >= len(s.turn.Chunks) {
		s.done = true
		return llm.Chunk{}, io.EOF
	}
	idx := s.cursor
	text := s.turn.Chunks[idx]
	s.cursor++
	s.accumulated.WriteString(text)
	if s.onChunkYielded != nil {
		s.onChunkYielded(s.turnIdx, idx, text)
	}
	return llm.Chunk{
		Kind:       llm.ChunkText,
		BlockIndex: 0,
		Text:       text,
	}, nil
}

func (s *streamLineReplayStream) Response() (llm.Response, error) {
	if !s.done {
		return llm.Response{}, errors.New("stream-fixture: Response called before EOF")
	}
	return llm.Response{
		Message: llm.Message{
			Role:       llm.RoleAssistant,
			Content:    []llm.ContentBlock{llm.TextBlock{Text: s.accumulated.String()}},
			Provenance: &llm.AssistantProvenance{Provider: s.provider, Model: s.model},
		},
		StopReason: cmp.Or(s.turn.StopReason, llm.StopEndTurn),
		Usage:      s.turn.Usage,
	}, nil
}

func (s *streamLineReplayStream) Close() error {
	s.closed = true
	return nil
}
