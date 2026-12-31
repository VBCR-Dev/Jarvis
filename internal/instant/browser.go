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

// AllowsBrowserShortcuts reports whether find, back, forward, reload and new tab
// mean what they say in the application that owns this surface. The window title
// is not asked: a page or a document chooses it.
func AllowsBrowserShortcuts(s computer.Surface, application string) bool {
	if matchesBrowserToken(strings.ToLower(application)) {
		return true
	}
	// The identity can be a path, whose directories prove nothing.
	identity := strings.ToLower(s.ProcessIdentity)
	return matchesBrowserToken(identity[strings.LastIndexAny(identity, `/\`)+1:])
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
