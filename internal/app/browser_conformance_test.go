package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBrowserPolicyValidationAndOriginAdmission(t *testing.T) {
	doc := PolicyDocument{
		SchemaVersion:     1,
		Application:       "portal-web",
		AllowedOrigins:    []string{"https://portal.example.com"},
		AllowedURLPaths:   []string{"/apply", "/review"},
		AllowedTransports: []string{"extension", "cdp"},
		SubmitGates: &SubmitGatePolicy{
			RequireReadback:    true,
			HaltOnFinalSubmit:  true,
			HaltOnOriginChange: true,
			HaltOnAuthGate:     true,
			HaltReasons:        []string{"final_submit", "mfa_or_captcha", "origin_changed"},
		},
		EditableFields: []PolicySelector{
			{CSSSelector: "#member-id", ShadowPath: []string{"x-secure-form"}},
		},
		ReadOnlyTargets: []PolicySelector{
			{CSSSelector: "button[data-next]", FrameOrigin: "https://portal.example.com"},
		},
		PermittedStepKinds: []string{"set_value", "click"},
		PermittedEffects:   []string{"read", "change"},
		UnattendedChange:   false,
	}
	if err := doc.validate(); err != nil {
		t.Fatalf("valid browser policy failed validation: %v", err)
	}
	// Any page can title its window like an allowed origin, so a title never
	// stands in for one.
	if doc.AllowsWindow("https://portal.example.com") {
		t.Fatal("AllowsWindow admitted a window title as proof of origin")
	}
	if !doc.AllowsOrigin("https://portal.example.com") || doc.AllowsOrigin("https://evil.example.net") {
		t.Fatal("AllowsOrigin disagrees with allowed_origins")
	}
	// URL path filtering enforces prefix allowlist.
	if !doc.AllowsURL("https://portal.example.com/apply/step-1") {
		t.Fatal("AllowsURL rejected allowed path")
	}
	if doc.AllowsURL("https://portal.example.com/admin/delete") {
		t.Fatal("AllowsURL admitted path outside allowlist")
	}
	if doc.AllowsURL("https://portal.example.com/apply-evil") {
		t.Fatal("AllowsURL admitted partial prefix bypass")
	}
	// Default-deny selector checks.
	if !doc.AllowsDOMSelector(DOMSelector{CSSSelector: "#member-id", ShadowPath: []string{"x-secure-form"}}, true) {
		t.Fatal("AllowsDOMSelector rejected allowlisted editable shadow selector")
	}
	if doc.AllowsDOMSelector(DOMSelector{CSSSelector: "#unlisted"}, true) {
		t.Fatal("AllowsDOMSelector admitted unlisted selector")
	}
	if doc.AllowsDOMSelector(DOMSelector{CSSSelector: "button[data-next]", FrameOrigin: "https://portal.example.com"}, true) {
		t.Fatal("AllowsDOMSelector admitted read-only target as editable")
	}

	// Invalid policy cases must fail closed.
	invalidCases := []struct {
		name string
		edit func(*PolicyDocument)
	}{
		{"neither windows nor origins", func(p *PolicyDocument) { p.AllowedOrigins = nil; p.Windows = nil }},
		{"non-canonical origin with trailing slash", func(p *PolicyDocument) { p.AllowedOrigins = []string{"https://portal.example.com/"} }},
		{"wildcard origin", func(p *PolicyDocument) { p.AllowedOrigins = []string{"https://*.example.com"} }},
		{"javascript scheme", func(p *PolicyDocument) { p.AllowedOrigins = []string{"javascript:alert(1)"} }},
		{"path traversal", func(p *PolicyDocument) { p.AllowedURLPaths = []string{"/apply/../admin"} }},
		{"unsupported transport", func(p *PolicyDocument) { p.AllowedTransports = []string{"webdriver_classic"} }},
		{"unsupported halt reason", func(p *PolicyDocument) { p.SubmitGates = &SubmitGatePolicy{HaltReasons: []string{"not_a_reason"}} }},
		{"overdeep shadow path", func(p *PolicyDocument) {
			p.EditableFields = []PolicySelector{{CSSSelector: "input", ShadowPath: []string{"a", "b", "c", "d", "e"}}}
		}},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			bad := doc
			tc.edit(&bad)
			if err := bad.validate(); err == nil {
				t.Fatalf("expected validation failure for %s", tc.name)
			}
		})
	}
}

func TestSelectBrowserTransportFailClosed(t *testing.T) {
	policy := PolicyDocument{
		SchemaVersion:      1,
		Application:        "portal-web",
		AllowedOrigins:     []string{"https://portal.example.com"},
		AllowedTransports:  []string{"extension", "cdp", "bidi"},
		PermittedStepKinds: []string{"set_value"},
		PermittedEffects:   []string{"read"},
	}

	// Interactive user session picks extension when available.
	tr, err := SelectBrowserTransport(TransportSelectionRequest{
		Mode:               SessionModeInteractive,
		TargetOrigin:       "https://portal.example.com",
		ExtensionAvailable: true,
		CDPAvailable:       true,
	}, policy)
	if err != nil || tr != TransportExtension {
		t.Fatalf("interactive selection = (%q, %v); want (extension, nil)", tr, err)
	}

	// Guardrail: interactive session MUST NEVER silently fall back to CDP when extension is unavailable.
	tr, err = SelectBrowserTransport(TransportSelectionRequest{
		Mode:               SessionModeInteractive,
		TargetOrigin:       "https://portal.example.com",
		ExtensionAvailable: false,
		CDPAvailable:       true,
		BiDiAvailable:      true,
	}, policy)
	if !errors.Is(err, ErrExtensionTransportUnavailable) || tr != "" {
		t.Fatalf("interactive fallback = (%q, %v); want ErrExtensionTransportUnavailable", tr, err)
	}

	// Managed headless session picks CDP (or BiDi when preferred).
	tr, err = SelectBrowserTransport(TransportSelectionRequest{
		Mode:               SessionModeHeadless,
		TargetOrigin:       "https://portal.example.com",
		ExtensionAvailable: false,
		CDPAvailable:       true,
	}, policy)
	if err != nil || tr != TransportCDP {
		t.Fatalf("headless CDP selection = (%q, %v); want (cdp, nil)", tr, err)
	}

	tr, err = SelectBrowserTransport(TransportSelectionRequest{
		Mode:          SessionModeHeadless,
		TargetOrigin:  "https://portal.example.com",
		CDPAvailable:  true,
		BiDiAvailable: true,
		PreferBiDi:    true,
	}, policy)
	if err != nil || tr != TransportBiDi {
		t.Fatalf("headless BiDi selection = (%q, %v); want (bidi, nil)", tr, err)
	}

	// Fail closed on disallowed origin.
	_, err = SelectBrowserTransport(TransportSelectionRequest{
		Mode:         SessionModeHeadless,
		TargetOrigin: "https://untrusted.example.org",
		CDPAvailable: true,
	}, policy)
	if !errors.Is(err, ErrOriginDisallowedByPolicy) {
		t.Fatalf("disallowed origin err = %v; want ErrOriginDisallowedByPolicy", err)
	}

	// Fail closed when policy forbids CDP.
	extOnly := policy
	extOnly.AllowedTransports = []string{"extension"}
	_, err = SelectBrowserTransport(TransportSelectionRequest{
		Mode:         SessionModeHeadless,
		TargetOrigin: "https://portal.example.com",
		CDPAvailable: true,
	}, extOnly)
	if !errors.Is(err, ErrTransportDisallowedByPolicy) {
		t.Fatalf("disallowed transport err = %v; want ErrTransportDisallowedByPolicy", err)
	}
}

func TestValidateLoopbackEndpointRejectsRemoteHosts(t *testing.T) {
	valid := []string{
		"ws://127.0.0.1:9222/devtools/page/1",
		"ws://[::1]:9222/devtools/page/1",
		"ws://localhost:9222/session",
		"http://127.0.0.1:9222/json",
	}
	for _, u := range valid {
		if err := ValidateLoopbackEndpoint(u); err != nil {
			t.Errorf("ValidateLoopbackEndpoint(%q) failed: %v", u, err)
		}
	}
	invalid := []string{
		"ws://0.0.0.0:9222/devtools/page/1",
		"ws://[::]:9222/devtools/page/1",
		"ws://192.168.1.50:9222/devtools/page/1",
		"ws://10.0.0.2:9222/devtools/page/1",
		"ws://remote.example.com:9222/devtools/page/1",
		"ws://127.0.0.1.evil.com:9222/devtools/page/1",
		"ws://user:pass@127.0.0.1:9222/devtools/page/1",
		"file:///tmp/devtools",
	}
	for _, u := range invalid {
		if err := ValidateLoopbackEndpoint(u); err == nil {
			t.Errorf("ValidateLoopbackEndpoint(%q) accepted non-loopback endpoint", u)
		}
	}
}

func TestNativeMessagingPipeRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	msg := []byte(`{"op":"dom_query","expected_origin":"https://portal.example.com"}`)
	if err := WriteNativeMessage(&buf, msg); err != nil {
		t.Fatal(err)
	}
	got, err := ReadNativeMessage(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, msg) {
		t.Fatalf("native message roundtrip mismatch: got %q want %q", got, msg)
	}
}

// simulatedExtensionHost mimics the Vani extension's jarvisbridge.ts handler
// over the exact same JSON wire protocol for the shared conformance suite.
type simulatedExtensionHost struct {
	currentURL    string
	shadowValue   string
	revertedValue string
	hasSubmit     bool
}

func (s *simulatedExtensionHost) Send(_ context.Context, payload []byte) ([]byte, error) {
	var env struct {
		Op             string      `json:"op"`
		ExpectedOrigin string      `json:"expected_origin"`
		Selector       DOMSelector `json:"selector"`
		Value          string      `json:"value"`
		VerifyReadback bool        `json:"verify_readback"`
	}
	if err := json.Unmarshal(payload, &env); err != nil {
		return nil, err
	}
	origin, _ := CanonicalOrigin(s.currentURL)
	switch env.Op {
	case "current_target":
		return json.Marshal(map[string]any{"url": s.currentURL})
	case "dom_query":
		if origin != env.ExpectedOrigin {
			return json.Marshal(DOMQueryResult{Origin: origin, URL: s.currentURL, HaltReason: HaltOriginChanged})
		}
		if env.Selector.CSSSelector == "#member-id" {
			val := s.shadowValue
			return json.Marshal(DOMQueryResult{
				Origin: origin,
				URL:    s.currentURL,
				Nodes: []DOMNode{{
					ID:             "member-id",
					Tag:            "input",
					Role:           "input",
					Name:           "member_id",
					Value:          &val,
					ShadowDepth:    1,
					InClosedShadow: true,
					FrameID:        0,
					FrameOrigin:    origin,
					Editable:       true,
				}},
				ScannedNodes: 3,
			})
		}
		return json.Marshal(DOMQueryResult{Origin: origin, URL: s.currentURL})
	case "dom_write":
		if origin != env.ExpectedOrigin {
			return json.Marshal(DOMWriteResult{Origin: origin, URL: s.currentURL, HaltReason: HaltOriginChanged})
		}
		if env.Selector.CSSSelector == "#member-id" {
			s.shadowValue = env.Value
			exp, act := env.Value, s.shadowValue
			return json.Marshal(DOMWriteResult{
				Origin:       origin,
				URL:          s.currentURL,
				Written:      true,
				ReadbackHeld: true,
				Checks:       []ReadbackCheck{{Label: "member_id", Held: true, ExpectedValue: &exp, ActualValue: &act}},
			})
		}
		if env.Selector.CSSSelector == "#reverted-email" {
			// Controlled input reverts written value to "".
			s.revertedValue = ""
			exp, act := env.Value, ""
			return json.Marshal(DOMWriteResult{
				Origin:       origin,
				URL:          s.currentURL,
				Written:      true,
				ReadbackHeld: false,
				Checks:       []ReadbackCheck{{Label: "reverted_email", Held: false, ExpectedValue: &exp, ActualValue: &act}},
				HaltReason:   HaltFillError,
			})
		}
		return json.Marshal(DOMWriteResult{Origin: origin, URL: s.currentURL, HaltReason: HaltFillError})
	case "dom_readback":
		if origin != env.ExpectedOrigin {
			return json.Marshal(ReadbackResult{Origin: origin, URL: s.currentURL, HaltReason: HaltOriginChanged})
		}
		exp, act := "alice@example.com", s.revertedValue
		return json.Marshal(ReadbackResult{
			Origin:     origin,
			URL:        s.currentURL,
			AllHeld:    false,
			Checks:     []ReadbackCheck{{Label: "reverted_email", Held: false, ExpectedValue: &exp, ActualValue: &act}},
			HaltReason: HaltFillError,
		})
	case "flow_state":
		if origin != env.ExpectedOrigin {
			return json.Marshal(FlowStateSnapshot{
				Transport:  TransportExtension,
				Origin:     origin,
				URL:        s.currentURL,
				HaltReason: HaltOriginChanged,
			})
		}
		snap := FlowStateSnapshot{
			Transport: TransportExtension,
			Origin:    origin,
			URL:       s.currentURL,
			StepCount: 1,
			MaxSteps:  12,
			Frames: []FrameStepEvaluation{{
				FrameID:        0,
				Origin:         origin,
				HasFinalSubmit: s.hasSubmit,
				HasFields:      true,
				StepSignature:  s.currentURL,
			}},
		}
		if s.hasSubmit {
			snap.HaltReason = HaltFinalSubmit
			snap.HaltDetail = "Reached final Submit step. Review and submit manually."
		}
		return json.Marshal(snap)
	default:
		return nil, fmt.Errorf("unknown op %q", env.Op)
	}
}

func (s *simulatedExtensionHost) Close() error { return nil }

// TestSharedBrowserConformanceExtensionAndCDP runs the exact same policy and
// conformance suite (closed Shadow DOM querying, controlled-input readback
// failure detection, final submit halt, and origin-change halt) against BOTH
// the Vani extension transport and a live headless Chromium CDP transport with
// zero browser extensions installed.
func TestSharedBrowserConformanceExtensionAndCDP(t *testing.T) {
	const testPageHTML = `<!doctype html>
<html>
<head><meta charset="utf-8"><title>Jarvis Browser Bridge Qualification</title></head>
<body style="font-family: sans-serif; padding: 24px;">
  <h1>Jarvis Hybrid Browser Bridge Qualification</h1>
  <x-secure-form id="secure-host"></x-secure-form>
  <div style="margin-top: 12px;">
    <label for="reverted-email">Controlled Email (reverts on write)</label>
    <input id="reverted-email" name="reverted_email" type="text" />
  </div>
  <div style="margin-top: 16px;">
    <button type="button" data-final-submit="true">Submit Application</button>
  </div>
  <script>
    const host = document.getElementById("secure-host");
    const closed = host.attachShadow({ mode: "closed" });
    const wrap = document.createElement("div");
    wrap.innerHTML = '<label for="member-id">Member ID (Closed Shadow DOM)</label> <input id="member-id" name="member_id" type="text" value="" />';
    closed.appendChild(wrap);

    const controlled = document.getElementById("reverted-email");
    controlled.addEventListener("input", () => { controlled.value = ""; });
  </script>
</body>
</html>`

	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(testPageHTML))
	}))
	defer primarySrv.Close()

	otherOriginSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><body><h1>Different Origin</h1></body></html>`))
	}))
	defer otherOriginSrv.Close()

	primaryOrigin, err := CanonicalOrigin(primarySrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	primaryURL := primaryOrigin + "/apply/step-1"
	otherURL := otherOriginSrv.URL + "/phish"

	sharedPolicy := PolicyDocument{
		SchemaVersion:     1,
		Application:       "jarvis-browser-conformance",
		AllowedOrigins:    []string{primaryOrigin},
		AllowedURLPaths:   []string{"/apply"},
		AllowedTransports: []string{string(TransportExtension), string(TransportCDP)},
		SubmitGates: &SubmitGatePolicy{
			RequireReadback:    true,
			HaltOnFinalSubmit:  true,
			HaltOnOriginChange: true,
			HaltOnAuthGate:     true,
		},
		EditableFields: []PolicySelector{
			{CSSSelector: "#member-id", ShadowPath: []string{"x-secure-form"}},
			{CSSSelector: "#reverted-email"},
		},
		ReadOnlyTargets: []PolicySelector{
			{CSSSelector: "button[data-final-submit]"},
		},
		PermittedStepKinds: []string{"set_value", "click"},
		PermittedEffects:   []string{"read", "change"},
		UnattendedChange:   false,
	}

	runConformance := func(t *testing.T, adapter BrowserDOMAdapter, navigateToOtherOrigin func() error) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		bridge, err := NewPolicyGatedBrowserBridge(sharedPolicy, adapter)
		if err != nil {
			t.Fatalf("NewPolicyGatedBrowserBridge: %v", err)
		}

		// 1. Default-deny selector check before dispatch.
		if _, err := bridge.QueryDOM(ctx, DOMQueryRequest{
			ExpectedOrigin: primaryOrigin,
			Selector:       DOMSelector{CSSSelector: "#unlisted-secret"},
		}); !errors.Is(err, ErrSelectorDisallowedByPolicy) {
			t.Fatalf("unlisted selector err = %v; want ErrSelectorDisallowedByPolicy", err)
		}

		// 2. Closed Shadow DOM query succeeds with in_closed_shadow=true.
		qRes, err := bridge.QueryDOM(ctx, DOMQueryRequest{
			ExpectedOrigin: primaryOrigin,
			Selector:       DOMSelector{CSSSelector: "#member-id", ShadowPath: []string{"x-secure-form"}},
			Budget:         DefaultDOMBudget(),
		})
		if err != nil {
			t.Fatalf("closed shadow DOM query failed: %v", err)
		}
		if len(qRes.Nodes) != 1 || qRes.Nodes[0].ID != "member-id" || !qRes.Nodes[0].InClosedShadow {
			t.Fatalf("unexpected closed shadow DOM query result: %+v", qRes)
		}

		// 3. Write to closed Shadow DOM input holds under readback.
		wOK, err := bridge.WriteDOM(ctx, DOMWriteRequest{
			ExpectedOrigin: primaryOrigin,
			Selector:       DOMSelector{CSSSelector: "#member-id", ShadowPath: []string{"x-secure-form"}},
			Value:          "M-1042",
			VerifyReadback: true,
		})
		if err != nil || !wOK.Written || !wOK.ReadbackHeld {
			t.Fatalf("closed shadow DOM write failed: res=%+v err=%v", wOK, err)
		}

		// 4. Controlled-input write that reverts is caught by readback check.
		wFail, err := bridge.WriteDOM(ctx, DOMWriteRequest{
			ExpectedOrigin: primaryOrigin,
			Selector:       DOMSelector{CSSSelector: "#reverted-email"},
			Value:          "alice@example.com",
			VerifyReadback: true,
		})
		if !errors.Is(err, ErrFlowHaltedByPolicy) || wFail.ReadbackHeld {
			t.Fatalf("controlled-input reversion not caught: res=%+v err=%v", wFail, err)
		}

		// 5. Final submit gate halts flow before submit.
		snap, err := bridge.EvaluateFlowState(ctx, primaryOrigin)
		if !errors.Is(err, ErrFlowHaltedByPolicy) || snap.HaltReason != HaltFinalSubmit {
			t.Fatalf("final_submit gate failed: snap=%+v err=%v", snap, err)
		}

		// 6. Origin change halts immediately with origin_changed.
		if err := navigateToOtherOrigin(); err != nil {
			t.Fatalf("navigate to other origin: %v", err)
		}
		snap2, err := bridge.EvaluateFlowState(ctx, primaryOrigin)
		if !errors.Is(err, ErrFlowHaltedByPolicy) || snap2.HaltReason != HaltOriginChanged {
			t.Fatalf("origin_changed halt failed: snap=%+v err=%v", snap2, err)
		}
	}

	t.Run("extension_transport", func(t *testing.T) {
		host := &simulatedExtensionHost{currentURL: primaryURL, hasSubmit: true}
		adapter, err := NewExtensionBrowserAdapter(host)
		if err != nil {
			t.Fatal(err)
		}
		defer adapter.Close()
		runConformance(t, adapter, func() error {
			host.currentURL = otherURL
			return nil
		})
	})

	t.Run("cdp_headless_chromium_zero_extensions", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		adapter, err := LaunchHeadlessChromiumCDP(ctx, "")
		if err != nil {
			if strings.Contains(err.Error(), "not found") {
				t.Skip("headless chromium not available in environment")
			}
			t.Fatalf("LaunchHeadlessChromiumCDP: %v", err)
		}
		defer adapter.Close()

		if err := adapter.Navigate(ctx, primaryURL); err != nil {
			t.Fatalf("CDP navigate to primary URL: %v", err)
		}

		runConformance(t, adapter, func() error {
			// Capture a screenshot of the qualification page before navigating away.
			if png, err := adapter.CaptureScreenshot(ctx); err == nil && len(png) > 0 {
				if err := os.WriteFile(filepath.Join(t.TempDir(), "cdp-qualification.png"), png, 0600); err != nil {
					return err
				}
			}
			return adapter.Navigate(ctx, otherURL)
		})
	})
}
