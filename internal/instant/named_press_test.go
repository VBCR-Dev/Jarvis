package instant

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
)

type fakeClock struct {
	now time.Time
}

func (c *fakeClock) Now() time.Time { return c.now }

func (c *fakeClock) Sleep(_ context.Context, d time.Duration) error {
	c.now = c.now.Add(d)
	return nil
}

func TestResolveNamedControlWaitsForTransientAppearanceAndQuietPeriod(t *testing.T) {
	clk := &fakeClock{now: time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)}
	start := clk.now
	polls := 0
	obs, node, err := ResolveNamedControl(context.Background(), ResolveOptions{
		Name:     "Continue",
		RoleWord: "button",
		Now:      clk.Now,
		Sleep:    clk.Sleep,
		Observe: func(_ context.Context) (computer.Observation, error) {
			polls++
			elapsed := clk.now.Sub(start)
			// Control does not appear until 2.0s into the transition.
			if elapsed < 2*time.Second {
				return computer.Observation{ID: "obs-loading", Complete: true, Nodes: []computer.Node{
					{ID: "n0", Role: "static_text", Name: "Loading...", Enabled: true},
				}}, nil
			}
			return computer.Observation{ID: "obs-ready", Complete: true, Nodes: []computer.Node{
				{ID: "n1", Role: "button", Name: "Continue", Enabled: true},
			}}, nil
		},
	})
	if err != nil {
		t.Fatalf("expected transient control to settle, got err: %v", err)
	}
	if obs.ID != "obs-ready" || node.ID != "n1" {
		t.Fatalf("unexpected resolved control: obs=%s node=%+v", obs.ID, node)
	}
	elapsed := clk.now.Sub(start)
	if elapsed < 2*time.Second+NamedQuiet || elapsed > 3*time.Second {
		t.Fatalf("expected resolution after 2.0s + 0.25s quiet period, elapsed=%s (polls=%d)", elapsed, polls)
	}
}

func TestResolveNamedControlRefusesAmbiguousWithinSeenTimeout(t *testing.T) {
	clk := &fakeClock{now: time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)}
	start := clk.now
	_, _, err := ResolveNamedControl(context.Background(), ResolveOptions{
		Name:  "Search",
		Now:   clk.Now,
		Sleep: clk.Sleep,
		Observe: func(_ context.Context) (computer.Observation, error) {
			return computer.Observation{ID: "obs-dup", Complete: true, Nodes: []computer.Node{
				{ID: "n1", Role: "button", Name: "Search", Enabled: true},
				{ID: "n2", Role: "tab", Name: "Search", Enabled: true},
			}}, nil
		},
	})
	var rerr *ResolveError
	if !errors.As(err, &rerr) || rerr.Code != "ambiguous_control" {
		t.Fatalf("expected ambiguous_control, got: %v", err)
	}
	elapsed := clk.now.Sub(start)
	if elapsed < NamedSeen || elapsed >= NamedWait {
		t.Fatalf("expected early refusal at ~%s, elapsed=%s", NamedSeen, elapsed)
	}
}

func TestResolveNamedControlDisambiguatesWithRoleAlias(t *testing.T) {
	clk := &fakeClock{now: time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)}
	_, node, err := ResolveNamedControl(context.Background(), ResolveOptions{
		Name:     "Search",
		RoleWord: "tab",
		Now:      clk.Now,
		Sleep:    clk.Sleep,
		Observe: func(_ context.Context) (computer.Observation, error) {
			return computer.Observation{ID: "obs-ok", Complete: true, Nodes: []computer.Node{
				{ID: "n1", Role: "button", Name: "Search", Enabled: true},
				{ID: "n2", Role: "page_tab", Name: "Search", Enabled: true},
			}}, nil
		},
	})
	if err != nil {
		t.Fatalf("expected role alias to disambiguate, got: %v", err)
	}
	if node.ID != "n2" {
		t.Fatalf("expected tab node n2, got %+v", node)
	}
}

func TestResolveNamedControlRefusesDisabledWithinSeenTimeout(t *testing.T) {
	clk := &fakeClock{now: time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)}
	start := clk.now
	_, _, err := ResolveNamedControl(context.Background(), ResolveOptions{
		Name:  "Submit",
		Now:   clk.Now,
		Sleep: clk.Sleep,
		Observe: func(_ context.Context) (computer.Observation, error) {
			return computer.Observation{ID: "obs-dis", Complete: true, Nodes: []computer.Node{
				{ID: "n1", Role: "button", Name: "Submit", Enabled: false},
			}}, nil
		},
	})
	var rerr *ResolveError
	if !errors.As(err, &rerr) || rerr.Code != "disabled_control" {
		t.Fatalf("expected disabled_control, got: %v", err)
	}
	elapsed := clk.now.Sub(start)
	if elapsed < NamedSeen || elapsed >= NamedWait {
		t.Fatalf("expected early refusal at ~%s, elapsed=%s", NamedSeen, elapsed)
	}
}

func TestResolveNamedControlRefusesTruncatedAndSensitiveControls(t *testing.T) {
	t.Run("truncated observation", func(t *testing.T) {
		clk := &fakeClock{now: time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)}
		_, _, err := ResolveNamedControl(context.Background(), ResolveOptions{
			Name:  "Continue",
			Now:   clk.Now,
			Sleep: clk.Sleep,
			Observe: func(_ context.Context) (computer.Observation, error) {
				return computer.Observation{
					ID:              "obs-trunc",
					Complete:        false,
					TruncatedReason: "node_limit",
					Nodes:           []computer.Node{{ID: "n1", Role: "button", Name: "Continue", Enabled: true}},
				}, nil
			},
		})
		var rerr *ResolveError
		if !errors.As(err, &rerr) || rerr.Code != "truncated_observation" {
			t.Fatalf("expected truncated_observation, got: %v", err)
		}
	})

	t.Run("sensitive policy target", func(t *testing.T) {
		clk := &fakeClock{now: time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)}
		_, _, err := ResolveNamedControl(context.Background(), ResolveOptions{
			Name:             "Passcode",
			SensitiveTargets: []computer.Selector{{Role: "text_field", Name: "Passcode"}},
			Now:              clk.Now,
			Sleep:            clk.Sleep,
			Observe: func(_ context.Context) (computer.Observation, error) {
				return computer.Observation{
					ID:       "obs-sens",
					Complete: true,
					Nodes:    []computer.Node{{ID: "n1", Role: "text_field", Name: "Passcode", Enabled: true}},
				}, nil
			},
		})
		var rerr *ResolveError
		if !errors.As(err, &rerr) || rerr.Code != "sensitive_control" {
			t.Fatalf("expected sensitive_control, got: %v", err)
		}
	})

	t.Run("password role refused immediately", func(t *testing.T) {
		clk := &fakeClock{now: time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)}
		_, _, err := ResolveNamedControl(context.Background(), ResolveOptions{
			Name:  "PIN",
			Now:   clk.Now,
			Sleep: clk.Sleep,
			Observe: func(_ context.Context) (computer.Observation, error) {
				return computer.Observation{
					ID:       "obs-pw",
					Complete: true,
					Nodes:    []computer.Node{{ID: "n1", Role: "password_text", Name: "PIN", Enabled: true}},
				}, nil
			},
		})
		var rerr *ResolveError
		if !errors.As(err, &rerr) || rerr.Code != "sensitive_control" {
			t.Fatalf("expected sensitive_control for password role, got: %v", err)
		}
	})
}
