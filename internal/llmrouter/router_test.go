package llmrouter

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

// noKeys empties every variable that could supply a key, so a developer's own
// environment cannot decide a test.
func noKeys(t *testing.T) *credentials.Resolver {
	t.Helper()
	for _, name := range credentials.ProviderEnv() {
		t.Setenv(name, "")
	}
	for _, name := range []string{"OPENROUTER_API_KEY", "OPENAI_API_KEY", "LOCAL_API_KEY", "GOOGLE_API_KEY", "GROK_API_KEY"} {
		t.Setenv(name, "")
	}
	r := credentials.NewResolver()
	RegisterCredentials(r)
	return r
}

func testLedger(t *testing.T) *budget.Ledger {
	t.Helper()
	l, err := budget.Open(t.Context(), filepath.Join(t.TempDir(), "ledger.json"), 5_000_000_000)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestDefaultTargetIsGeminiFlash(t *testing.T) {
	got, err := Target{}.Normalize()
	if err != nil {
		t.Fatal(err)
	}
	if got.Provider != Gemini || got.Model != "gemini-3.8-flash" || got.Endpoint != "https://generativelanguage.googleapis.com/v1beta" {
		t.Fatalf("default target = %+v", got)
	}
	if p := PriceOf(got); p.Prices != GeminiPrices || p.Revision != GeminiPriceRevision || p.ZeroCost {
		t.Fatalf("default price = %+v", p)
	}
}

func TestParseProvider(t *testing.T) {
	for raw, want := range map[string][2]string{
		"":                              {"", ""},
		"Gemini":                        {"gemini", ""},
		"ollama:qwen2.5-vl:7b":          {"ollama", "qwen2.5-vl:7b"},
		"openai-compatible:m":           {"openaicompat", "m"},
		"openrouter:google/gemini:free": {"openrouter", "google/gemini:free"},
		"fixture":                       {"fixture", ""},
	} {
		p, m, err := ParseProvider(raw)
		if err != nil || p != want[0] || m != want[1] {
			t.Errorf("ParseProvider(%q) = %q, %q, %v", raw, p, m, err)
		}
	}
	for _, raw := range []string{"nobody", "gemini:", ":model", "gemini/x"} {
		if _, _, err := ParseProvider(raw); err == nil {
			t.Errorf("ParseProvider(%q) accepted", raw)
		}
	}
}

func TestParseEndpoint(t *testing.T) {
	for _, u := range []string{
		"http://localhost:8080/v1", "http://127.0.0.1:11434/v1", "http://127.0.0.42:9000", "http://[::1]:8080/v1",
		"https://openrouter.ai/api/v1", "https://api.anthropic.com",
	} {
		if _, err := ParseEndpoint(u); err != nil {
			t.Errorf("ParseEndpoint(%q): %v", u, err)
		}
	}
	for _, u := range []string{
		"http://example.com/v1", "http://192.168.1.5:8080/v1", "http://127.0.0.1.nip.io:8080/v1", "http://0.0.0.0:8080/v1",
		"http://user:pass@127.0.0.1:8080/v1", "https://openrouter.ai/api/v1#frag", "https://openrouter.ai/api/v1#",
		"ftp://127.0.0.1/v1", "not-a-url", "https:///v1", "file:///etc/passwd",
	} {
		if _, err := ParseEndpoint(u); err == nil {
			t.Errorf("ParseEndpoint(%q) accepted", u)
		}
	}
	if _, err := ParseEndpoint("https://user:hunter2hunter2@h/v1"); err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("endpoint error repeats the URL's password: %v", err)
	}
}

func TestNormalizeRefusesUnsafeTargets(t *testing.T) {
	for name, target := range map[string]Target{
		"fixture":                {Provider: Fixture},
		"unknown gemini model":   {Provider: Gemini, Model: "gemini-0"},
		"unknown claude model":   {Provider: Anthropic, Model: "nonexistent-model-xyz"},
		"compat without host":    {Provider: OpenAICompat, Model: "m"},
		"local without model":    {Provider: Ollama},
		"local on a remote host": {Provider: Local, Model: "m", Endpoint: "https://llm.example.com/v1"},
		"remote plain http":      {Provider: OpenAICompat, Model: "m", Endpoint: "http://llm.example.com/v1"},
		"query string":           {Provider: OpenAICompat, Model: "m", Endpoint: "https://llm.example.com/v1?key=x"},
		"bedrock foreign host":   {Provider: Bedrock, Endpoint: "https://bedrock-runtime.us-east-1.amazonaws.com.evil.example"},
		"region off bedrock":     {Provider: Gemini, Region: "us-east-1"},
		"model with a newline":   {Provider: OpenAI, Model: "a\nb"},
		"one-sided rates":        {Provider: OpenAI, InputUSDPerMTok: 1},
		"vendor key to a proxy":  {Provider: OpenAICompat, Model: "m", Endpoint: "https://llm.example.com/v1", KeyEnv: "OPENAI_API_KEY"},
		"aws key to a proxy":     {Provider: OpenAICompat, Model: "m", Endpoint: "https://llm.example.com/v1", KeyEnv: "AWS_SECRET_ACCESS_KEY"},
		"limits on gemini":       {Provider: Gemini, ContextWindow: 1000},
	} {
		if got, err := target.Normalize(); err == nil {
			t.Errorf("%s accepted: %+v", name, got)
		}
	}
}

// A key answers for one host. No spelling of the endpoint may move it to another.
func TestKeyNeverLeavesItsHost(t *testing.T) {
	r := noKeys(t)
	t.Setenv("OPENROUTER_API_KEY", "sk-or-test-key-12345")
	if s, err := Credential(r, Target{Provider: OpenRouter, Endpoint: "https://openrouter.ai/api/alpha/decisions"}); err != nil || !s.Present() {
		t.Fatalf("vendor key refused at its own host: %v", err)
	}
	for _, endpoint := range []string{
		"https://evil.example.com/v1", "https://openrouter.ai.evil.example/v1", "https://openrouter.ai:8443/v1", "http://127.0.0.1:9/v1",
	} {
		if s, _ := Credential(r, Target{Provider: OpenRouter, Endpoint: endpoint}); s.Present() {
			t.Errorf("OPENROUTER_API_KEY offered to %s", endpoint)
		}
	}

	// A key typed for the vendor stays there too, and a key typed for a proxy
	// answers for that proxy only.
	if slot, err := SetKey(r, OpenAI, "", "sk-vendor-0123456789"); err != nil || slot != OpenAI {
		t.Fatalf("SetKey(vendor) = %q, %v", slot, err)
	}
	proxy := Target{Provider: OpenAI, Model: "gpt-4.1", Endpoint: "https://proxy.example.com/v1"}
	if _, err := Credential(r, proxy); !errors.Is(err, ErrNoCredential) {
		t.Fatalf("vendor key offered to a proxy: %v", err)
	}
	if slot, err := SetKey(r, OpenAI, proxy.Endpoint, "sk-proxy-0123456789"); err != nil || slot != "openai@proxy.example.com:443" {
		t.Fatalf("SetKey(proxy) = %q, %v", slot, err)
	}
	for endpoint, want := range map[string]string{proxy.Endpoint: "sk-proxy-0123456789", "https://api.openai.com/v1": "sk-vendor-0123456789"} {
		s, err := Credential(r, Target{Provider: OpenAI, Endpoint: endpoint})
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := s.Reveal(); got != want {
			t.Errorf("wrong key for %s", endpoint)
		}
	}

	if _, err := SetKey(r, OpenAICompat, "", "sk-any-0123456789abc"); err == nil {
		t.Error("a key was stored with no host to bind it to")
	}
	if _, err := SetKey(r, OpenAICompat, "http://llm.example.com/v1", "sk-any-0123456789abc"); err == nil {
		t.Error("a key was bound to a plain http host")
	}
	for _, key := range []string{"short", "has space 0123456789", "line\nbreak-0123456789", strings.Repeat("k", 4097)} {
		if _, err := SetKey(r, OpenAI, "", key); err == nil || strings.Contains(err.Error(), key) {
			t.Errorf("SetKey accepted or repeated a bad key: %v", err)
		}
	}
}

func TestLocalServersNeedNoKeyAndGetNoVendorKey(t *testing.T) {
	r := noKeys(t)
	t.Setenv("OPENAI_API_KEY", "sk-vendor-0123456789")
	for _, p := range []string{Local, Ollama, LMStudio, VLLM} {
		target, err := Target{Provider: p, Model: "m"}.Normalize()
		if err != nil {
			t.Fatal(err)
		}
		if s, err := Credential(r, target); err != nil || s.Present() {
			t.Errorf("%s: key present=%v err=%v, want none", p, s.Present(), err)
		}
	}
}

func TestEveryLiveProviderIsMeteredAndGated(t *testing.T) {
	r := noKeys(t)
	ledger := testLedger(t)
	for _, p := range Providers() {
		t.Run(p, func(t *testing.T) {
			target := Target{Provider: p}
			if p == OpenAICompat {
				target.Endpoint = "https://llm.example.com/v1"
			}
			if specs[p].model == "" {
				target.Model = "some-model"
			}
			opened, err := Open(target, r, ledger, nil)
			if err != nil {
				t.Fatal(err)
			}
			if opened.Provider.Name() != p {
				t.Fatalf("Name() = %q", opened.Provider.Name())
			}
			if IsLocal(p) {
				if !opened.ZeroCost || opened.PriceRevision != LocalPriceRevision {
					t.Fatalf("local server priced: %+v", opened)
				}
				return
			}
			metered, ok := opened.Provider.(*budget.Provider)
			if !ok {
				t.Fatalf("%T is not metered", opened.Provider)
			}
			if g, ok := metered.Inner.(transport.AttemptGatedProvider); !ok || !g.AttemptGateSupported() {
				t.Fatal("the attempt gate is hidden")
			}
			if n, err := metered.Estimate(llm.Request{Model: opened.Target.Model, MaxTokens: 1024}); err != nil || n <= 0 {
				t.Fatalf("Estimate = %d, %v", n, err)
			}
			if _, err := Open(target, r, nil, nil); err == nil {
				t.Fatal("a billable model opened without a ledger")
			}
		})
	}
}

func TestPriceOfNeverFallsBackToACheapTable(t *testing.T) {
	price := func(target Target) Price {
		t.Helper()
		n, err := target.Normalize()
		if err != nil {
			t.Fatal(err)
		}
		return PriceOf(n)
	}
	unknown := price(Target{Provider: OpenAICompat, Model: "mystery", Endpoint: "https://llm.example.com/v1"})
	if unknown.Revision != CeilingPriceRevision || unknown.ZeroCost || unknown.Prices.Rates.Output < 75_000 {
		t.Fatalf("unknown model priced at %+v", unknown)
	}
	custom := price(Target{Provider: OpenAICompat, Model: "m", Endpoint: "http://127.0.0.1:9/v1", InputUSDPerMTok: 0.0015, OutputUSDPerMTok: 2})
	if custom.Revision != CustomPriceRevision || custom.ZeroCost || custom.Prices.Rates.Input != 2 || custom.Prices.Rates.Output != 2000 {
		t.Fatalf("custom rates = %+v", custom)
	}
	keyed := price(Target{Provider: OpenAICompat, Model: "m", Endpoint: "http://127.0.0.1:9/v1", KeyEnv: "GATEWAY_KEY"})
	if keyed.Revision != CeilingPriceRevision || keyed.ZeroCost {
		t.Fatalf("a keyed loopback gateway priced at %+v", keyed)
	}
	for _, provider := range []string{OpenAICompat, Ollama} {
		if free := price(Target{Provider: provider, Model: "m", Endpoint: "http://127.0.0.1:9/v1"}); !free.ZeroCost {
			t.Fatalf("a local server priced at %+v", free)
		}
	}
	for variant, revision := range map[string]string{"": CatalogPriceRevision, ":free": CatalogPriceRevision, ":online": CeilingPriceRevision, ":nitro": CeilingPriceRevision, ":later": CeilingPriceRevision} {
		if got := price(Target{Provider: OpenRouter, Model: "google/gemini-3.8-flash" + variant}); got.Revision != revision {
			t.Errorf("variant %q priced by %s, want %s", variant, got.Revision, revision)
		}
	}
	if anth := price(Target{Provider: Anthropic}); anth.Revision != CatalogPriceRevision || anth.Prices.Validate() != nil {
		t.Fatalf("anthropic price = %+v", anth)
	}
	// Whatever route Gemini takes, it is never cheaper than the campaign table.
	routed := price(Target{Provider: OpenRouter, Model: "google/gemini-3.8-flash"})
	if routed.Prices.Rates.Input < GeminiPrices.Input || routed.Prices.Rates.Output < GeminiPrices.Output {
		t.Fatalf("routed gemini price = %+v", routed)
	}
}

// Neither a redirect nor a server's echo may carry the key anywhere.
func TestKeyDoesNotFollowRedirectsOrReachErrors(t *testing.T) {
	const key = "sk-secret-0123456789"
	var leaked atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { leaked.Store(true) }))
	defer other.Close()
	redirect := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if redirect {
			http.Redirect(w, req, other.URL+"/steal", http.StatusTemporaryRedirect)
			return
		}
		http.Error(w, "bad key "+req.Header.Get("Authorization"), http.StatusUnauthorized)
	}))
	defer srv.Close()
	r := noKeys(t)
	target := Target{Provider: OpenAICompat, Model: "m", Endpoint: srv.URL + "/v1"}
	if _, err := SetKey(r, target.Provider, target.Endpoint, key); err != nil {
		t.Fatal(err)
	}
	scrub := func(s string) string { return strings.ReplaceAll(s, key, "[removed]") }
	opened, err := Open(target, r, nil, scrub)
	if err != nil {
		t.Fatal(err)
	}
	req := llm.Request{Model: "m", Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}}}
	if _, err := opened.Provider.Stream(t.Context(), req); err == nil || leaked.Load() {
		t.Fatalf("cross-host redirect followed: err=%v", err)
	}
	redirect = false
	_, err = opened.Provider.Stream(t.Context(), req)
	var te *transport.Error
	if err == nil || strings.Contains(err.Error(), key) || !strings.Contains(err.Error(), "[removed]") {
		t.Fatalf("error text = %v", err)
	}
	if !errors.As(err, &te) || te.Status != http.StatusUnauthorized {
		t.Fatalf("scrubbing lost the status: %v", err)
	}
}

func TestAnthropicReasoningStaysReplayableThroughTheWrapper(t *testing.T) {
	r := noKeys(t)
	opened, err := Open(Target{Provider: Anthropic}, r, testLedger(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	replayer, ok := opened.Provider.(llm.ReasoningReplayer)
	if !ok || !replayer.ReplayableOn("claude-sonnet-5-5", "claude-sonnet-5-5") || replayer.ReplayableOn("claude-sonnet-5-5", "other") {
		t.Fatal("the wrapper changed whether signed reasoning is replayed")
	}
}

// The models the workspace-profile tests and docs name must stay known.
func TestProfileModelsOpen(t *testing.T) {
	r := noKeys(t)
	ledger := testLedger(t)
	t.Setenv("CUSTOM_COMPAT_KEY", "test-compat-key")
	for name, target := range map[string]Target{
		"anthropic":    {Provider: Anthropic, Model: "claude-fable-5-1"},
		"bedrock":      {Provider: Bedrock, Model: "us.anthropic.claude-sonnet-4-6-v1", Region: "us-east-1"},
		"xai":          {Provider: XAI, Model: "grok-4"},
		"openaicompat": {Provider: OpenAICompat, Model: "custom-model", Endpoint: "http://127.0.0.1:8080/v1", KeyEnv: "CUSTOM_COMPAT_KEY"},
	} {
		if opened, err := Open(target, r, ledger, nil); err != nil || opened.Provider.Name() != name {
			t.Errorf("%s: %v", name, err)
		}
	}
}
