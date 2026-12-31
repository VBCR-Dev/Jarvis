package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

func TestMultiVendorBudgetMeteringCloudVsLocalZeroCost(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":1000,\"completion_tokens\":200}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	// The same server, once with rates and once as a free local model.
	for name, tc := range map[string]struct {
		cfg  PlannerConfig
		want int64
	}{
		"priced": {PlannerConfig{Provider: "openai-compatible:gpt-4.1", Endpoint: srv.URL, InputUSDPerMTok: 2, OutputUSDPerMTok: 8, DailyCapUSD: 1}, 1000*2000 + 200*8000},
		"local":  {PlannerConfig{Provider: "ollama:qwen2.5-vl:7b", Endpoint: srv.URL}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			ledger, err := openCampaignLedger(t.Context(), root)
			if err != nil {
				t.Fatal(err)
			}
			cfg, err := tc.cfg.normalizeAndValidate()
			if err != nil {
				t.Fatal(err)
			}
			auth, err := roleAuthorizer(t.Context(), root, RolePlanner, cfg.Provider, cfg.DailyCapUSD, ledger)
			if err != nil {
				t.Fatal(err)
			}
			opened, err := openPlannerProvider(cfg, "", nil, auth, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, metered := opened.Provider.(*budget.Provider); metered != (tc.want > 0) {
				t.Fatalf("provider is %T", opened.Provider)
			}
			stream, err := opened.Provider.Stream(t.Context(), llm.Request{
				Model:     cfg.Model,
				MaxTokens: 2048,
				Messages:  []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hello"}}}},
			})
			if err != nil {
				t.Fatal(err)
			}
			for {
				if _, err := stream.Next(); errors.Is(err, io.EOF) {
					break
				} else if err != nil {
					t.Fatal(err)
				}
			}
			if _, err := stream.Response(); err != nil {
				t.Fatal(err)
			}
			_ = stream.Close()
			report, err := InspectCampaignBudget(t.Context(), root)
			if err != nil {
				t.Fatal(err)
			}
			if report.SpentNanoUSD != tc.want || report.InFlightNanoUSD != 0 {
				t.Fatalf("campaign spend = %d (in flight %d), want %d", report.SpentNanoUSD, report.InFlightNanoUSD, tc.want)
			}
			if tc.want > 0 && (len(report.Backends) != 1 || report.Backends[0].CommittedNanoUSD != tc.want) {
				t.Fatalf("daily ledger = %+v", report.Backends)
			}
		})
	}
}

func TestKeySetStoresCredentialsByVendor(t *testing.T) {
	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })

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
	dec := json.NewDecoder(output)
	enc := json.NewEncoder(send)

	sendRPC := func(id, op string, params any) serve.Response {
		t.Helper()
		raw, err := json.Marshal(params)
		if err != nil {
			t.Fatal(err)
		}
		if err := enc.Encode(serve.Request{ID: id, Op: op, Params: raw}); err != nil {
			t.Fatal(err)
		}
		var resp serve.Response
		if err := dec.Decode(&resp); err != nil {
			t.Fatal(err)
		}
		return resp
	}

	if resp := sendRPC("h", "hello", map[string]any{"protocol": 1, "host": "multi-vendor-test"}); !resp.OK {
		t.Fatalf("hello failed: %+v", resp)
	}

	for _, vendor := range []string{"anthropic", "openai", "openrouter"} {
		resp := sendRPC("k-"+vendor, "jarvis.key.set", map[string]string{
			"provider": vendor,
			"key":      "test-" + vendor + "-secret-0123456789",
		})
		if !resp.OK || string(resp.Result) != `{"configured":true,"provider":"`+vendor+`"}` {
			t.Fatalf("jarvis.key.set(%s) = %+v", vendor, resp)
		}
		sec, err := a.credentials.Resolve(vendor)
		if err != nil || sec.Source() != "workbench-memory" {
			t.Fatalf("Resolve(%s) = source %q, err=%v", vendor, sec.Source(), err)
		}
	}

	if resp := sendRPC("k-bad", "jarvis.key.set", map[string]string{
		"provider": "bogus-vendor",
		"key":      "test-bogus-secret-0123456789",
	}); resp.OK {
		t.Fatalf("expected error for bogus vendor, got %+v", resp)
	}
}

func TestAssistWithKeylessLocalOllamaProvider(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")

	var gotAuth, gotModel string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotModel, _ = body["model"].(string)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"safe_recovery\",\"arguments\":\"{\\\"name\\\":\\\"Back\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	a, e, fake, _ := newAssistTestApp(t, false, []computer.Node{
		{ID: "btn-back", Role: "button", Name: "Back", Enabled: true},
		{ID: "btn-dismiss", Role: "button", Name: "Dismiss", Enabled: true},
	})
	fake.obs.Screenshot = &computer.Screenshot{MIMEType: "image/png", Base64: base64.StdEncoding.EncodeToString([]byte("fakepng"))}

	if err := a.AssistWithOptions("run-1", AssistOptions{
		Provider: "ollama:qwen2.5-vl:7b",
		BaseURL:  srv.URL,
	}); err != nil {
		t.Fatalf("AssistWithOptions(ollama) failed without GEMINI_API_KEY: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		e.mu.Lock()
		running := e.assistanceRunning
		status := e.view.Assistance
		e.mu.Unlock()
		if !running && status != "running" {
			if !strings.Contains(status, "safe recovery admitted") {
				t.Fatalf("unexpected assistance status: %q", status)
			}
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	if gotAuth != "" {
		t.Fatalf("local Ollama assist sent Authorization header %q, want empty", gotAuth)
	}
	if gotModel != "qwen2.5-vl:7b" {
		t.Fatalf("local Ollama assist used model %q, want qwen2.5-vl:7b", gotModel)
	}
	controls := fake.sentControls()
	if len(controls) != 1 || controls[0].Action.TargetID != "btn-back" {
		t.Fatalf("unexpected sent controls: %+v", controls)
	}
}

func TestAssistOptionsReplaceTheWholeDecider(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "")
	a, e, _, _ := newAssistTestApp(t, true, []computer.Node{{ID: "btn-back", Role: "button", Name: "Back", Enabled: true}, {ID: "btn-dismiss", Role: "button", Name: "Dismiss", Enabled: true}})
	if err := a.SetModelProfile(ModelProfile{Decider: DeciderConfig{
		Backends: []DeciderBackendConfig{
			{Name: "first", Provider: "gemini", DailyCapUSD: 2, KeyEnv: "MY_GEMINI_KEY"},
			{Name: "second", Provider: "ollama:m"},
		},
		Shadow: &DeciderBackendConfig{Provider: "ollama:m"},
	}}); err != nil {
		t.Fatal(err)
	}
	got, err := a.deciderFor(AssistOptions{Provider: "openai", Model: "gpt-4.1"})
	if err != nil {
		t.Fatal(err)
	}
	b := got.EffectiveBackends()
	if len(b) != 1 || got.Shadow != nil || b[0].Provider != "openai" || b[0].Model != "gpt-4.1" || b[0].KeyEnv != "" || b[0].DailyCapUSD != 2 {
		t.Fatalf("decider = %+v", got)
	}
	for name, opts := range map[string]AssistOptions{
		"stream fixture":    {Provider: "stream-fixture"},
		"missing fixture":   {Provider: "fixture", Fixture: "/nonexistent/transcript.json"},
		"fixture with host": {Provider: "fixture", BaseURL: "https://llm.example.com"},
		"fixture path only": {Fixture: "transcript.json"},
		"remote plain http": {Provider: "openai-compatible:m", BaseURL: "http://llm.example.com/v1"},
		"unknown":           {Provider: "nobody"},
	} {
		if err := a.AssistWithOptions("run-1", opts); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if err := a.AssistWithOptions("run-1", AssistOptions{Provider: "openai"}); err == nil || !strings.Contains(err.Error(), "OpenAI credential") {
		t.Fatalf("assist without the chosen provider's key: %v", err)
	}
	if e.assistanceRunning || e.assistanceUsed {
		t.Fatal("a refused assist changed the run")
	}
	if _, err := a.Start(StartRequest{Tenant: "north", AssistProvider: "openai"}); err == nil {
		t.Fatal("Start accepted assist_provider without assisted")
	}
}

func TestDoctorReportsEachProfileProvider(t *testing.T) {
	base := Diagnostic{
		Platform: "linux", Architecture: "amd64", Gusset: "not_linked",
		Binaries: map[string]bool{"broker": true, "bank": true, "verifier": true},
		Broker:   json.RawMessage(`{"protocol_version":1,"platform":"linux","session":"x11","accessibility":{"backend":"atspi","state":"enabled"},"screen_capture":{"backend":"x11_get_image","state":"available"}}`),
	}
	for name, tc := range map[string]struct {
		creds       map[string]bool
		check       string
		status      string
		remediation string
	}{
		"keyless local passes": {map[string]bool{"ollama": true}, "ollama_credential", DiagnosticStatusPass, ""},
		"missing key warns":    {map[string]bool{"anthropic": false}, "anthropic_credential", DiagnosticStatusWarn, "ANTHROPIC_API_KEY"},
		"present key passes":   {map[string]bool{"anthropic": true}, "anthropic_credential", DiagnosticStatusPass, ""},
	} {
		t.Run(name, func(t *testing.T) {
			d := base
			d.ProviderCredentials = tc.creds
			d = finalizeDiagnostic(d)
			got := checkByID(t, d.Checks, tc.check)
			if !d.Ready || got.Status != tc.status || !strings.Contains(got.Remediation, tc.remediation) {
				t.Fatalf("ready=%v check=%+v", d.Ready, got)
			}
		})
	}
}
