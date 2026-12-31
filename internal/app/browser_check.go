package app

import (
	"context"
	"errors"
	"fmt"
	"net/url"
)

// BrowserTargetCheck is how one reviewed selector resolved on the page. It
// carries no value, name or other text read from the page.
type BrowserTargetCheck struct {
	Selector  DOMSelector `json:"selector"`
	Editable  bool        `json:"editable"`
	Matches   int         `json:"matches"`
	Truncated bool        `json:"truncated,omitempty"`
}

// BrowserCheckReport is the result of BrowserCheck.
type BrowserCheckReport struct {
	Application string               `json:"application"`
	Transport   BrowserTransportKind `json:"transport"`
	Origin      string               `json:"origin"`
	Path        string               `json:"path"`
	Targets     []BrowserTargetCheck `json:"targets"`
	// HaltReason is the gate the page would stop a flow at, if any.
	HaltReason FlowHaltReason `json:"halt_reason,omitempty"`
	// OK means every reviewed selector resolved to exactly one element.
	OK bool `json:"ok"`
}

// BrowserCheck opens one allowed URL in a fresh headless Chromium and reports how
// the policy's DOM selectors resolve there. It only reads: nothing is typed or
// clicked. The browser has an empty profile, so it holds none of the user's
// sessions, and it never stands in for the user's own browser.
func (a *App) BrowserCheck(ctx context.Context, application, targetURL, chromeBinary string) (BrowserCheckReport, error) {
	report := BrowserCheckReport{Application: application, Targets: []BrowserTargetCheck{}}
	policy, _, _, err := a.loadPolicy(application)
	if err != nil {
		return report, err
	}
	origin, err := CanonicalOrigin(targetURL)
	if err != nil {
		return report, err
	}
	if !policy.AllowsOrigin(origin) {
		return report, fmt.Errorf("%w: %q", ErrOriginDisallowedByPolicy, origin)
	}
	if !policy.AllowsURL(targetURL) {
		return report, ErrURLPathDisallowedByPolicy
	}
	transport, err := SelectBrowserTransport(TransportSelectionRequest{Mode: SessionModeHeadless, TargetOrigin: origin, CDPAvailable: true}, policy)
	if err != nil {
		return report, err
	}
	adapter, err := LaunchHeadlessChromiumCDP(ctx, chromeBinary)
	if err != nil {
		return report, err
	}
	defer adapter.Close()
	report.Transport, report.Origin = transport, origin
	bridge, err := NewPolicyGatedBrowserBridge(policy, adapter)
	if err != nil {
		return report, err
	}
	if err = adapter.Navigate(ctx, targetURL); err != nil {
		return report, err
	}
	report.OK = true
	check := func(selectors []PolicySelector, editable bool) error {
		for _, s := range selectors {
			if s.Visual != nil || s.Ancestor != "" {
				return errors.New("policy selector uses visual or ancestor, which has no meaning in a browser page")
			}
			selector := DOMSelector{Role: s.Role, Name: s.Name, Identifier: s.Identifier, CSSSelector: s.CSSSelector, ShadowPath: s.ShadowPath, FrameOrigin: s.FrameOrigin}
			res, err := bridge.QueryDOM(ctx, DOMQueryRequest{ExpectedOrigin: origin, Selector: selector})
			if err != nil {
				return err
			}
			report.Targets = append(report.Targets, BrowserTargetCheck{Selector: selector, Editable: editable, Matches: len(res.Nodes), Truncated: res.Truncated})
			report.OK = report.OK && len(res.Nodes) == 1 && !res.Truncated
		}
		return nil
	}
	if err = check(policy.EditableFields, true); err != nil {
		return report, err
	}
	if err = check(policy.ReadOnlyTargets, false); err != nil {
		return report, err
	}
	snapshot, err := bridge.EvaluateFlowState(ctx, origin)
	// Reaching a gate is an answer here, except when the page left its origin.
	if err != nil && (!errors.Is(err, ErrFlowHaltedByPolicy) || snapshot.HaltReason == "" || snapshot.HaltReason == HaltOriginChanged) {
		return report, err
	}
	report.HaltReason = snapshot.HaltReason
	current, err := bridge.checkCurrentTarget(ctx, origin)
	if err != nil {
		return report, err
	}
	u, err := url.Parse(current)
	if err != nil {
		return report, err
	}
	report.Path = u.Path
	return report, nil
}
