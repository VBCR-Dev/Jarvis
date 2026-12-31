package app

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/evidence"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// DoneProofCheck records the outcome of one deterministic post-action check.
type DoneProofCheck struct {
	Name   string `json:"name"`
	Passed bool   `json:"passed"`
	Detail string `json:"detail,omitempty"`
}

// DoneProofVerdict is what the last screen says about a discovery that is about
// to publish a capability or finish a replay of one. It can only refuse: passing
// it does not replace the evidence verifier, which runs next.
type DoneProofVerdict struct {
	Passed        bool             `json:"passed"`
	Status        string           `json:"status"`
	ObservationID string           `json:"observation_id,omitempty"`
	Checks        []DoneProofCheck `json:"checks"`
	Failures      []string         `json:"failures,omitempty"`
}

type doneProofInput struct {
	Task               string
	InitialObservation *computer.Observation
	FinalObservation   *computer.Observation
	Readbacks          []ReadbackVerdict
	Steps              []workflow.Step
	Targets            map[string]workflow.Selector
}

var doneProofURLPattern = regexp.MustCompile(`https?://[^\s"'<>()]+`)

// verifyDoneProof runs every check; one failure rejects.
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

	// Nothing was ever read back about a change, so the screen neither shows it
	// nor speaks against it.
	if verdict.Passed && slices.ContainsFunc(latestReadbacks(in.Readbacks), func(rb ReadbackVerdict) bool {
		return rb.change && rb.Status == readbackUnverified && !rb.unseen
	}) {
		verdict.Status = "unverified"
	}
	return verdict
}

func hasMutatingDiscoveryStep(steps []workflow.Step) bool {
	return slices.ContainsFunc(steps, func(s workflow.Step) bool {
		return !observingStep(s.Kind) && s.Kind != "branch" && s.Kind != "conclude"
	})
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

// latestReadbacks keeps the last verdict on every control: one that was wrong and
// then set right is right.
func latestReadbacks(all []ReadbackVerdict) []ReadbackVerdict {
	latest := map[string]int{}
	var out []ReadbackVerdict
	for _, rb := range all {
		if rb.Status == readbackNoEffect {
			continue
		}
		key := cmp.Or(rb.control, rb.Target)
		if i, seen := latest[key]; seen {
			out[i] = rb
			continue
		}
		latest[key] = len(out)
		out = append(out, rb)
	}
	return out
}

func checkDoneProofNativeReadback(in doneProofInput) DoneProofCheck {
	check := DoneProofCheck{Name: "native_readback"}
	failed := []string{}
	verified, secure, unverified := 0, 0, 0
	for _, rb := range latestReadbacks(in.Readbacks) {
		switch {
		case !rb.Passed, rb.unseen && !tookEffectLater(rb, in.FinalObservation):
			failed = append(failed, fmt.Sprintf("%s (%s)", rb.StepID, rb.Reason))
		case rb.Status == readbackVerified, rb.unseen:
			verified++
		case rb.Status == readbackSkippedSecure:
			secure++
		case rb.Status == readbackUnverified:
			unverified++
		}
	}
	if len(failed) > 0 {
		check.Detail = strings.Join(failed, "; ")
		return check
	}
	check.Passed = true
	check.Detail = fmt.Sprintf("verified=%d skipped_secure=%d unverified=%d", verified, secure, unverified)
	return check
}

// tookEffectLater reports a change the broker saw no effect of in time, and that
// the last screen shows: a toggle that left the state it was stuck in, or a
// screen that is not the one the step was sent to.
func tookEffectLater(rb ReadbackVerdict, final *computer.Observation) bool {
	if final == nil {
		return false
	}
	if rb.stuckAt == "" {
		return rb.before != "" && AXElementFingerprint(final.Nodes) != rb.before
	}
	return !slices.ContainsFunc(final.Nodes, func(n computer.Node) bool {
		return n.ToggleState != nil && *n.ToggleState == rb.stuckAt && slices.ContainsFunc(rb.selector.Ladder(), func(s workflow.Selector) bool {
			return (s.Role != "" || s.Name != "" || s.Identifier != "") && (s.Role == "" || s.Role == n.Role) && (s.Name == "" || s.Name == n.Name) &&
				(s.Identifier == "" || n.Identifier != nil && *n.Identifier == s.Identifier)
		})
	})
}

// observationHasOpenMenu finds a menu that is still open. The items of a window's
// own menu bar are always there and do not count.
func observationHasOpenMenu(o *computer.Observation) (bool, string) {
	if o == nil {
		return false, ""
	}
	bars := map[string]bool{}
	items := map[string]bool{}
	for _, n := range o.Nodes {
		switch role := strings.ToLower(n.Role); {
		case role == "menu_bar" || role == "menubar":
			bars[n.ID] = true
		case (role == "menu_item" || role == "menuitem") && n.Parent != nil:
			items[*n.Parent] = true
		}
	}
	for _, n := range o.Nodes {
		role := strings.ToLower(strings.TrimSpace(n.Role))
		visible := n.Bounds == nil || (n.Bounds.Width > 0 && n.Bounds.Height > 0)
		open := false
		switch role {
		case "popup_menu", "context_menu":
			open = visible
		case "menu":
			open = visible && (n.Focused || items[n.ID])
		case "menu_item", "menuitem":
			open = n.Focused || (visible && (n.Parent == nil || !bars[*n.Parent]))
		case "menu_bar", "menubar":
			open = n.Focused
		}
		if open {
			if label := strings.TrimSpace(n.Name); label != "" {
				return true, label
			}
			return true, role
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
	if hasDirtyEditorMarker(in.FinalObservation.Surface.Title) {
		return DoneProofCheck{
			Name:   "editor_save",
			Passed: false,
			Detail: fmt.Sprintf("window title %q indicates unsaved changes", in.FinalObservation.Surface.Title),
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

// isJSONDocument reports a control that shows a JSON file. The word in the task
// is not enough: every other field on the screen would have to be JSON too.
func isJSONDocument(in doneProofInput, n computer.Node, role string) bool {
	if strings.Contains(strings.ToLower(n.Name), ".json") {
		return true
	}
	return role != "text_field" && strings.Contains(strings.ToLower(in.FinalObservation.Surface.Title), ".json")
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
		if strings.Contains(raw, "[redacted]") || !isJSONDocument(in, n, role) {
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

// observedBrowserURL is the address a browser surface reports, or the one its
// address bar shows.
func observedBrowserURL(o *computer.Observation) (string, bool) {
	if o == nil {
		return "", false
	}
	if o.Surface.URL != "" {
		return o.Surface.URL, true
	}
	for _, n := range o.Nodes {
		if n.Secure || n.Value == nil || strings.TrimSpace(*n.Value) == "" {
			continue
		}
		role, name := strings.ToLower(n.Role), strings.ToLower(n.Name)
		switch role {
		case "url", "address_bar":
			return strings.TrimSpace(*n.Value), true
		case "text_field", "combo_box", "entry":
			// "Address" alone is a postal address more often than not.
			if strings.Contains(name, "address and search") || strings.Contains(name, "address bar") || strings.Contains(name, "omnibox") ||
				strings.Contains(name, "location bar") || strings.Contains(name, "search or enter address") || name == "url" {
				return strings.TrimSpace(*n.Value), true
			}
		}
	}
	return "", false
}

// expectedURLs are the addresses the task names. The inputs are left out: a URL
// among them may just as well be typed into a form.
func expectedURLs(task string) []string {
	urls := []string{}
	for _, match := range doneProofURLPattern.FindAllString(task, -1) {
		if match = strings.TrimRight(match, ".,;:!?"); !slices.Contains(urls, match) {
			urls = append(urls, match)
		}
	}
	return urls
}

// parseShownURL also takes an address bar that hides the scheme.
func parseShownURL(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	return url.Parse(raw)
}

// shownURL leaves out what an address can hide a secret in.
func shownURL(raw string) string {
	u, err := parseShownURL(raw)
	if err != nil {
		return "an unreadable address"
	}
	return u.Host + u.Path
}

func urlMatchesExpected(observedRaw, expectedRaw string) bool {
	obs, err1 := parseShownURL(observedRaw)
	exp, err2 := parseShownURL(expectedRaw)
	if err1 != nil || err2 != nil || !strings.EqualFold(obs.Host, exp.Host) {
		return false
	}
	expPath := strings.TrimRight(exp.Path, "/")
	obsPath := strings.TrimRight(obs.Path, "/")
	return expPath == "" || obsPath == expPath || strings.HasPrefix(obsPath, expPath+"/")
}

// urlDetailsMatch compares what shownURL leaves out: every query parameter and
// the fragment the task names. The address may carry more of its own.
func urlDetailsMatch(observedRaw, expectedRaw string) bool {
	obs, err1 := parseShownURL(observedRaw)
	exp, err2 := parseShownURL(expectedRaw)
	if err1 != nil || err2 != nil || (exp.Fragment != "" && exp.Fragment != obs.Fragment) {
		return false
	}
	have := obs.Query()
	for name, values := range exp.Query() {
		if !slices.Equal(values, have[name]) {
			return false
		}
	}
	return true
}

func checkDoneProofBrowserURL(in doneProofInput) DoneProofCheck {
	observedURL, hasURLBar := observedBrowserURL(in.FinalObservation)
	expected := expectedURLs(in.Task)
	if !hasURLBar && len(expected) == 0 {
		return DoneProofCheck{Name: "browser_url", Passed: true, Detail: "not applicable"}
	}
	if len(expected) > 0 {
		if !hasURLBar {
			return DoneProofCheck{
				Name:   "browser_url",
				Passed: false,
				Detail: fmt.Sprintf("expected browser URL %q but no address bar was observed", shownURL(expected[0])),
			}
		}
		detail := "does not match"
		for _, exp := range expected {
			if !urlMatchesExpected(observedURL, exp) {
				continue
			}
			detail = "has another query or fragment than"
			if urlDetailsMatch(observedURL, exp) {
				return DoneProofCheck{
					Name:   "browser_url",
					Passed: true,
					Detail: fmt.Sprintf("observed URL %q matches expected %q", shownURL(observedURL), shownURL(exp)),
				}
			}
		}
		return DoneProofCheck{
			Name:   "browser_url",
			Passed: false,
			Detail: fmt.Sprintf("observed browser URL %q %s expected %q", shownURL(observedURL), detail, shownURL(expected[0])),
		}
	}
	return DoneProofCheck{
		Name:   "browser_url",
		Passed: true,
		Detail: fmt.Sprintf("observed browser URL %q", shownURL(observedURL)),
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
	task = strings.ToLower(task)
	name := strings.ToLower(strings.TrimSpace(controlName))
	if name == "" {
		return false, false
	}
	asks := func(verbs ...string) bool {
		return slices.ContainsFunc(verbs, func(verb string) bool {
			// A space in front, so "uncheck" is not read as "check".
			return strings.Contains(" "+task, " "+verb+" "+name) || strings.Contains(" "+task, " "+verb+" the "+name)
		})
	}
	wantOn = asks("enable", "turn on", "check", "activate")
	wantOff = asks("disable", "turn off", "uncheck", "deactivate")
	if wantOn && wantOff {
		return false, false
	}
	return wantOn, wantOff
}

func checkDoneProofTabAndSwitchState(in doneProofInput) DoneProofCheck {
	if in.FinalObservation == nil {
		return DoneProofCheck{Name: "tab_and_switch_state", Passed: true, Detail: "no observation"}
	}
	checked := 0
	// Only the tab pressed last is still selected.
	lastTab := ""
	for _, n := range in.FinalObservation.Nodes {
		if role := strings.ToLower(n.Role); role == "tab" || role == "tab_item" {
			for _, step := range in.Steps {
				if name := strings.TrimSpace(in.Targets[step.Target].Primary().Name); pressing(step) && strings.EqualFold(name, strings.TrimSpace(n.Name)) {
					lastTab = laterTarget(in, lastTab, step.Target)
				}
			}
		}
	}
	for _, step := range in.Steps {
		if !pressing(step) {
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
				// The focus may have moved on, and not every platform reports
				// which tab is selected.
				if n.ToggleState == nil || step.Target != lastTab {
					continue
				}
				checked++
				if !n.Focused && !isTruthyToggle(*n.ToggleState) {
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

func pressing(step workflow.Step) bool { return step.Kind == "press" || step.Kind == "click" }

// laterTarget is whichever of two targets was acted on last.
func laterTarget(in doneProofInput, a, b string) string {
	for i := len(in.Steps) - 1; i >= 0; i-- {
		if t := in.Steps[i].Target; t == a || t == b {
			return t
		}
	}
	return b
}

// A change that showed no effect gets a little longer before it is refused, since
// a replay has nobody to look again.
const (
	lateChangeCaptures = 4
	lateChangeWait     = 250 * time.Millisecond
)

// proveDone checks a new capture before a capability is published or a replay is
// called done, since the screen may have changed after the last step. It files the verdict with the evidence the verifier is given.
func (x *discoveryExecutor) proveDone(ctx context.Context, steps []workflow.Step, targets map[string]workflow.Selector) error {
	in := doneProofInput{Task: x.task, InitialObservation: x.first, Readbacks: x.readbacks, Steps: steps, Targets: targets}
	for tries := 1; ; tries++ {
		if _, err := x.capture(ctx); err != nil {
			return err
		}
		in.FinalObservation = x.last
		late := slices.ContainsFunc(latestReadbacks(x.readbacks), func(rb ReadbackVerdict) bool {
			return rb.unseen && !tookEffectLater(rb, x.last)
		})
		if !late || tries == lateChangeCaptures {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(lateChangeWait):
		}
	}
	verdict := verifyDoneProof(in)
	for i := range verdict.Checks {
		verdict.Checks[i].Detail = x.clean(verdict.Checks[i].Detail)
	}
	for i := range verdict.Failures {
		verdict.Failures[i] = x.clean(verdict.Failures[i])
	}
	if err := x.recorder.RecordDoneProof(verdict); err != nil {
		return err
	}
	view := ownedCopy(verdict)
	x.entry.mu.Lock()
	x.entry.view.DoneProof = &view
	x.entry.mu.Unlock()
	if err := x.record(computer.Record{Kind: "done_proof", Stage: "discovery_done_proof", ActionID: x.lastAction(), Actor: "coordinator", Epoch: x.session.Epoch, Reason: strings.Join(append([]string{verdict.Status}, verdict.Failures...), "; ")}); err != nil {
		return err
	}
	return verdict.err()
}

func (v DoneProofVerdict) err() error {
	if v.Passed {
		return nil
	}
	return fmt.Errorf("the screen does not show the task done: %s", strings.Join(v.Failures, "; "))
}

const doneProofFile = "done-proof.json"

// RecordDoneProof puts the verdict among the run's hashed artifacts. A later one
// replaces it.
func (r *Recorder) RecordDoneProof(verdict DoneProofVerdict) error {
	raw, err := json.MarshalIndent(verdict, "", "  ")
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err = writeAtomic(filepath.Join(r.dir, doneProofFile), raw); err != nil {
		return err
	}
	artifact := evidence.Artifact{ID: "done-proof", Path: doneProofFile, SHA256: digest(raw), SizeBytes: uint64(len(raw))}
	if i := slices.IndexFunc(r.bundle.Artifacts, func(a evidence.Artifact) bool { return a.ID == artifact.ID }); i >= 0 {
		r.bundle.Artifacts[i] = artifact
		return nil
	}
	r.bundle.Artifacts = append(r.bundle.Artifacts, artifact)
	return nil
}
