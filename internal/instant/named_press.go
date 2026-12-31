package instant

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
)

// How long to wait for a named control to appear, to stop being a problem, and
// for the tree to be quiet. Every look at the screen is recorded as evidence, so
// the poll is no faster than it has to be.
const (
	NamedWait           = 6000 * time.Millisecond
	NamedSeen           = 1500 * time.Millisecond
	NamedQuiet          = 250 * time.Millisecond
	DefaultPollInterval = 250 * time.Millisecond
)

// RoleWords maps natural-language role aliases to canonical accessibility roles.
var RoleWords = map[string][]string{
	"button":   {"button", "push_button", "toggle_button", "link"},
	"tab":      {"tab", "page_tab", "tab_item", "radio_button"},
	"checkbox": {"checkbox", "check_box", "switch"},
	"field":    {"text_field", "field", "text_area", "search_field", "combo_box", "edit"},
	"menuitem": {"menuitem", "menu_item"},
	"row":      {"row", "table_row", "list_item", "tree_item"},
}

// CanonicalRoleWord normalizes a user-supplied role noun (including plurals and
// multi-word aliases) to one of the six canonical RoleWords keys.
func CanonicalRoleWord(word string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(word)) {
	case "button", "buttons", "btn":
		return "button", true
	case "tab", "tabs":
		return "tab", true
	case "checkbox", "checkboxes", "check box", "check boxes":
		return "checkbox", true
	case "field", "fields", "text field", "text fields", "input", "textbox":
		return "field", true
	case "menuitem", "menuitems", "menu item", "menu items":
		return "menuitem", true
	case "row", "rows":
		return "row", true
	default:
		return "", false
	}
}

// RoleMatches reports whether an accessibility node role matches the given
// canonical role word. An empty roleWord matches any role.
func RoleMatches(nodeRole, roleWord string) bool {
	if roleWord == "" {
		return true
	}
	allowed, ok := RoleWords[roleWord]
	if !ok {
		return strings.EqualFold(nodeRole, roleWord)
	}
	return slices.Contains(allowed, strings.ToLower(strings.TrimSpace(nodeRole)))
}

// ResolveError describes a deterministic refusal during named control resolution.
type ResolveError struct {
	Code    string
	Message string
}

func (e *ResolveError) Error() string {
	return e.Code + ": " + e.Message
}

// ResolveOptions configures bounded settle-wait resolution for named controls.
type ResolveOptions struct {
	Observe          func(ctx context.Context) (computer.Observation, error)
	Name             string
	RoleWord         string
	SensitiveTargets []computer.Selector
	MaxWait          time.Duration
	SeenTimeout      time.Duration
	QuietPeriod      time.Duration
	PollInterval     time.Duration
	Now              func() time.Time
	Sleep            func(ctx context.Context, d time.Duration) error
}

// ResolveNamedControl polls sanitized observations within a bounded settle
// window until the accessibility tree stays quiet for QuietPeriod (0.25s) and
// confirms exactly one enabled, non-sensitive control matching Name (and
// optional RoleWord).
//
// Refusal guarantees:
//   - Refuses truncated observations (!Observation.Complete).
//   - Refuses sensitive / password fields immediately.
//   - Refuses seen ambiguous or disabled controls within SeenTimeout (1.5s).
//   - Waits up to MaxWait (6.0s) for transiently missing controls during UI
//     transitions.
func ResolveNamedControl(ctx context.Context, opts ResolveOptions) (computer.Observation, computer.Node, error) {
	if opts.Observe == nil {
		return computer.Observation{}, computer.Node{}, &ResolveError{Code: "invalid_request", Message: "observe callback is required"}
	}
	name := strings.TrimSpace(opts.Name)
	if name == "" {
		return computer.Observation{}, computer.Node{}, &ResolveError{Code: "invalid_request", Message: "control name is required"}
	}
	maxWait := opts.MaxWait
	if maxWait <= 0 {
		maxWait = NamedWait
	}
	seenTimeout := opts.SeenTimeout
	if seenTimeout <= 0 {
		seenTimeout = NamedSeen
	}
	quietPeriod := opts.QuietPeriod
	if quietPeriod <= 0 {
		quietPeriod = NamedQuiet
	}
	pollInterval := opts.PollInterval
	if pollInterval <= 0 {
		pollInterval = DefaultPollInterval
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	sleepFn := opts.Sleep
	if sleepFn == nil {
		sleepFn = defaultSleep
	}

	startedAt := nowFn()
	var (
		seenProblemAt time.Time
		lastProblem   string
		lastDigest    string
		quietSince    time.Time
		sawTruncated  bool
	)

	for {
		if err := ctx.Err(); err != nil {
			return computer.Observation{}, computer.Node{}, err
		}
		obs, err := opts.Observe(ctx)
		if err != nil {
			return computer.Observation{}, computer.Node{}, err
		}
		now := nowFn()

		if !obs.Complete {
			sawTruncated = true
			lastDigest = ""
			quietSince = time.Time{}
			if now.Sub(startedAt) >= maxWait {
				return computer.Observation{}, computer.Node{}, &ResolveError{
					Code:    "truncated_observation",
					Message: fmt.Sprintf("refusing named press %q on incomplete observation (%s)", name, obs.TruncatedReason),
				}
			}
			if err := sleepFn(ctx, pollInterval); err != nil {
				return computer.Observation{}, computer.Node{}, err
			}
			continue
		}

		matches := FindControls(obs.Nodes, name, opts.RoleWord)

		// Refuse sensitive or password fields immediately.
		for _, n := range matches {
			if IsSensitive(n, opts.SensitiveTargets) {
				return computer.Observation{}, computer.Node{}, &ResolveError{
					Code:    "sensitive_control",
					Message: fmt.Sprintf("refusing named press on sensitive or password control %q", n.Name),
				}
			}
		}

		if len(matches) == 1 && matches[0].Enabled {
			// Single enabled candidate: wait for the tree to stay quiet for QuietPeriod.
			seenProblemAt = time.Time{}
			lastProblem = ""
			digest := treeDigest(obs.Nodes)
			if digest != lastDigest || quietSince.IsZero() {
				lastDigest = digest
				quietSince = now
			}
			if now.Sub(quietSince) >= quietPeriod {
				return obs, matches[0], nil
			}
		} else if len(matches) > 1 {
			lastDigest = ""
			quietSince = time.Time{}
			if seenProblemAt.IsZero() || lastProblem != "ambiguous_control" {
				seenProblemAt = now
				lastProblem = "ambiguous_control"
			}
			if now.Sub(seenProblemAt) >= seenTimeout {
				return computer.Observation{}, computer.Node{}, &ResolveError{
					Code:    "ambiguous_control",
					Message: fmt.Sprintf("control %q matched %d elements; disambiguate with a role alias", name, len(matches)),
				}
			}
		} else if len(matches) == 1 && !matches[0].Enabled {
			lastDigest = ""
			quietSince = time.Time{}
			if seenProblemAt.IsZero() || lastProblem != "disabled_control" {
				seenProblemAt = now
				lastProblem = "disabled_control"
			}
			if now.Sub(seenProblemAt) >= seenTimeout {
				return computer.Observation{}, computer.Node{}, &ResolveError{
					Code:    "disabled_control",
					Message: fmt.Sprintf("control %q is disabled", matches[0].Name),
				}
			}
		} else {
			// Transiently missing control: reset settle state and wait up to MaxWait.
			lastDigest = ""
			quietSince = time.Time{}
			seenProblemAt = time.Time{}
			lastProblem = ""
		}

		if now.Sub(startedAt) >= maxWait {
			if lastProblem == "ambiguous_control" {
				return computer.Observation{}, computer.Node{}, &ResolveError{
					Code:    "ambiguous_control",
					Message: fmt.Sprintf("control %q remained ambiguous", name),
				}
			}
			if lastProblem == "disabled_control" {
				return computer.Observation{}, computer.Node{}, &ResolveError{
					Code:    "disabled_control",
					Message: fmt.Sprintf("control %q remained disabled", name),
				}
			}
			if sawTruncated {
				return computer.Observation{}, computer.Node{}, &ResolveError{
					Code:    "truncated_observation",
					Message: fmt.Sprintf("control %q could not be confirmed on a complete observation", name),
				}
			}
			return computer.Observation{}, computer.Node{}, &ResolveError{
				Code:    "control_not_found",
				Message: fmt.Sprintf("no enabled control named %q appeared within %s", name, maxWait),
			}
		}

		if err := sleepFn(ctx, pollInterval); err != nil {
			return computer.Observation{}, computer.Node{}, err
		}
	}
}

// FindControls lists the controls with a name and, if one is given, a role word.
func FindControls(nodes []computer.Node, name, roleWord string) []computer.Node {
	var out []computer.Node
	for _, n := range nodes {
		if !strings.EqualFold(strings.TrimSpace(n.Name), name) {
			continue
		}
		if !RoleMatches(n.Role, roleWord) {
			continue
		}
		out = append(out, n)
	}
	return out
}

// IsSensitive reports a secure control or one that a sensitive selector covers.
func IsSensitive(n computer.Node, sensitive []computer.Selector) bool {
	role := strings.ToLower(strings.TrimSpace(n.Role))
	if n.Secure || strings.Contains(role, "password") || strings.Contains(role, "secure_text") {
		return true
	}
	for _, s := range sensitive {
		if s.Role != "" && !strings.EqualFold(s.Role, n.Role) {
			continue
		}
		if s.Name != "" && !strings.EqualFold(s.Name, n.Name) {
			continue
		}
		if s.Identifier != "" && (n.Identifier == nil || *n.Identifier != s.Identifier) {
			continue
		}
		if s.Role != "" || s.Name != "" || s.Identifier != "" {
			return true
		}
	}
	return false
}

func treeDigest(nodes []computer.Node) string {
	h := sha256.New()
	for _, n := range nodes {
		fmt.Fprintf(h, "%s|%s|%s|%t|%t", n.ID, n.Role, n.Name, n.Enabled, n.Editable)
		if n.Identifier != nil {
			fmt.Fprintf(h, "|id:%s", *n.Identifier)
		}
		h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func defaultSleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
