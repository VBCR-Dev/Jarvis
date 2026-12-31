package app

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// DoneProofCheck records the outcome of one deterministic post-action check.
// All fields are exported value types for ownedCopy compatibility.
type DoneProofCheck struct {
	Name   string `json:"name"`
	Passed bool   `json:"passed"`
	Detail string `json:"detail,omitempty"`
}

// DoneProofVerdict is the terminal gate verdict produced before publishing a
// discovered capability or marking a discovery run completed.
type DoneProofVerdict struct {
	Passed        bool             `json:"passed"`
	Status        string           `json:"status"`
	ObservationID string           `json:"observation_id,omitempty"`
	Checks        []DoneProofCheck `json:"checks"`
	Failures      []string         `json:"failures,omitempty"`
}

type doneProofInput struct {
	Task               string
	Inputs             map[string]workflow.Value
	Params             []workflow.Parameter
	InitialObservation *computer.Observation
	FinalObservation   *computer.Observation
	Readbacks          []ReadbackVerdict
	Steps              []workflow.Step
	Targets            map[string]workflow.Selector
	PublishArgs        discoveryPublishArgs
}

var doneProofURLPattern = regexp.MustCompile(`https?://[^\s"'<>()]+`)

// verifyDoneProof combines native broker readback signals with deterministic
// post-input observation checks before capability publication or run completion.
func verifyDoneProof(in doneProofInput) DoneProofVerdict {
	verdict := DoneProofVerdict{
		Passed: true,
		Status: "verified",
		Checks: []DoneProofCheck{},
	}
	if in.FinalObservation != nil {
		verdict.ObservationID = in.FinalObservation.ID
	}

	add := func(check DoneProofCheck) {
		verdict.Checks = append(verdict.Checks, check)
		if !check.Passed {
			verdict.Passed = false
			verdict.Status = "rejected"
			msg := check.Name
			if check.Detail != "" {
				msg = check.Name + ": " + check.Detail
			}
			verdict.Failures = append(verdict.Failures, msg)
		}
	}

	add(checkDoneProofFreshObservation(in))
	add(checkDoneProofNativeReadback(in))
	add(checkDoneProofMenuLayer(in))
	add(checkDoneProofEditorSave(in))
	add(checkDoneProofJSONReadback(in))
	add(checkDoneProofBrowserURL(in))
	add(checkDoneProofTabAndSwitchState(in))

	return verdict
}

func hasMutatingDiscoveryStep(steps []workflow.Step) bool {
	for _, s := range steps {
		if s.Kind == "press" || s.Kind == "set_value" {
			return true
		}
	}
	return false
}

func checkDoneProofFreshObservation(in doneProofInput) DoneProofCheck {
	if in.FinalObservation == nil || strings.TrimSpace(in.FinalObservation.ID) == "" {
		return DoneProofCheck{
			Name:   "fresh_observation",
			Passed: false,
			Detail: "missing fresh post-input observation",
		}
	}
	if in.InitialObservation != nil && hasMutatingDiscoveryStep(in.Steps) && in.FinalObservation.ID == in.InitialObservation.ID {
		return DoneProofCheck{
			Name:   "fresh_observation",
			Passed: false,
			Detail: "final observation ID matches initial pre-action observation",
		}
	}
	return DoneProofCheck{
		Name:   "fresh_observation",
		Passed: true,
		Detail: "fresh observation " + in.FinalObservation.ID,
	}
}

func checkDoneProofNativeReadback(in doneProofInput) DoneProofCheck {
	failed := []string{}
	verified := 0
	secureSkipped := 0
	legacy := 0
	for _, rb := range in.Readbacks {
		if !rb.Passed {
			failed = append(failed, fmt.Sprintf("%s (%s)", rb.StepID, rb.Reason))
			continue
		}
		switch rb.Status {
		case "verified":
			verified++
		case "skipped_secure":
			secureSkipped++
		case "unverified_legacy_broker":
			legacy++
		}
	}
	if len(failed) > 0 {
		return DoneProofCheck{
			Name:   "native_readback",
			Passed: false,
			Detail: strings.Join(failed, "; "),
		}
	}
	return DoneProofCheck{
		Name:   "native_readback",
		Passed: true,
		Detail: fmt.Sprintf("verified=%d skipped_secure=%d legacy=%d", verified, secureSkipped, legacy),
	}
}

func observationHasOpenMenu(o *computer.Observation) (bool, string) {
	if o == nil {
		return false, ""
	}
	for _, n := range o.Nodes {
		role := strings.ToLower(strings.TrimSpace(n.Role))
		switch role {
		case "menu", "popup_menu", "context_menu", "menu_item", "menuitem":
			if n.Bounds == nil || (n.Bounds.Width > 0 && n.Bounds.Height > 0) {
				label := strings.TrimSpace(n.Name)
				if label == "" {
					label = role
				}
				return true, label
			}
		case "menu_bar", "menubar":
			if n.Focused || (n.ToggleState != nil && isTruthyToggle(*n.ToggleState)) {
				return true, role
			}
		}
	}
	return false, ""
}

func checkDoneProofMenuLayer(in doneProofInput) DoneProofCheck {
	if open, label := observationHasOpenMenu(in.FinalObservation); open {
		return DoneProofCheck{
			Name:   "menu_open",
			Passed: false,
			Detail: fmt.Sprintf("active menu layer %q is still open", label),
		}
	}
	// If no post-action observation was captured and the last native readback
	// reported an open menu layer, block completion.
	if in.FinalObservation == nil && len(in.Readbacks) > 0 {
		last := in.Readbacks[len(in.Readbacks)-1]
		if last.ActiveMenuLayer {
			return DoneProofCheck{
				Name:   "menu_open",
				Passed: false,
				Detail: "native readback reported an active menu layer still open",
			}
		}
	}
	return DoneProofCheck{
		Name:   "menu_open",
		Passed: true,
		Detail: "no active menu layer open",
	}
}

func hasDirtyEditorMarker(text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return false
	}
	for _, marker := range []string{"*", "●", "•"} {
		if strings.HasPrefix(trimmed, marker) || strings.HasSuffix(trimmed, marker) {
			return true
		}
	}
	lower := strings.ToLower(trimmed)
	for _, token := range []string{"unsaved", "(modified)", "[modified]", "(edited)", "[edited]", "modified *", "• edited", "● edited"} {
		if strings.Contains(lower, token) {
			return true
		}
	}
	return false
}

func checkDoneProofEditorSave(in doneProofInput) DoneProofCheck {
	if in.FinalObservation == nil {
		return DoneProofCheck{Name: "editor_save", Passed: true, Detail: "no observation"}
	}
	if hasDirtyEditorMarker(in.FinalObservation.Window.Title) {
		return DoneProofCheck{
			Name:   "editor_save",
			Passed: false,
			Detail: fmt.Sprintf("window title %q indicates unsaved changes", in.FinalObservation.Window.Title),
		}
	}
	for _, n := range in.FinalObservation.Nodes {
		role := strings.ToLower(strings.TrimSpace(n.Role))
		switch role {
		case "tab", "tab_item", "title_bar", "window", "document", "editor", "status_bar":
			if hasDirtyEditorMarker(n.Name) {
				return DoneProofCheck{
					Name:   "editor_save",
					Passed: false,
					Detail: fmt.Sprintf("%s %q indicates unsaved or dirty editor state", role, n.Name),
				}
			}
			if !n.Secure && n.Value != nil && (role == "status_bar" || role == "title_bar") && hasDirtyEditorMarker(*n.Value) {
				return DoneProofCheck{
					Name:   "editor_save",
					Passed: false,
					Detail: fmt.Sprintf("%s value %q indicates unsaved editor state", role, *n.Value),
				}
			}
		}
	}
	return DoneProofCheck{
		Name:   "editor_save",
		Passed: true,
		Detail: "no unsaved or dirty editor markers detected",
	}
}

func isJSONContext(in doneProofInput, n computer.Node) bool {
	if strings.Contains(strings.ToLower(in.Task), "json") {
		return true
	}
	if in.FinalObservation != nil && strings.Contains(strings.ToLower(in.FinalObservation.Window.Title), ".json") {
		return true
	}
	lowerName := strings.ToLower(n.Name)
	if strings.Contains(lowerName, ".json") || strings.Contains(lowerName, "json") {
		return true
	}
	return false
}

func checkDoneProofJSONReadback(in doneProofInput) DoneProofCheck {
	if in.FinalObservation == nil {
		return DoneProofCheck{Name: "json_readback", Passed: true, Detail: "no observation"}
	}
	checked := 0
	for _, n := range in.FinalObservation.Nodes {
		if n.Secure || n.Value == nil {
			continue
		}
		role := strings.ToLower(strings.TrimSpace(n.Role))
		if role != "document" && role != "text_area" && role != "text_field" && role != "editor" {
			continue
		}
		raw := strings.TrimSpace(*n.Value)
		if raw == "" {
			continue
		}
		looksJSON := strings.HasPrefix(raw, "{") || strings.HasPrefix(raw, "[")
		if !looksJSON && !isJSONContext(in, n) {
			continue
		}
		checked++
		if !json.Valid([]byte(raw)) {
			var sink any
			err := json.Unmarshal([]byte(raw), &sink)
			detail := "invalid JSON"
			if err != nil {
				detail = err.Error()
			}
			label := strings.TrimSpace(n.Name)
			if label == "" {
				label = role
			}
			return DoneProofCheck{
				Name:   "json_readback",
				Passed: false,
				Detail: fmt.Sprintf("node %q contains invalid JSON: %s", label, detail),
			}
		}
	}
	if checked == 0 {
		return DoneProofCheck{Name: "json_readback", Passed: true, Detail: "not applicable"}
	}
	return DoneProofCheck{
		Name:   "json_readback",
		Passed: true,
		Detail: fmt.Sprintf("validated %d JSON readback node(s)", checked),
	}
}

func findBrowserURLNode(o *computer.Observation) (string, bool) {
	if o == nil {
		return "", false
	}
	for _, n := range o.Nodes {
		if n.Secure || n.Value == nil {
			continue
		}
		val := strings.TrimSpace(*n.Value)
		if val == "" {
			continue
		}
		role := strings.ToLower(strings.TrimSpace(n.Role))
		name := strings.ToLower(strings.TrimSpace(n.Name))
		isAddressRole := role == "text_field" || role == "combo_box" || role == "url" || role == "address_bar" || role == "entry"
		isAddressName := strings.Contains(name, "address") || strings.Contains(name, "url") || strings.Contains(name, "location") || strings.Contains(name, "omnibox")
		if isAddressRole && (isAddressName || strings.HasPrefix(val, "http://") || strings.HasPrefix(val, "https://")) {
			return val, true
		}
	}
	return "", false
}

func expectedURLsFromInput(in doneProofInput) []string {
	urls := []string{}
	seen := map[string]struct{}{}
	addURL := func(raw string) {
		raw = strings.TrimRight(strings.TrimSpace(raw), ".,;:!?")
		if raw == "" {
			return
		}
		if _, ok := seen[raw]; ok {
			return
		}
		seen[raw] = struct{}{}
		urls = append(urls, raw)
	}
	for _, match := range doneProofURLPattern.FindAllString(in.Task, -1) {
		addURL(match)
	}
	for key, val := range in.Inputs {
		if discoveryParameterSensitive(key, in.Params) {
			continue
		}
		if val.Type == "string" || val.Type == "" {
			for _, match := range doneProofURLPattern.FindAllString(val.Text, -1) {
				addURL(match)
			}
		}
	}
	return urls
}

func urlMatchesExpected(observedRaw, expectedRaw string) bool {
	obs, err1 := url.Parse(strings.TrimSpace(observedRaw))
	exp, err2 := url.Parse(strings.TrimSpace(expectedRaw))
	if err1 != nil || err2 != nil {
		return strings.EqualFold(strings.TrimSpace(observedRaw), strings.TrimSpace(expectedRaw))
	}
	if !strings.EqualFold(obs.Host, exp.Host) {
		return false
	}
	expPath := strings.TrimRight(exp.Path, "/")
	if expPath == "" {
		return true
	}
	obsPath := strings.TrimRight(obs.Path, "/")
	return obsPath == expPath || strings.HasPrefix(obsPath, expPath+"/")
}

func checkDoneProofBrowserURL(in doneProofInput) DoneProofCheck {
	observedURL, hasURLBar := findBrowserURLNode(in.FinalObservation)
	expectedURLs := expectedURLsFromInput(in)
	if !hasURLBar && len(expectedURLs) == 0 {
		return DoneProofCheck{Name: "browser_url", Passed: true, Detail: "not applicable"}
	}
	if len(expectedURLs) > 0 {
		if !hasURLBar {
			return DoneProofCheck{
				Name:   "browser_url",
				Passed: false,
				Detail: fmt.Sprintf("expected browser URL %q but no address bar was observed", expectedURLs[0]),
			}
		}
		for _, exp := range expectedURLs {
			if urlMatchesExpected(observedURL, exp) {
				return DoneProofCheck{
					Name:   "browser_url",
					Passed: true,
					Detail: fmt.Sprintf("observed URL %q matches expected %q", observedURL, exp),
				}
			}
		}
		return DoneProofCheck{
			Name:   "browser_url",
			Passed: false,
			Detail: fmt.Sprintf("observed browser URL %q does not match expected %q", observedURL, expectedURLs[0]),
		}
	}
	return DoneProofCheck{
		Name:   "browser_url",
		Passed: true,
		Detail: fmt.Sprintf("observed browser URL %q", observedURL),
	}
}

func isTruthyToggle(state string) bool {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "on", "true", "checked", "selected", "active", "expanded", "1":
		return true
	default:
		return false
	}
}

func isFalsyToggle(state string) bool {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "off", "false", "unchecked", "unselected", "inactive", "collapsed", "0":
		return true
	default:
		return false
	}
}

func expectedToggleIntent(task, controlName string) (wantOn bool, wantOff bool) {
	lowerTask := strings.ToLower(task)
	lowerName := strings.ToLower(strings.TrimSpace(controlName))
	if lowerName == "" || !strings.Contains(lowerTask, lowerName) {
		return false, false
	}
	for _, prefix := range []string{"enable ", "turn on ", "check ", "activate "} {
		if strings.Contains(lowerTask, prefix+lowerName) {
			return true, false
		}
	}
	for _, prefix := range []string{"disable ", "turn off ", "uncheck ", "deactivate "} {
		if strings.Contains(lowerTask, prefix+lowerName) {
			return false, true
		}
	}
	return false, false
}

func checkDoneProofTabAndSwitchState(in doneProofInput) DoneProofCheck {
	if in.FinalObservation == nil {
		return DoneProofCheck{Name: "tab_and_switch_state", Passed: true, Detail: "no observation"}
	}
	checked := 0
	for _, step := range in.Steps {
		if step.Kind != "press" {
			continue
		}
		sel, ok := in.Targets[step.Target]
		if !ok {
			continue
		}
		primary := sel.Primary()
		wantName := strings.TrimSpace(primary.Name)
		if wantName == "" {
			continue
		}
		for _, n := range in.FinalObservation.Nodes {
			if !strings.EqualFold(strings.TrimSpace(n.Name), wantName) {
				continue
			}
			role := strings.ToLower(strings.TrimSpace(n.Role))
			switch role {
			case "tab", "tab_item":
				checked++
				selected := n.Focused || (n.ToggleState != nil && isTruthyToggle(*n.ToggleState))
				if !selected {
					return DoneProofCheck{
						Name:   "tab_and_switch_state",
						Passed: false,
						Detail: fmt.Sprintf("tab %q is not selected or focused after press", wantName),
					}
				}
			case "switch", "toggle_button", "checkbox", "check_box", "radio_button":
				checked++
				wantOn, wantOff := expectedToggleIntent(in.Task, wantName)
				if n.ToggleState == nil {
					if wantOn || wantOff {
						return DoneProofCheck{
							Name:   "tab_and_switch_state",
							Passed: false,
							Detail: fmt.Sprintf("switch %q has no observed toggle state", wantName),
						}
					}
					continue
				}
				if wantOn && !isTruthyToggle(*n.ToggleState) {
					return DoneProofCheck{
						Name:   "tab_and_switch_state",
						Passed: false,
						Detail: fmt.Sprintf("switch %q expected on, observed %q", wantName, *n.ToggleState),
					}
				}
				if wantOff && !isFalsyToggle(*n.ToggleState) {
					return DoneProofCheck{
						Name:   "tab_and_switch_state",
						Passed: false,
						Detail: fmt.Sprintf("switch %q expected off, observed %q", wantName, *n.ToggleState),
					}
				}
			}
		}
	}
	if checked == 0 {
		return DoneProofCheck{Name: "tab_and_switch_state", Passed: true, Detail: "not applicable"}
	}
	return DoneProofCheck{
		Name:   "tab_and_switch_state",
		Passed: true,
		Detail: fmt.Sprintf("verified %d tab/switch control(s)", checked),
	}
}
