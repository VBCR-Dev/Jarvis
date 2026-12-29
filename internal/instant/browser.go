package instant

import (
	"slices"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/computer"
)

var knownBrowserTokens = []string{
	"safari",
	"chrome",
	"chromium",
	"firefox",
	"edge",
	"msedge",
	"brave",
	"arc",
	"opera",
	"vivaldi",
	"orion",
	"zen",
	"webkit",
}

// AllowsBrowserShortcuts reports whether browser-only shortcuts (find, back,
// forward, reload, new_tab) may execute locally against the attached window.
// Non-browser windows such as jarvis-bank return false so Jarvis falls back to
// the LLM planner.
func AllowsBrowserShortcuts(win computer.Window, appName string, approvedApps []string) bool {
	if appName != "" {
		lowerApp := strings.ToLower(strings.TrimSpace(appName))
		for _, approved := range approvedApps {
			if strings.EqualFold(strings.TrimSpace(approved), lowerApp) {
				return true
			}
		}
		if matchesBrowserToken(lowerApp) {
			return true
		}
	}
	if matchesBrowserToken(strings.ToLower(win.ProcessIdentity)) {
		return true
	}
	if matchesBrowserToken(strings.ToLower(win.Title)) {
		return true
	}
	return false
}

func matchesBrowserToken(value string) bool {
	if value == "" {
		return false
	}
	// Split on non-alphanumeric boundaries so tokens like "arc" don't match
	// unrelated words like "search" or "jarvis".
	fields := strings.FieldsFunc(value, func(r rune) bool {
		return !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'))
	})
	for _, field := range fields {
		if slices.Contains(knownBrowserTokens, field) {
			return true
		}
	}
	return false
}
