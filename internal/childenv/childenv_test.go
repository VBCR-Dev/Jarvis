package childenv_test

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/Jarvis/internal/childenv"
	"github.com/bharathvbcr/Jarvis/internal/llmrouter"
)

func TestInheritWithholdsEveryRoutedCredential(t *testing.T) {
	names := []string{"JARVIS_TEST_PROFILE_KEY", "OPENROUTER_API_KEY", "LOCAL_API_KEY", "GOOGLE_API_KEY"}
	for _, provider := range llmrouter.Providers() {
		names = append(names, regexp.MustCompile(`[A-Z0-9]+(_[A-Z0-9]+)+`).FindAllString(llmrouter.EnvHint(provider), -1)...)
	}
	for _, name := range names {
		t.Setenv(name, "secret-"+name)
	}
	t.Setenv("JARVIS_TEST_KEPT", "yes")
	childenv.Withhold("JARVIS_TEST_PROFILE_KEY", "")
	env := childenv.Inherit("EXTRA=1", "OPENROUTER_API_KEY=secret-extra")
	for _, entry := range env {
		if strings.Contains(entry, "secret-") {
			t.Errorf("a child would get %s", entry)
		}
	}
	if !slices.Contains(env, "JARVIS_TEST_KEPT=yes") || !slices.Contains(env, "EXTRA=1") {
		t.Error("the ordinary environment did not reach the child")
	}
}
