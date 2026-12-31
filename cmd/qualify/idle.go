package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"strconv"
	"time"
)

var (
	errIdleProbeUnsupported = errors.New("hid idle probe unsupported on this platform")
	hidIdleTimePattern      = regexp.MustCompile(`"HIDIdleTime"\s*=\s*(\d+)`)
)

type idleCheckConfig struct {
	GOOS         string
	Interactive  bool
	IdleWait     time.Duration
	IdleTimeout  time.Duration
	PollInterval time.Duration
}

func defaultIdleWait(goos string, interactive bool) time.Duration {
	if goos == "darwin" && !interactive {
		return 3 * time.Second
	}
	return 0
}

func resolveIdleWait(flagValue time.Duration, goos string, interactive bool) (time.Duration, error) {
	if flagValue < 0 {
		return defaultIdleWait(goos, interactive), nil
	}
	if flagValue > time.Minute {
		return 0, errors.New("idle-wait must be 0..1m")
	}
	return flagValue, nil
}

// validateIdleTimeout refuses a wait that ends before the idle time it waits
// for could have passed.
func validateIdleTimeout(timeout, idleWait time.Duration) error {
	if timeout <= 0 || timeout > 5*time.Minute {
		return errors.New("idle-timeout must be above 0 and at most 5m")
	}
	if timeout < idleWait {
		return fmt.Errorf("idle-timeout %s is shorter than idle-wait %s", timeout, idleWait)
	}
	return nil
}

func parseDarwinHIDIdleTime(output string) (time.Duration, error) {
	m := hidIdleTimePattern.FindStringSubmatch(output)
	if len(m) != 2 {
		return 0, errors.New("HIDIdleTime not found in ioreg output")
	}
	ns, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil || ns < 0 {
		return 0, fmt.Errorf("invalid HIDIdleTime value %q", m[1])
	}
	return time.Duration(ns), nil
}

func readDarwinHIDIdleTime(ctx context.Context) (time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ioreg", "-c", "IOHIDSystem", "-d", "4").Output()
	if err != nil {
		return 0, err
	}
	return parseDarwinHIDIdleTime(string(out))
}

func printOperatorChecklist(out io.Writer, goos string, interactive bool) {
	if out == nil {
		return
	}
	fmt.Fprintln(out, "Pre-campaign qualification checklist:")
	switch {
	case interactive:
		fmt.Fprintln(out, "  1. Interactive mode enabled: only interact with the terminal approval prompt, or the bridge page if you enable it, when requested.")
	case goos == "darwin":
		fmt.Fprintln(out, "  1. Keep keyboard, mouse buttons, scroll wheel, and drags idle; the hardware input guard strictly refuses state-changing input.")
	default:
		fmt.Fprintln(out, "  1. Keep keyboard, mouse buttons, scroll wheel, and drags idle; nothing on this platform detects your input, so it would corrupt the run.")
	}
	fmt.Fprintln(out, "  2. Close or pause competing windows, notifications, and screen savers that could steal foreground focus.")
	if goos == "darwin" {
		fmt.Fprintln(out, "  3. Confirm macOS Accessibility and Screen Recording permissions are granted for the launching process / signed JarvisWorkbench.app.")
	}
}

func preCampaignIdleCheck(ctx context.Context, cfg idleCheckConfig, out io.Writer, readIdle func(context.Context) (time.Duration, error)) error {
	printOperatorChecklist(out, cfg.GOOS, cfg.Interactive)
	if cfg.IdleWait <= 0 {
		return nil
	}
	if readIdle == nil {
		return nil
	}
	poll := cfg.PollInterval
	if poll <= 0 {
		poll = 500 * time.Millisecond
	}
	timeout := cfg.IdleTimeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	deadline := time.Now().Add(timeout)
	for {
		idle, err := readIdle(ctx)
		if err != nil {
			if errors.Is(err, errIdleProbeUnsupported) {
				if out != nil {
					fmt.Fprintf(out, "warning: desktop idle time cannot be read on %s; --idle-wait=%s was not enforced\n", cfg.GOOS, cfg.IdleWait)
				}
				return nil
			}
			if out != nil {
				fmt.Fprintf(out, "warning: could not read desktop idle time (%v); proceeding with operator checklist\n", err)
			}
			return nil
		}
		if idle >= cfg.IdleWait {
			if out != nil {
				fmt.Fprintf(out, "Pre-campaign idle check passed (desktop idle for %s >= %s)\n", idle.Round(100*time.Millisecond), cfg.IdleWait)
			}
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("desktop session is not idle (last input %s ago; need %s continuous idle): pause keyboard/mouse activity before running qualification or pass --idle-wait=0 to bypass", idle.Round(100*time.Millisecond), cfg.IdleWait)
		}
		if out != nil {
			fmt.Fprintf(out, "Waiting for idle desktop (%s / %s)...\n", idle.Round(100*time.Millisecond), cfg.IdleWait)
		}
		timer := time.NewTimer(poll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}
