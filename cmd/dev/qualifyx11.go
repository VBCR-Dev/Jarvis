package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
)

// defaultLinuxQualifyArgs returns the canonical 40-run balance qualification
// arguments when no explicit qualify flags were supplied to `dev qualify-linux`.
func defaultLinuxQualifyArgs(args []string) []string {
	if len(args) > 0 {
		return args
	}
	return []string{"--n", "20", "--tenants", "north,south", "--scenario", "balance"}
}

// buildLinuxSessionEnv constructs a clean X11 + AT-SPI + Mesa software-rendering
// environment from base, overriding display/session keys and stripping Wayland
// markers that would conflict with an Xvfb session.
func buildLinuxSessionEnv(base []string, display, dbusAddr, runtimeDir string) []string {
	strip := map[string]bool{
		"DISPLAY":                  true,
		"WAYLAND_DISPLAY":          true,
		"XDG_SESSION_TYPE":         true,
		"XDG_RUNTIME_DIR":          true,
		"DBUS_SESSION_BUS_ADDRESS": true,
		"LIBGL_ALWAYS_SOFTWARE":    true,
		"GDK_BACKEND":              true,
		"NO_AT_BRIDGE":             true,
		"GTK_MODULES":              true,
		"AT_SPI_BUS_ADDRESS":       true,
	}
	env := make([]string, 0, len(base)+10)
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if ok && strip[k] {
			continue
		}
		env = append(env, kv)
	}
	return append(env,
		"DISPLAY="+display,
		"XDG_SESSION_TYPE=x11",
		"XDG_RUNTIME_DIR="+runtimeDir,
		"DBUS_SESSION_BUS_ADDRESS="+dbusAddr,
		"LIBGL_ALWAYS_SOFTWARE=1",
		"GDK_BACKEND=x11",
		"NO_AT_BRIDGE=0",
		"GTK_MODULES=gail:atk-bridge",
	)
}

func findATSPIBusLauncher() (string, error) {
	candidates := []string{
		"/usr/libexec/at-spi-bus-launcher",
		"/usr/lib/at-spi2-core/at-spi-bus-launcher",
	}
	for _, p := range candidates {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p, nil
		}
	}
	if p, err := exec.LookPath("at-spi-bus-launcher"); err == nil {
		return p, nil
	}
	return "", errors.New("at-spi-bus-launcher not found (install at-spi2-core)")
}

func findWindowManager() (string, error) {
	for _, name := range []string{"openbox", "xfwm4", "fluxbox", "metacity"} {
		if p, err := exec.LookPath(name); err == nil {
			return p, nil
		}
	}
	return "", errors.New("no EWMH window manager found (install openbox)")
}

// startWithFD starts a daemon whose ready address/display is written as one
// line to file descriptor 3 (`ExtraFiles[0]`).
func startWithFD(ctx context.Context, env []string, name string, args ...string) (*exec.Cmd, string, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, "", err
	}
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = env
	cmd.ExtraFiles = []*os.File{w}
	cmd.Stderr = os.Stderr
	ownProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		_ = r.Close()
		_ = w.Close()
		return nil, "", err
	}
	_ = w.Close()

	type readRes struct {
		line string
		err  error
	}
	ch := make(chan readRes, 1)
	go func() {
		defer r.Close()
		scanner := bufio.NewScanner(r)
		if scanner.Scan() {
			ch <- readRes{line: strings.TrimSpace(scanner.Text())}
			return
		}
		if err := scanner.Err(); err != nil {
			ch <- readRes{err: err}
			return
		}
		ch <- readRes{err: io.EOF}
	}()

	select {
	case res := <-ch:
		if res.err != nil || res.line == "" {
			stopDaemon(cmd)
			return nil, "", fmt.Errorf("%s did not report readiness: %v", name, res.err)
		}
		return cmd, res.line, nil
	case <-time.After(10 * time.Second):
		stopDaemon(cmd)
		return nil, "", fmt.Errorf("timed out waiting for %s readiness", name)
	case <-ctx.Done():
		stopDaemon(cmd)
		return nil, "", ctx.Err()
	}
}

func stopDaemon(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	stopProcessGroup(cmd)
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		_ = cmd.Process.Kill()
		<-done
	}
}

func enableATSPIProperties(ctx context.Context, env []string) error {
	gdbus, err := exec.LookPath("gdbus")
	if err != nil {
		return errors.New("gdbus not found (install libglib2.0-bin)")
	}
	props := []string{"IsEnabled", "ScreenReaderEnabled"}
	deadline := time.Now().Add(10 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		allOK := true
		for _, prop := range props {
			cmd := exec.CommandContext(ctx, gdbus,
				"call", "--session",
				"--dest", "org.a11y.Bus",
				"--object-path", "/org/a11y/bus",
				"--method", "org.freedesktop.DBus.Properties.Set",
				"org.a11y.Status", prop, "<true>",
			)
			cmd.Env = env
			out, callErr := cmd.CombinedOutput()
			if callErr != nil {
				allOK = false
				lastErr = fmt.Errorf("set %s: %w (%s)", prop, callErr, strings.TrimSpace(string(out)))
				break
			}
		}
		if allOK {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
	return fmt.Errorf("enable AT-SPI session properties: %w", lastErr)
}

func resolveBrokerArg(root string, args []string) string {
	for i := 0; i < len(args); i++ {
		if args[i] == "--broker" && i+1 < len(args) {
			return args[i+1]
		}
		if v, ok := strings.CutPrefix(args[i], "--broker="); ok {
			return v
		}
	}
	return filepath.Join(root, "build", "manvi-desktop")
}

// runQualifyLinux launches an isolated Xvfb + Openbox + D-Bus + AT-SPI + Mesa
// software-rendering session and runs `cmd/qualify` inside it.
func runQualifyLinux(ctx context.Context, root string, qualifyArgs []string) error {
	if runtime.GOOS != "linux" {
		return fmt.Errorf("qualify-linux requires Linux (current OS: %s)", runtime.GOOS)
	}
	xvfbPath, err := exec.LookPath("Xvfb")
	if err != nil {
		return errors.New("Xvfb not found (install xvfb)")
	}
	dbusPath, err := exec.LookPath("dbus-daemon")
	if err != nil {
		return errors.New("dbus-daemon not found (install dbus)")
	}
	wmPath, err := findWindowManager()
	if err != nil {
		return err
	}
	atspiPath, err := findATSPIBusLauncher()
	if err != nil {
		return err
	}

	runtimeDir, err := os.MkdirTemp("", "jarvis-x11-qualify-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(runtimeDir)

	xvfbCmd, dispNum, err := startWithFD(ctx, os.Environ(), xvfbPath,
		"-displayfd", "3",
		"-screen", "0", "1440x900x24",
		"-nolisten", "tcp",
	)
	if err != nil {
		return fmt.Errorf("start Xvfb: %w", err)
	}
	defer stopDaemon(xvfbCmd)
	display := ":" + dispNum

	dbusCmd, dbusAddr, err := startWithFD(ctx, os.Environ(), dbusPath,
		"--session",
		"--nofork",
		"--nopidfile",
		"--print-address=3",
	)
	if err != nil {
		return fmt.Errorf("start dbus-daemon: %w", err)
	}
	defer stopDaemon(dbusCmd)

	sessionEnv := buildLinuxSessionEnv(os.Environ(), display, dbusAddr, runtimeDir)

	wmCmd := exec.CommandContext(ctx, wmPath)
	wmCmd.Env = sessionEnv
	wmCmd.Stderr = os.Stderr
	ownProcessGroup(wmCmd)
	if err := wmCmd.Start(); err != nil {
		return fmt.Errorf("start window manager %s: %w", wmPath, err)
	}
	defer stopDaemon(wmCmd)

	atspiCmd := exec.CommandContext(ctx, atspiPath, "--launch-immediately")
	atspiCmd.Env = sessionEnv
	atspiCmd.Stderr = os.Stderr
	ownProcessGroup(atspiCmd)
	if err := atspiCmd.Start(); err != nil {
		return fmt.Errorf("start at-spi-bus-launcher: %w", err)
	}
	defer stopDaemon(atspiCmd)

	if err := enableATSPIProperties(ctx, sessionEnv); err != nil {
		return err
	}

	// Give the window manager a brief moment to register EWMH root properties.
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(300 * time.Millisecond):
	}

	args := defaultLinuxQualifyArgs(qualifyArgs)
	brokerPath := resolveBrokerArg(root, args)
	if info, err := os.Stat(brokerPath); err == nil && !info.IsDir() {
		probeCmd := exec.CommandContext(ctx, brokerPath, "probe")
		probeCmd.Dir = root
		probeCmd.Env = sessionEnv
		probeOut, probeErr := probeCmd.CombinedOutput()
		fmt.Fprintf(os.Stderr, "qualify-linux probe: %s\n", strings.TrimSpace(string(probeOut)))
		if probeErr != nil {
			return fmt.Errorf("broker probe failed: %w", probeErr)
		}
	}

	// Built and run directly rather than through `go run`: cancelling `go run`
	// kills the go command and leaves the campaign running with no display.
	// An interrupt is what cmd/qualify handles, and it needs its bounded
	// cleanup to finish before the session it runs in is torn down.
	qualify := filepath.Join(runtimeDir, "qualify")
	build := newCommand(ctx, nil, root, "go", "build", "-o", qualify, "./cmd/qualify")
	build.Stdout, build.Stderr = os.Stderr, os.Stderr
	if err := build.Run(); err != nil {
		return fmt.Errorf("build cmd/qualify: %w", err)
	}
	cmd := exec.CommandContext(ctx, qualify, args...)
	cmd.Dir = root
	cmd.Env = sessionEnv
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 20 * time.Second
	return cmd.Run()
}
