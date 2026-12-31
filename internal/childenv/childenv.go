// Package childenv is Manvi's childenv with the credentials only Jarvis knows
// about: the vendors its own router adds and the variables a model profile names
// in key_env. Every child Jarvis starts itself gets its environment from here,
// except a `jarvis serve` of its own, which needs the keys.
package childenv

import (
	"os"
	"strings"
	"sync"

	"github.com/bharathvbcr/Manvi/manvi/childenv"
)

var (
	mu       sync.RWMutex
	withheld = map[string]bool{
		"GEMINI_API_KEY":       true,
		"GOOGLE_API_KEY":       true,
		"OPENAI_API_KEY":       true,
		"OPENROUTER_API_KEY":   true,
		"ANTHROPIC_API_KEY":    true,
		"ANTHROPIC_AUTH_TOKEN": true,
		"XAI_API_KEY":          true,
		"GROK_API_KEY":         true,
		"LOCAL_API_KEY":        true,
		"DEEPGRAM_API_KEY":     true,
		"ELEVENLABS_API_KEY":   true,
	}
)

// Withhold keeps the named variables from every child started from now on. A
// name is never taken back: a replaced profile's key is still a key.
func Withhold(names ...string) {
	mu.Lock()
	defer mu.Unlock()
	for _, name := range names {
		if name != "" {
			withheld[strings.ToUpper(name)] = true
		}
	}
}

// Inherit is this process's environment without credentials, then extra. An
// extra entry that names a credential is dropped too.
func Inherit(extra ...string) []string {
	mu.RLock()
	defer mu.RUnlock()
	// Never nil: os/exec reads a nil environment as "inherit everything".
	env := []string{}
	for _, entry := range append(childenv.WithoutProviderCredentials(os.Environ()), childenv.WithoutProviderCredentials(extra)...) {
		name, _, _ := strings.Cut(entry, "=")
		if !withheld[strings.ToUpper(name)] {
			env = append(env, entry)
		}
	}
	return env
}
