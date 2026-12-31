package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"
)

func TestParseDarwinHIDIdleTime(t *testing.T) {
	sample := `
	+-o IOHIDSystem  <class IOHIDSystem, id 0x10000040e, registered, matched, active, busy 0 (0 ms), retain 15>
	    {
	      "HIDIdleTime" = 4200000000
	    }
	`
	got, err := parseDarwinHIDIdleTime(sample)
	if err != nil {
		t.Fatal(err)
	}
	if got != 4200*time.Millisecond {
		t.Fatalf("idle = %s, want 4.2s", got)
	}
	if _, err := parseDarwinHIDIdleTime(`{"other": 123}`); err == nil {
		t.Fatal("missing HIDIdleTime accepted")
	}
}

func TestResolveIdleWaitDefaults(t *testing.T) {
	if got, err := resolveIdleWait(-1, "darwin", false); err != nil || got != 3*time.Second {
		t.Fatalf("darwin non-interactive auto = %s, %v", got, err)
	}
	if got, err := resolveIdleWait(-1, "darwin", true); err != nil || got != 0 {
		t.Fatalf("darwin interactive auto = %s, %v", got, err)
	}
	if got, err := resolveIdleWait(-1, "linux", false); err != nil || got != 0 {
		t.Fatalf("linux auto = %s, %v", got, err)
	}
	if got, err := resolveIdleWait(0, "darwin", false); err != nil || got != 0 {
		t.Fatalf("explicit zero = %s, %v", got, err)
	}
	if _, err := resolveIdleWait(2*time.Minute, "darwin", false); err == nil {
		t.Fatal("excessive idle-wait accepted")
	}
}

func TestPreCampaignIdleCheckWaitsAndRefusesActiveDesktop(t *testing.T) {
	t.Run("passes once desktop becomes idle", func(t *testing.T) {
		var out bytes.Buffer
		readings := []time.Duration{500 * time.Millisecond, 3500 * time.Millisecond}
		idx := 0
		err := preCampaignIdleCheck(context.Background(), idleCheckConfig{
			GOOS:         "darwin",
			IdleWait:     3 * time.Second,
			IdleTimeout:  2 * time.Second,
			PollInterval: time.Millisecond,
		}, &out, func(context.Context) (time.Duration, error) {
			d := readings[idx]
			if idx < len(readings)-1 {
				idx++
			}
			return d, nil
		})
		if err != nil {
			t.Fatalf("expected idle check pass, got %v", err)
		}
		if !strings.Contains(out.String(), "Pre-campaign qualification checklist:") || !strings.Contains(out.String(), "Pre-campaign idle check passed") {
			t.Fatalf("unexpected checklist output:\n%s", out.String())
		}
	})

	t.Run("refuses continuously active desktop after timeout", func(t *testing.T) {
		var out bytes.Buffer
		err := preCampaignIdleCheck(context.Background(), idleCheckConfig{
			GOOS:         "darwin",
			IdleWait:     3 * time.Second,
			IdleTimeout:  15 * time.Millisecond,
			PollInterval: 5 * time.Millisecond,
		}, &out, func(context.Context) (time.Duration, error) {
			return 100 * time.Millisecond, nil
		})
		if err == nil || !strings.Contains(err.Error(), "desktop session is not idle") {
			t.Fatalf("expected active-desktop refusal, got %v", err)
		}
	})
}

func TestIdleTimeoutMustOutlastTheIdleWait(t *testing.T) {
	for _, bad := range []time.Duration{-time.Second, 0, 2 * time.Second, 6 * time.Minute} {
		if err := validateIdleTimeout(bad, 3*time.Second); err == nil {
			t.Errorf("idle-timeout %s accepted for a 3s idle-wait", bad)
		}
	}
	if err := validateIdleTimeout(15*time.Second, 3*time.Second); err != nil {
		t.Fatal(err)
	}
}

// Only the macOS broker watches for a person's input; elsewhere the checklist
// must not promise a guard, nor an explicit wait pass in silence.
func TestIdleCheckSaysWhatThisPlatformDoesNotEnforce(t *testing.T) {
	var out bytes.Buffer
	err := preCampaignIdleCheck(context.Background(), idleCheckConfig{GOOS: "linux", IdleWait: 3 * time.Second}, &out, func(context.Context) (time.Duration, error) {
		return 0, errIdleProbeUnsupported
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := out.String(); strings.Contains(got, "guard strictly refuses") || !strings.Contains(got, "was not enforced") {
		t.Fatalf("unexpected output on linux:\n%s", got)
	}
}
