package main

import (
	"path/filepath"
	"slices"
	"testing"
)

func TestDefaultLinuxQualifyArgs(t *testing.T) {
	got := defaultLinuxQualifyArgs(nil)
	want := []string{"--n", "20", "--tenants", "north,south", "--scenario", "balance"}
	if !slices.Equal(got, want) {
		t.Fatalf("defaultLinuxQualifyArgs(nil) = %v, want %v", got, want)
	}
	custom := []string{"--n", "1", "--tenants", "north", "--scenario", "denial"}
	if got := defaultLinuxQualifyArgs(custom); !slices.Equal(got, custom) {
		t.Fatalf("defaultLinuxQualifyArgs(custom) = %v, want %v", got, custom)
	}
}

func TestBuildLinuxSessionEnv(t *testing.T) {
	base := []string{
		"PATH=/usr/bin",
		"DISPLAY=:0",
		"WAYLAND_DISPLAY=wayland-0",
		"XDG_SESSION_TYPE=wayland",
		"LIBGL_ALWAYS_SOFTWARE=0",
	}
	env := buildLinuxSessionEnv(base, ":99", "unix:path=/tmp/bus", "/tmp/run")
	has := func(want string) bool { return slices.Contains(env, want) }
	for _, want := range []string{
		"PATH=/usr/bin",
		"DISPLAY=:99",
		"XDG_SESSION_TYPE=x11",
		"XDG_RUNTIME_DIR=/tmp/run",
		"DBUS_SESSION_BUS_ADDRESS=unix:path=/tmp/bus",
		"LIBGL_ALWAYS_SOFTWARE=1",
		"GDK_BACKEND=x11",
		"NO_AT_BRIDGE=0",
		"GTK_MODULES=gail:atk-bridge",
	} {
		if !has(want) {
			t.Errorf("missing expected env %q in %v", want, env)
		}
	}
	for _, kv := range env {
		if kv == "WAYLAND_DISPLAY=wayland-0" || kv == "XDG_SESSION_TYPE=wayland" || kv == "DISPLAY=:0" {
			t.Errorf("stale env %q was not stripped", kv)
		}
	}
}

func TestResolveBrokerArg(t *testing.T) {
	if got := resolveBrokerArg("/repo", nil); got != filepath.Join("/repo", "build", "manvi-desktop") {
		t.Fatalf("default broker = %q", got)
	}
	if got := resolveBrokerArg("/repo", []string{"--broker", "/custom/broker"}); got != "/custom/broker" {
		t.Fatalf("flag broker = %q", got)
	}
	if got := resolveBrokerArg("/repo", []string{"--broker=/eq/broker"}); got != "/eq/broker" {
		t.Fatalf("eq broker = %q", got)
	}
}
