package app

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/serve"
	"github.com/bharathvbcr/Manvi/manvi/session"
)

func TestDefaultModelProfile(t *testing.T) {
	root := t.TempDir()
	prof, err := LoadModelProfile(root)
	if err != nil {
		t.Fatalf("LoadModelProfile: %v", err)
	}
	if prof.Planner.Provider != ProviderGemini || prof.Planner.Model != DiscoveryModel {
		t.Fatalf("default planner = %s:%s, want %s:%s", prof.Planner.Provider, prof.Planner.Model, ProviderGemini, DiscoveryModel)
	}
	backends := prof.Decider.EffectiveBackends()
	if len(backends) != 1 {
		t.Fatalf("default decider backends = %d, want 1", len(backends))
	}
	b := backends[0]
	if b.Kind != DeciderKindLLM || b.Provider != ProviderGemini || b.Model != DiscoveryModel {
		t.Fatalf("default decider[0] = %+v, want llm gemini:%s", b, DiscoveryModel)
	}
	refs := prof.ReferencedProviders()
	if len(refs) != 1 || refs[0] != ProviderGemini {
		t.Fatalf("ReferencedProviders = %v, want [gemini]", refs)
	}
}

func TestSaveAndLoadModelProfileWithShorthand(t *testing.T) {
	root := t.TempDir()
	in := ModelProfile{
		Planner: PlannerConfig{
			Provider:    "anthropic:claude-opus-5-6",
			DailyCapUSD: 10,
		},
		Decider: DeciderConfig{
			Backends: []DeciderBackendConfig{
				{
					Name:     "local-qwen",
					Kind:     DeciderKindLLM,
					Provider: "local:qwen2.5-vl",
					Endpoint: "http://127.0.0.1:11434/v1",
				},
			},
			Shadow: &DeciderBackendConfig{
				Name:        "openrouter-shadow",
				Kind:        DeciderKindJev,
				Provider:    ProviderOpenRouter,
				Model:       "google/gemini-2.5-flash",
				Endpoint:    "https://openrouter.ai/api/v1",
				DailyCapUSD: 1.50,
			},
		},
	}
	if _, err := SaveModelProfile(root, in); err != nil {
		t.Fatalf("SaveModelProfile: %v", err)
	}
	got, err := LoadModelProfile(root)
	if err != nil {
		t.Fatalf("LoadModelProfile: %v", err)
	}
	if got.Planner.Provider != ProviderAnthropic || got.Planner.Model != "claude-opus-5-6" {
		t.Fatalf("planner = %s:%s, want anthropic:claude-opus-5-6", got.Planner.Provider, got.Planner.Model)
	}
	if got.Decider.Backends[0].Provider != ProviderLocal || got.Decider.Backends[0].Model != "qwen2.5-vl" {
		t.Fatalf("decider[0] = %+v, want local:qwen2.5-vl", got.Decider.Backends[0])
	}
	if got.Decider.Shadow == nil || got.Decider.Shadow.Provider != ProviderOpenRouter || got.Decider.Shadow.Wire != DeciderWireSystemOne {
		t.Fatalf("shadow = %+v, want openrouter systemone", got.Decider.Shadow)
	}
	refs := got.ReferencedProviders()
	wantRefs := []string{ProviderAnthropic, ProviderLocal, ProviderOpenRouter}
	if strings.Join(refs, ",") != strings.Join(wantRefs, ",") {
		t.Fatalf("ReferencedProviders = %v, want %v", refs, wantRefs)
	}
	sum := got.Summary()
	if sum.PlannerProvider != ProviderAnthropic || len(sum.DeciderBackends) != 1 || sum.DeciderBackends[0] != "local:qwen2.5-vl" || sum.ShadowBackend != "openrouter:google/gemini-2.5-flash" {
		t.Fatalf("Summary = %+v", sum)
	}
}

func TestEndpointLoopbackAndHostKeyBinding(t *testing.T) {
	valid := []string{
		"http://localhost:8080/v1",
		"http://127.0.0.1:11434/v1",
		"http://127.0.0.42:9000",
		"http://[::1]:8080/v1",
		"https://openrouter.ai/api/v1",
		"https://api.anthropic.com",
	}
	for _, u := range valid {
		if _, err := validateEndpointURL(u); err != nil {
			t.Errorf("validateEndpointURL(%q) unexpected error: %v", u, err)
		}
	}

	invalid := []string{
		"http://example.com/v1",
		"http://192.168.1.5:8080/v1",
		"http://127.0.0.1.nip.io:8080/v1",
		"http://user:pass@127.0.0.1:8080/v1",
		"https://openrouter.ai/api/v1#frag",
		"ftp://127.0.0.1/v1",
		"not-a-url",
	}
	for _, u := range invalid {
		if _, err := validateEndpointURL(u); err == nil {
			t.Errorf("validateEndpointURL(%q) = nil, want error", u)
		}
	}

	// Host-to-key binding: env keys must not be sent to foreign hosts.
	if hostAllowsEnvKey(ProviderGemini, "https://evil.example.com/v1", "env") {
		t.Fatal("hostAllowsEnvKey allowed gemini env key to foreign host")
	}
	if !hostAllowsEnvKey(ProviderGemini, "https://generativelanguage.googleapis.com/v1beta", "env") {
		t.Fatal("hostAllowsEnvKey rejected canonical gemini host")
	}
	if hostAllowsEnvKey(ProviderOpenRouter, "https://evil.example.com/v1", "env") {
		t.Fatal("hostAllowsEnvKey allowed openrouter env key to foreign host")
	}
	if !hostAllowsEnvKey(ProviderOpenRouter, "https://openrouter.ai/api/v1", "env") {
		t.Fatal("hostAllowsEnvKey rejected canonical openrouter host")
	}
	if !hostAllowsEnvKey(ProviderGemini, "https://custom-proxy.internal/v1", "workbench-memory") {
		t.Fatal("hostAllowsEnvKey rejected explicit workbench-memory credential")
	}

	// End-to-end check on resolveBoundCredential with env credential.
	t.Setenv("OPENROUTER_API_KEY", "sk-or-test-key-12345")
	res := credentials.NewResolver()
	res.Require(credentials.Requirement{Provider: ProviderOpenRouter, EnvVars: []string{"OPENROUTER_API_KEY"}, Optional: true})

	foreignFn := resolveBoundCredential(res, ProviderOpenRouter, "https://evil.example.com/v1", "")
	if _, err := foreignFn(); err == nil || !strings.Contains(err.Error(), "non-canonical endpoint") {
		t.Fatalf("resolveBoundCredential(foreign) = %v, want non-canonical endpoint error", err)
	}
	canonicalFn := resolveBoundCredential(res, ProviderOpenRouter, "https://openrouter.ai/api/v1", "")
	if sec, err := canonicalFn(); err != nil || sec.Source() == "" {
		t.Fatalf("resolveBoundCredential(canonical) = (%q, %v), want valid secret", sec.Source(), err)
	}
}

func TestNewManviLLMProviderAllAdapters(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "test-gemini-key")
	t.Setenv("ANTHROPIC_API_KEY", "test-anthropic-key")
	t.Setenv("XAI_API_KEY", "test-xai-key")
	t.Setenv("AWS_BEARER_TOKEN_BEDROCK", "test-bedrock-key")
	t.Setenv("CUSTOM_COMPAT_KEY", "test-compat-key")

	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })

	cases := []struct {
		name     string
		cfg      PlannerConfig
		wantName string
		wantRev  string
	}{
		{
			name:     "gemini",
			cfg:      PlannerConfig{Provider: ProviderGemini, Model: "gemini-3.8-flash"},
			wantName: "gemini",
			wantRev:  campaignPriceRevision,
		},
		{
			name:     "anthropic",
			cfg:      PlannerConfig{Provider: ProviderAnthropic, Model: "claude-fable-5-1"},
			wantName: "anthropic",
			wantRev:  catalogPriceRevision,
		},
		{
			name:     "bedrock",
			cfg:      PlannerConfig{Provider: ProviderBedrock, Model: "us.anthropic.claude-sonnet-4-6-v1", Region: "us-east-1"},
			wantName: "bedrock",
		},
		{
			name:     "xai",
			cfg:      PlannerConfig{Provider: ProviderXAI, Model: "grok-4"},
			wantName: "xai",
		},
		{
			name:     "local",
			cfg:      PlannerConfig{Provider: ProviderLocal, Model: "qwen2.5-vl", Endpoint: "http://127.0.0.1:11434/v1"},
			wantName: "local",
			wantRev:  localPriceRevision,
		},
		{
			name:     "openaicompat",
			cfg:      PlannerConfig{Provider: ProviderOpenAICompat, Model: "custom-model", Endpoint: "http://127.0.0.1:8080/v1", KeyEnv: "CUSTOM_COMPAT_KEY"},
			wantName: "openaicompat",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ledgerPath := filepath.Join(t.TempDir(), tc.name+".json")
			ledger, err := budget.Open(context.Background(), ledgerPath, 5_000_000_000)
			if err != nil {
				t.Fatalf("budget.Open: %v", err)
			}
			prov, rev, err := newManviLLMProvider(tc.cfg, a.credentials, ledger)
			if err != nil {
				t.Fatalf("newManviLLMProvider(%s): %v", tc.name, err)
			}
			if prov.Name() != tc.wantName {
				t.Fatalf("Name() = %q, want %q", prov.Name(), tc.wantName)
			}
			if tc.wantRev != "" && rev != tc.wantRev {
				t.Fatalf("priceRevision = %q, want %q", rev, tc.wantRev)
			}
		})
	}
}

func TestCrossProviderResumeFailsClosed(t *testing.T) {
	// Session with provider reasoning block from anthropic.
	withReasoning := session.NewLog()
	if _, err := withReasoning.Append(session.AssistantMessage, session.MessageData{
		Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				llm.ReasoningBlock{Text: "internal chain of thought", Signature: "sig-abc"},
				llm.TextBlock{Text: "done"},
			},
			Provenance: &llm.AssistantProvenance{Provider: ProviderAnthropic, Model: "claude-opus-5-6"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Cross-provider resume must fail closed.
	if err := checkCrossProviderResume(withReasoning, ProviderGemini); err == nil {
		t.Fatal("checkCrossProviderResume(anthropic -> gemini) = nil, want fail-closed error")
	} else if !strings.Contains(err.Error(), "non-portable") {
		t.Fatalf("unexpected error: %v", err)
	}

	// Same-provider resume must succeed.
	if err := checkCrossProviderResume(withReasoning, ProviderAnthropic); err != nil {
		t.Fatalf("checkCrossProviderResume(anthropic -> anthropic) = %v, want nil", err)
	}

	// Session without reasoning/replay blocks is portable.
	portable := session.NewLog()
	if _, err := portable.Append(session.AssistantMessage, session.MessageData{
		Message: llm.Message{
			Role:       llm.RoleAssistant,
			Content:    []llm.ContentBlock{llm.TextBlock{Text: "plain answer"}},
			Provenance: &llm.AssistantProvenance{Provider: ProviderAnthropic, Model: "claude-opus-5-6"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := checkCrossProviderResume(portable, ProviderGemini); err != nil {
		t.Fatalf("checkCrossProviderResume(portable) = %v, want nil", err)
	}
}

func TestKeySetMultiProviderAndDoctor(t *testing.T) {
	// Ensure ambient env keys do not pollute this test.
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("OPENROUTER_API_KEY", "")

	prof := ModelProfile{
		Planner: PlannerConfig{
			Provider: ProviderAnthropic,
			Model:    "claude-opus-5-6",
		},
		Decider: DeciderConfig{
			Backends: []DeciderBackendConfig{
				{
					Name:     "openrouter-primary",
					Kind:     DeciderKindJev,
					Provider: ProviderOpenRouter,
					Model:    "google/gemini-2.5-flash",
					Endpoint: "https://openrouter.ai/api/v1",
				},
			},
		},
	}
	a, err := New(context.Background(), Config{Root: t.TempDir(), ModelProfile: &prof})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })

	// Before setting keys, Doctor should report both missing.
	docBefore := a.Doctor(context.Background())
	if docBefore.ProfileCredentialsReady {
		t.Fatalf("ProfileCredentialsReady = true before key.set, want false")
	}
	if len(docBefore.ProviderCredentials) != 2 {
		t.Fatalf("ProviderCredentials len = %d, want 2: %+v", len(docBefore.ProviderCredentials), docBefore.ProviderCredentials)
	}

	// Set anthropic and openrouter keys via jarvis.key.set over serve.
	callKeySet := func(params map[string]string) serve.Response {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		input, send := io.Pipe()
		output, receive := io.Pipe()
		defer input.Close()
		defer send.Close()
		defer output.Close()
		defer receive.Close()
		server := serve.New(receive, serve.Options{HardRules: true, Modules: []serve.Module{a}})
		go func() { _ = server.Serve(ctx, input) }()
		replies := make(chan serve.Response, 2)
		go func() {
			dec := json.NewDecoder(output)
			for {
				var r serve.Response
				if dec.Decode(&r) != nil {
					return
				}
				replies <- r
			}
		}()
		rawParams, err := json.Marshal(params)
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			enc := json.NewEncoder(send)
			for _, req := range []serve.Request{
				{ID: "hello", Op: "hello", Params: json.RawMessage(`{"protocol":1,"host":"model-profile-test"}`)},
				{ID: "key", Op: "jarvis.key.set", Params: rawParams},
			} {
				if enc.Encode(req) != nil {
					return
				}
			}
		}()
		timer := time.NewTimer(10 * time.Second)
		defer timer.Stop()
		for {
			select {
			case resp := <-replies:
				if resp.ID == "hello" {
					continue
				}
				return resp
			case <-timer.C:
				t.Fatal("jarvis.key.set timed out")
			}
		}
	}

	respA := callKeySet(map[string]string{"provider": "anthropic", "key": "sk-ant-test-0123456789"})
	if !respA.OK || !strings.Contains(string(respA.Result), `"provider":"anthropic"`) {
		t.Fatalf("key.set anthropic = %+v", respA)
	}
	respOR := callKeySet(map[string]string{"provider": "openrouter", "key": "sk-or-test-0123456789"})
	if !respOR.OK || !strings.Contains(string(respOR.Result), `"provider":"openrouter"`) {
		t.Fatalf("key.set openrouter = %+v", respOR)
	}

	// Unknown provider must fail.
	respBad := callKeySet(map[string]string{"provider": "bogus", "key": "sk-bogus"})
	if respBad.OK {
		t.Fatalf("key.set bogus = %+v, want error", respBad)
	}

	// After setting both keys, Doctor should report all profile credentials ready.
	docAfter := a.Doctor(context.Background())
	if !docAfter.ProfileCredentialsReady {
		t.Fatalf("ProfileCredentialsReady = false after key.set, creds = %+v", docAfter.ProviderCredentials)
	}
	seenCheck := map[string]bool{}
	for _, c := range docAfter.Checks {
		if c.ID == "anthropic_credential" || c.ID == "openrouter_credential" {
			seenCheck[c.ID] = c.Status == "pass"
		}
	}
	if !seenCheck["anthropic_credential"] || !seenCheck["openrouter_credential"] {
		t.Fatalf("doctor checks missing ok for anthropic/openrouter: %+v", docAfter.Checks)
	}
}

func TestIndependentPlannerAndDeciderResolution(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("ANTHROPIC_API_KEY", "")

	prof := ModelProfile{
		Planner: PlannerConfig{
			Provider: ProviderAnthropic,
			Model:    "claude-opus-5-6",
		},
		Decider: DeciderConfig{
			Backends: []DeciderBackendConfig{
				{
					Name:     "local-qwen",
					Kind:     DeciderKindLLM,
					Provider: ProviderLocal,
					Model:    "qwen2.5-vl",
					Endpoint: "http://127.0.0.1:11434/v1",
				},
			},
		},
	}
	a, err := New(context.Background(), Config{Root: t.TempDir(), ModelProfile: &prof})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })

	// Decider is local (no key required), so deciderConfigured must be true
	// even though planner's Anthropic key is not configured.
	if ok, reason := a.deciderConfigured(); !ok {
		t.Fatalf("deciderConfigured() = false (%s) for local decider, want true", reason)
	}
	router, err := a.buildAssistRouter(context.Background(), nil)
	if err != nil {
		t.Fatalf("buildAssistRouter: %v", err)
	}
	if len(router.backends) != 1 || router.backends[0].Provider() != ProviderLocal || router.backends[0].Model() != "qwen2.5-vl" {
		t.Fatalf("assist router backend = %+v, want local:qwen2.5-vl", router.backends)
	}
	// Planner profile remains independently anthropic:claude-opus-5-6.
	gotProf := a.ModelProfile()
	if gotProf.Planner.Provider != ProviderAnthropic || gotProf.Planner.Model != "claude-opus-5-6" {
		t.Fatalf("planner = %s:%s, want anthropic:claude-opus-5-6", gotProf.Planner.Provider, gotProf.Planner.Model)
	}

	// Ensure os.Stat check didn't unexpectedly create profile file unless saved.
	if _, err := os.Stat(modelProfilePath(a.cfg.Root)); !os.IsNotExist(err) {
		t.Fatalf("unexpected model-profile.json created: %v", err)
	}
}
