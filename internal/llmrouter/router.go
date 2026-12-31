// Package llmrouter is Jarvis's one model-provider layer. Both model roles
// (the discovery planner and the assisted-recovery decider) name what they want
// as a Target, and Open turns it into a priced, attempt-gated llm.Provider that
// can only send a key to the host the key belongs to.
//
// Gemini, Anthropic and Bedrock use Manvi's adapters. Every OpenAI-compatible
// server uses the adapter in vision.go, because Manvi's own refuses the image
// blocks both roles send.
package llmrouter

import (
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/anthropic"
	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/gemini"
	"github.com/bharathvbcr/Manvi/manvi/llm/xai"
)

// Provider names accepted in a profile, a flag or a request.
const (
	Gemini       = "gemini"
	Anthropic    = "anthropic"
	Bedrock      = "bedrock"
	OpenAI       = "openai"
	XAI          = "xai"
	OpenRouter   = "openrouter"
	OpenAICompat = "openaicompat"
	Local        = "local"
	Ollama       = "ollama"
	LMStudio     = "lmstudio"
	VLLM         = "vllm"
	Fixture      = "fixture"
	// StreamFixture replays recorded text chunks instead of tool calls.
	StreamFixture = "stream-fixture"

	// DefaultModel is the model both roles use when nothing is configured.
	DefaultModel = "gemini-3.8-flash"
)

// IsFixture reports a provider that replays a recording: no key, no spend, and
// no live evidence.
func IsFixture(provider string) bool { return provider == Fixture || provider == StreamFixture }

type spec struct {
	label    string
	model    string // default model; empty means the operator must name one
	endpoint string // default endpoint; empty means the operator must name one
	envVars  []string
	local    bool // may only run on loopback, needs no key
}

var specs = map[string]spec{
	Gemini:       {label: "Gemini", model: DefaultModel, endpoint: "https://generativelanguage.googleapis.com/v1beta", envVars: []string{"GEMINI_API_KEY", "GOOGLE_API_KEY"}},
	Anthropic:    {label: "Anthropic", model: "claude-sonnet-5-5", endpoint: "https://api.anthropic.com", envVars: []string{"ANTHROPIC_API_KEY"}},
	Bedrock:      {label: "Amazon Bedrock", model: "anthropic.claude-sonnet-5-5", envVars: []string{"AWS_BEARER_TOKEN_BEDROCK", "AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY", "AWS_PROFILE"}},
	OpenAI:       {label: "OpenAI", model: "gpt-4.1", endpoint: "https://api.openai.com/v1", envVars: []string{"OPENAI_API_KEY"}},
	XAI:          {label: "xAI", model: "grok-4.6", endpoint: "https://api.x.ai/v1", envVars: []string{"XAI_API_KEY", "GROK_API_KEY"}},
	OpenRouter:   {label: "OpenRouter", model: "google/gemini-3.8-flash", endpoint: "https://openrouter.ai/api/v1", envVars: []string{"OPENROUTER_API_KEY"}},
	OpenAICompat: {label: "OpenAI-compatible"},
	Local:        {label: "Local model", endpoint: "http://127.0.0.1:8000/v1", envVars: []string{"LOCAL_API_KEY"}, local: true},
	Ollama:       {label: "Ollama", endpoint: "http://127.0.0.1:11434/v1", envVars: []string{"LOCAL_API_KEY"}, local: true},
	LMStudio:     {label: "LM Studio", endpoint: "http://127.0.0.1:1234/v1", envVars: []string{"LOCAL_API_KEY"}, local: true},
	VLLM:         {label: "vLLM", endpoint: "http://127.0.0.1:8000/v1", envVars: []string{"LOCAL_API_KEY"}, local: true},
}

// Providers lists every live provider name in a stable order.
func Providers() []string {
	return []string{Gemini, Anthropic, Bedrock, OpenAI, XAI, OpenRouter, OpenAICompat, Local, Ollama, LMStudio, VLLM}
}

// Known reports whether name is a live provider.
func Known(name string) bool { _, ok := specs[name]; return ok }

// IsLocal reports whether name is one of the loopback-only model servers.
func IsLocal(name string) bool { return specs[name].local }

// Label is the provider's name as shown to a person.
func Label(name string) string {
	if s, ok := specs[name]; ok {
		return s.label
	}
	return name
}

// EnvHint names the environment variables that can supply name's key.
func EnvHint(name string) string { return strings.Join(specs[name].envVars, " or ") }

// ParseProvider splits "provider" or "provider:model". The model may itself
// contain colons ("ollama:qwen2.5-vl:7b"). An empty string returns two empty
// strings, which callers read as "use the profile".
func ParseProvider(raw string) (provider, model string, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", nil
	}
	provider, model, hasModel := strings.Cut(raw, ":")
	provider = strings.ToLower(strings.TrimSpace(provider))
	model = strings.TrimSpace(model)
	if provider == "openai-compatible" {
		provider = OpenAICompat
	}
	if !IsFixture(provider) && !Known(provider) {
		return "", "", fmt.Errorf("provider must be one of %s, %s or %s", strings.Join(Providers(), ", "), Fixture, StreamFixture)
	}
	if hasModel && model == "" {
		return "", "", fmt.Errorf("provider %q has a trailing colon but no model", provider)
	}
	return provider, model, nil
}

// Target names one model on one server.
type Target struct {
	Provider         string
	Model            string
	Endpoint         string
	Region           string
	KeyEnv           string
	InputUSDPerMTok  float64
	OutputUSDPerMTok float64
	ContextWindow    int
	MaxOutputTokens  int
}

const (
	defaultContextWindow   = 128_000
	defaultMaxOutputTokens = 32_768
	maxContextWindow       = 10_000_000
)

// Normalize fills the defaults and refuses a target that could not be called
// safely: an unknown provider or model, an endpoint its key may not go to, or
// rates that would make the budget wrong.
func (t Target) Normalize() (Target, error) {
	provider, model, err := ParseProvider(t.Provider)
	if err != nil {
		return Target{}, err
	}
	if provider == "" {
		provider = Gemini
	}
	if IsFixture(provider) {
		return Target{}, errors.New("a fixture provider replays a transcript and is not a live model")
	}
	s := specs[provider]
	t.Provider = provider
	if m := strings.TrimSpace(t.Model); m != "" {
		model = m
	}
	if model == "" {
		model = s.model
	}
	if model == "" {
		return Target{}, fmt.Errorf("model is required for provider %q", provider)
	}
	if len(model) > 256 || strings.ContainsFunc(model, func(r rune) bool { return r <= ' ' || r == 0x7f }) {
		return Target{}, errors.New("model name must be at most 256 characters without spaces or control characters")
	}
	t.Model = model
	t.Region = strings.TrimSpace(t.Region)
	if provider == Bedrock {
		if t.Region != "" && !bedrock.IsValidRegion(t.Region) {
			return Target{}, fmt.Errorf("invalid AWS region %q", t.Region)
		}
	} else if t.Region != "" {
		return Target{}, fmt.Errorf("region is only valid for %s", Bedrock)
	}
	if strings.TrimSpace(t.Endpoint) == "" {
		if s.endpoint == "" && provider != Bedrock {
			return Target{}, fmt.Errorf("endpoint is required for provider %q", provider)
		}
		t.Endpoint = s.endpoint
	} else {
		u, err := ParseEndpoint(t.Endpoint)
		if err != nil {
			return Target{}, err
		}
		if u.RawQuery != "" || u.ForceQuery {
			return Target{}, errors.New("endpoint must not contain a query string")
		}
		if s.local && !IsLoopbackHost(u.Hostname()) {
			return Target{}, fmt.Errorf("provider %q only serves loopback endpoints; use %s for a remote server", provider, OpenAICompat)
		}
		if provider == Bedrock && !isBedrockHost(u) {
			return Target{}, errors.New("a bedrock endpoint must be an https bedrock-runtime host on amazonaws.com")
		}
		t.Endpoint = strings.TrimRight(u.String(), "/")
	}
	if err := ValidateKeyEnv(t.KeyEnv, provider, t.Endpoint); err != nil {
		return Target{}, err
	}
	if provider == Bedrock && t.KeyEnv != "" && t.KeyEnv != "AWS_BEARER_TOKEN_BEDROCK" {
		return Target{}, errors.New("bedrock reads the standard AWS variables; key_env may only name AWS_BEARER_TOKEN_BEDROCK")
	}
	if err := validateRates(t.InputUSDPerMTok, t.OutputUSDPerMTok); err != nil {
		return Target{}, err
	}
	if t.ContextWindow < 0 || t.ContextWindow > maxContextWindow || t.MaxOutputTokens < 0 || t.MaxOutputTokens > maxContextWindow {
		return Target{}, fmt.Errorf("context_window and max_output_tokens must be within [0, %d]", maxContextWindow)
	}
	if (t.ContextWindow > 0 || t.MaxOutputTokens > 0) && !usesVisionAdapter(provider) {
		return Target{}, fmt.Errorf("context_window and max_output_tokens apply to OpenAI-compatible servers; %s publishes its own limits", s.label)
	}
	if err := checkCatalogue(provider, model); err != nil {
		return Target{}, err
	}
	return t, nil
}

func usesVisionAdapter(provider string) bool {
	switch provider {
	case Gemini, Anthropic, Bedrock:
		return false
	default:
		return true
	}
}

// checkCatalogue refuses, before a run starts, a model Manvi's adapter would
// refuse on the first request. Both roles need tools and images.
func checkCatalogue(provider, model string) error {
	var c llm.Capability
	var ok bool
	switch provider {
	case Gemini:
		c, ok = gemini.Capability(model)
	case Anthropic:
		c, ok = anthropic.Capability(model)
	case Bedrock:
		c, ok = bedrock.Capability(model)
	default:
		return nil
	}
	if !ok {
		return fmt.Errorf("unknown %s model %q", Label(provider), model)
	}
	if !c.SupportsTools || !c.SupportsImages {
		return fmt.Errorf("%s model %q does not accept both tools and images, which discovery and assisted recovery need", Label(provider), model)
	}
	return nil
}

func validateRates(in, out float64) error {
	for _, r := range []struct {
		name string
		v    float64
	}{{"input_usd_per_mtok", in}, {"output_usd_per_mtok", out}} {
		if math.IsNaN(r.v) || math.IsInf(r.v, 0) || r.v < 0 || r.v > 1000 {
			return fmt.Errorf("%s must be within [0, 1000]", r.name)
		}
		if r.v > 0 && r.v < 0.001 {
			return fmt.Errorf("%s must be at least 0.001 when set", r.name)
		}
	}
	if (in > 0) != (out > 0) {
		return errors.New("input_usd_per_mtok and output_usd_per_mtok must be set together")
	}
	return nil
}

// Opened is a ready provider and the identity recorded in the evidence.
type Opened struct {
	Provider      llm.Provider
	Target        Target
	PriceRevision string
	ZeroCost      bool
}

// Open builds the provider for t. Requests are reserved and settled through
// auth unless the target is a zero-cost local server; a billable target with no
// authorizer is refused rather than run unmetered.
func Open(t Target, creds *credentials.Resolver, auth budget.Authorizer, scrub func(string) string) (Opened, error) {
	t, err := t.Normalize()
	if err != nil {
		return Opened{}, err
	}
	price := PriceOf(t)
	if !price.ZeroCost && auth == nil {
		return Opened{}, fmt.Errorf("%s requires a budget ledger", Label(t.Provider))
	}
	resolve := func() (credentials.Secret, error) { return Credential(creds, t) }
	var inner llm.Provider
	switch t.Provider {
	case Gemini:
		inner = gemini.New(t.Endpoint, resolve)
	case Anthropic:
		inner = anthropic.New(t.Endpoint, resolve)
	case Bedrock:
		inner = bedrock.New(bedrock.Config{Region: t.Region, Endpoint: t.Endpoint, Resolver: creds}, resolve)
	default:
		inner = newVisionAdapter(t, resolve)
	}
	priced := &pricedProvider{inner: inner, prices: price.Prices, scrub: scrub}
	out := Opened{Target: t, PriceRevision: price.Revision, ZeroCost: price.ZeroCost, Provider: priced}
	if !price.ZeroCost {
		// The target's own price, ahead of any policy the ledger carries: the
		// ledger is shared by every vendor and only knows a model's name.
		metered := &budget.Provider{Inner: priced, Authorizer: auth, PricePolicy: budget.FixedPricePolicy(price.Prices)}
		if ledger, ok := auth.(*budget.Ledger); ok {
			metered.Authorizer, metered.Ledger = nil, ledger
		}
		out.Provider = metered
	}
	return out, nil
}

// Price is what a target costs and which table said so.
type Price struct {
	Prices   budget.Prices
	Revision string
	ZeroCost bool
}

// Price table revisions recorded in the evidence.
const (
	GeminiPriceRevision  = "google-standard-2027-conservative-cached-2026-12-30"
	CatalogPriceRevision = "manvi-pricing-catalog-v1"
	CustomPriceRevision  = "profile-custom-pricing"
	CeilingPriceRevision = "jarvis-unknown-model-ceiling-v1"
	LocalPriceRevision   = "local-zero-cost"
	FixturePriceRevision = "fixture-zero-cost"
)

// GeminiPrices are the conservative campaign rates in nano-USD per token.
// Cached input is charged at a quarter of the input rate, which is still above
// Google's list price for the models served here (PriceOf takes the dearer), and
// reasoning is added on top of output, so a charge can only be over-stated.
var GeminiPrices = budget.Prices{Rates: budget.Rates{Input: 1500, Output: 7500, CacheWrite: 1500, CacheRead: 375}}

// ceilingPrices apply to a billable model no table prices: the highest rates in
// Manvi's catalogue. A wrong guess then ends a campaign early instead of
// overspending it.
var ceilingPrices = func() budget.Prices {
	p := budget.Prices{Rates: budget.Rates{Input: 15000, Output: 75000, CacheWrite: 18750, CacheRead: 15000}}
	if cat, err := budget.DefaultCatalog(); err == nil {
		for _, m := range cat.Models {
			p.Rates = maxRates(p.Rates, worstRates(m.Prices()))
		}
	}
	return p
}()

func maxRates(a, b budget.Rates) budget.Rates {
	a.Input = max(a.Input, b.Input)
	a.Output = max(a.Output, b.Output)
	a.CacheWrite = max(a.CacheWrite, b.CacheWrite)
	a.CacheRead = max(a.CacheRead, b.CacheRead)
	return a
}

func worstRates(p budget.Prices) budget.Rates { return maxRates(p.Rates, p.LongRates) }

// LedgerPricePolicy prices a provider that spends from a shared ledger without
// going through Open. The ledger sees a model name and not its vendor, so a
// Gemini model gets the conservative Gemini rates and anything else the ceiling.
func LedgerPricePolicy() budget.PricePolicy {
	return budget.PricePolicyFunc(func(model string) (budget.Prices, bool) {
		if _, ok := gemini.PriceOf(model); ok {
			return PriceOf(Target{Provider: Gemini, Model: model}).Prices, true
		}
		return ceilingPrices, true
	})
}

// PriceOf returns the price of a normalized target. It never falls back to a
// cheap table: a model nobody priced is charged at the ceiling.
func PriceOf(t Target) Price {
	if t.Endpoint == "" {
		t.Endpoint = specs[t.Provider].endpoint
	}
	if t.InputUSDPerMTok > 0 && t.OutputUSDPerMTok > 0 {
		in, out := int64(math.Ceil(t.InputUSDPerMTok*1000)), int64(math.Ceil(t.OutputUSDPerMTok*1000))
		return Price{Prices: budget.Prices{Rates: budget.Rates{Input: in, Output: out, CacheWrite: in, CacheRead: in}}, Revision: CustomPriceRevision}
	}
	// A loopback openaicompat server that takes a key of its own may be a gateway
	// to a billed vendor, so only an unkeyed one is known to be free.
	if IsLoopbackEndpoint(t.Endpoint) && (IsLocal(t.Provider) || t.Provider == OpenAICompat && t.KeyEnv == "") {
		return Price{Revision: LocalPriceRevision, ZeroCost: true}
	}
	if t.Provider == Gemini {
		p := GeminiPrices
		if listed, ok := gemini.PriceOf(t.Model); ok {
			p.Rates = maxRates(p.Rates, worstRates(listed))
		}
		return Price{Prices: p, Revision: GeminiPriceRevision}
	}
	provider, model := t.Provider, t.Model
	routed := false
	if provider == OpenRouter {
		if vendor, name, ok := strings.Cut(model, "/"); ok {
			// A variant can add to the vendor's price (":online" bills searches),
			// so only those known not to keep the table's price.
			name, variant, _ := strings.Cut(name, ":")
			if variant != "" && variant != "free" && variant != "floor" {
				vendor = ""
			}
			switch vendor {
			case "google":
				provider = Gemini
			case "x-ai":
				provider = XAI
			case "anthropic", "openai":
				provider = vendor
			}
			model, routed = name, provider != OpenRouter
		}
	}
	var p budget.Prices
	var ok bool
	switch provider {
	case Gemini:
		if p, ok = gemini.PriceOf(model); ok {
			p.Rates = maxRates(GeminiPrices.Rates, worstRates(p))
			p.LongPromptAbove, p.LongRates = 0, budget.Rates{}
		}
	case Anthropic:
		p, ok = anthropic.PriceOf(model)
	case Bedrock:
		p, ok = bedrock.PriceOf(model)
	case XAI:
		p, ok = xai.PriceOf(model)
	case OpenAI:
		if cat, err := budget.DefaultCatalog(); err == nil {
			p, ok = cat.PricesForProvider(OpenAI, nil)[model]
		}
	}
	if !ok || p.Validate() != nil {
		return Price{Prices: ceilingPrices, Revision: CeilingPriceRevision}
	}
	if routed {
		// OpenRouter adds a platform fee to the vendor's list price.
		r := worstRates(p)
		for _, v := range []*int64{&r.Input, &r.Output, &r.CacheWrite, &r.CacheRead} {
			*v = (*v*11 + 9) / 10
		}
		p = budget.Prices{Rates: r}
	}
	return Price{Prices: p, Revision: CatalogPriceRevision}
}

// slotFor names the credential slot whose key may travel to provider at
// endpoint. A vendor's own slot answers only for that vendor's own host; every
// other host has a slot of its own.
func slotFor(provider, endpoint string) string {
	if provider == Bedrock {
		return Bedrock
	}
	if IsLocal(provider) && IsLoopbackEndpoint(endpoint) {
		return Local
	}
	if canonicalHost(provider, endpoint) {
		return provider
	}
	return provider + "@" + hostPort(endpoint)
}

// RegisterCredentials adds Jarvis's requirements to a resolver. Manvi lets the
// local slot borrow OPENAI_API_KEY; Jarvis does not, so a hosted vendor's key is
// never sent to a local server.
func RegisterCredentials(r *credentials.Resolver) {
	for _, name := range []string{OpenAI, OpenRouter, XAI} {
		r.Require(credentials.Requirement{Provider: name, EnvVars: specs[name].envVars})
	}
	r.Require(credentials.Requirement{Provider: Local, EnvVars: []string{"LOCAL_API_KEY"}, Optional: true})
}

// SetKey stores key for provider in memory, bound to endpoint's host. An empty
// endpoint means the vendor's own host; a provider with no host of its own then
// has nothing to bind the key to, and is refused.
func SetKey(r *credentials.Resolver, provider, endpoint, key string) (string, error) {
	if !Known(provider) {
		return "", fmt.Errorf("unsupported credential provider %q", provider)
	}
	if endpoint == "" {
		endpoint = specs[provider].endpoint
		if endpoint == "" && provider != Bedrock {
			return "", fmt.Errorf("%s has no host of its own: give the endpoint this key is for", Label(provider))
		}
	} else {
		u, err := ParseEndpoint(endpoint)
		if err != nil {
			return "", err
		}
		if IsLocal(provider) && !IsLoopbackHost(u.Hostname()) {
			return "", fmt.Errorf("provider %q only serves loopback endpoints", provider)
		}
		if provider == Bedrock && !isBedrockHost(u) {
			return "", errors.New("a bedrock key can only be bound to a bedrock-runtime host on amazonaws.com")
		}
		endpoint = u.String()
	}
	if len(key) < 16 || len(key) > 4096 || strings.ContainsFunc(key, func(c rune) bool { return c <= ' ' || c > '~' }) {
		return "", errors.New("credential length is invalid or it contains whitespace or control characters")
	}
	secret := credentials.NewSecret(key, "workbench-memory")
	if provider == Bedrock {
		// A pasted Bedrock key is a bearer token; under its own variable name the
		// adapter sends it as one instead of trying to sign with it.
		r.SetVar(Bedrock, "AWS_BEARER_TOKEN_BEDROCK", credentials.NewSecret(key, "AWS_BEARER_TOKEN_BEDROCK"))
		_, err := r.Resolve(Bedrock)
		return Bedrock, err
	}
	slot := slotFor(provider, endpoint)
	if slot != provider && slot != Local {
		r.Require(credentials.Requirement{Provider: slot, Optional: true})
	}
	r.Set(slot, secret)
	_, err := r.Resolve(slot)
	return slot, err
}

// ErrNoCredential reports a target whose key is not configured.
var ErrNoCredential = errors.New("credential unavailable")

// Credential returns the key bound to t's host. A loopback server may have none,
// which is a Secret that is not Present; for any other host that is an error.
func Credential(r *credentials.Resolver, t Target) (credentials.Secret, error) {
	if t.Endpoint == "" {
		t.Endpoint = specs[t.Provider].endpoint
	}
	optional := t.Provider != Bedrock && IsLoopbackEndpoint(t.Endpoint)
	if t.KeyEnv != "" {
		if err := ValidateKeyEnv(t.KeyEnv, t.Provider, t.Endpoint); err != nil {
			return credentials.Secret{}, err
		}
		raw := strings.TrimSpace(os.Getenv(t.KeyEnv))
		if raw == "" {
			return credentials.Secret{}, fmt.Errorf("%s %w: %s is not set", Label(t.Provider), ErrNoCredential, t.KeyEnv)
		}
		if strings.ContainsAny(raw, "\r\n") {
			return credentials.Secret{}, fmt.Errorf("credential in %s contains line breaks", t.KeyEnv)
		}
		return credentials.NewSecret(raw, t.KeyEnv), nil
	}
	slot := slotFor(t.Provider, t.Endpoint)
	var secret credentials.Secret
	var err error
	if r != nil {
		secret, err = r.Resolve(slot)
	}
	if err == nil && secret.Present() {
		return secret, nil
	}
	var missing *credentials.ErrMissing
	if err != nil && slot == t.Provider && !errors.As(err, &missing) {
		return credentials.Secret{}, err
	}
	if optional {
		return credentials.Secret{}, nil
	}
	if slot != t.Provider {
		return credentials.Secret{}, fmt.Errorf("%s %w: no key is bound to %s; set one for that endpoint with jarvis.key.set or key_env", Label(t.Provider), ErrNoCredential, hostPort(t.Endpoint))
	}
	return credentials.Secret{}, fmt.Errorf("%s %w; enter it locally in the workbench or set %s for this process", Label(t.Provider), ErrNoCredential, EnvHint(t.Provider))
}

// Configured reports whether a key is held for provider's own host. It answers
// false for a provider that has no host of its own.
func Configured(r *credentials.Resolver, provider string) bool {
	s := specs[provider]
	if s.endpoint == "" && provider != Bedrock {
		return false
	}
	secret, err := Credential(r, Target{Provider: provider, Endpoint: s.endpoint})
	return err == nil && secret.Present()
}

// WatchKeyEnv arms scrub with a key_env secret, which no resolver slot holds.
func WatchKeyEnv(s *credentials.Scrubber, keyEnv string) {
	if keyEnv == "" {
		return
	}
	if raw := strings.TrimSpace(os.Getenv(keyEnv)); raw != "" {
		s.WatchValue(raw, keyEnv)
	}
}

// ValidateKeyEnv refuses a key_env that is not a variable name, or that names
// one vendor's key while the endpoint belongs to somebody else.
func ValidateKeyEnv(name, provider, endpoint string) error {
	if name == "" {
		return nil
	}
	for i, c := range name {
		if c != '_' && (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && (i == 0 || c < '0' || c > '9') {
			return errors.New("key_env must be an environment variable name")
		}
	}
	if strings.HasPrefix(name, "AWS_") && provider != Bedrock {
		return fmt.Errorf("key_env %s belongs to AWS and cannot be sent to %s", name, hostPort(endpoint))
	}
	for owner, s := range specs {
		if s.local || !slices.Contains(s.envVars, name) {
			continue
		}
		if owner != Bedrock && !canonicalHost(owner, endpoint) {
			return fmt.Errorf("key_env %s belongs to %s and cannot be sent to %s", name, s.label, hostPort(endpoint))
		}
	}
	if name == "LOCAL_API_KEY" && !IsLoopbackEndpoint(endpoint) {
		return errors.New("LOCAL_API_KEY can only be sent to a loopback server")
	}
	return nil
}
