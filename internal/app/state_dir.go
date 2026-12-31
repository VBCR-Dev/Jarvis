package app

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// StateDir is this account's Jarvis folder outside any product root. The MCP
// gateway keeps its bearer token there.
func StateDir() (string, error) {
	if env := strings.TrimSpace(os.Getenv("JARVIS_STATE_DIR")); env != "" {
		if !filepath.IsAbs(env) {
			return "", fmt.Errorf("JARVIS_STATE_DIR must be an absolute path, got %q", env)
		}
		return filepath.Clean(env), nil
	}
	switch runtime.GOOS {
	case "darwin":
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, "Library", "Application Support", "Jarvis"), nil
	case "windows":
		base := os.Getenv("LOCALAPPDATA")
		if base == "" {
			var err error
			base, err = os.UserConfigDir()
			if err != nil {
				return "", err
			}
		}
		return filepath.Join(base, "Jarvis"), nil
	default:
		if xdg := strings.TrimSpace(os.Getenv("XDG_STATE_HOME")); xdg != "" && filepath.IsAbs(xdg) {
			return filepath.Join(filepath.Clean(xdg), "jarvis"), nil
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, ".local", "state", "jarvis"), nil
	}
}
