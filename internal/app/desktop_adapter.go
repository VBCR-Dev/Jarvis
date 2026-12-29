package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// DesktopAdapter adapts general native desktop and browser profiles that attach
// to an existing process PID under a reviewed PolicyDocument with flexible
// window title matching.
type DesktopAdapter struct {
	AppName string
}

func (d *DesktopAdapter) Application() string { return d.AppName }

func (d *DesktopAdapter) ResolveBinding(a *App, _ string, p Profile, raw []byte) (tenantBinding, error) {
	return resolveDesktopBinding(a, p, raw, nil)
}

func (d *DesktopAdapter) ValidateStartOptions(req StartRequest, _ tenantBinding) error {
	if req.Fault != "" && req.Fault != "none" {
		return errors.New("fault injection is not supported by desktop adapter")
	}
	if req.Variant != "" && req.Variant != "none" {
		return errors.New("ui variant is not supported by desktop adapter")
	}
	if req.PID == 0 {
		return errors.New("desktop target requires an existing pid")
	}
	return nil
}

func (d *DesktopAdapter) ValidateDiscoveryOptions(req DiscoveryRequest, _ tenantBinding) error {
	if req.PID == 0 {
		return errors.New("desktop target requires an existing pid")
	}
	return nil
}

func (d *DesktopAdapter) ValidateProgram(p *workflow.Program, binding tenantBinding) error {
	policy := binding.Policy
	profile := binding.Profile
	for _, step := range p.Capability().Steps {
		if step.Kind == "conclude" {
			if !policy.AllowsStepKind(step.Kind) {
				return fmt.Errorf("step %s uses kind %q outside reviewed policy", step.ID, step.Kind)
			}
			continue
		}
		if !policy.AllowsStepKind(step.Kind) {
			return fmt.Errorf("step %s uses kind %q outside reviewed policy", step.ID, step.Kind)
		}
		if !policy.AllowsEffect(step.Effect) {
			return fmt.Errorf("step %s uses effect %q outside reviewed policy", step.ID, step.Effect)
		}
		selector := p.Capability().Targets[step.Target]
		if step.Kind == "extract" || step.Kind == "assert" || step.Kind == "branch" || step.Kind == "wait" {
			continue
		}
		if (step.Kind == "set_value" || step.Kind == "type_text") && len(policy.EditableFields) > 0 {
			if !policyAllowsEditableLadder(policy, selector) {
				return errors.New("binding permits value entry only in reviewed editable fields")
			}
		}
		if step.Effect == "change" {
			continue
		}
		if len(profile.ReadOnlyTargets) > 0 && !profileAllowsReadLadder(profile, selector) {
			return fmt.Errorf("read-effect step %s lacks a trusted profile binding", step.ID)
		}
	}
	return nil
}

func (d *DesktopAdapter) PrivacyPolicy(binding tenantBinding, inputs map[string]workflow.Value) computer.PrivacyPolicy {
	return defaultPrivacyPolicy(binding.Policy, inputs)
}

type desktopSession struct {
	client              *computer.Client
	session             computer.Session
	ignoreCleanupErrors bool
}

func (s *desktopSession) Client() *computer.Client  { return s.client }
func (s *desktopSession) Session() computer.Session { return s.session }

func (s *desktopSession) Close(failure *error, resolve func() computer.Session) {
	if s == nil {
		return
	}
	target := s.session
	if resolve != nil {
		if resolved := resolve(); resolved.ID != "" {
			target = resolved
		}
	}
	if s.client != nil {
		c, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_, err := s.client.Control(c, target, "detach")
		cancel()
		if err != nil && !s.ignoreCleanupErrors && failure != nil && *failure == nil {
			*failure = err
		}
	}
}

func matchesFlexibleWindowTitle(actual, expected string) bool {
	if actual == "" || expected == "" {
		return false
	}
	return actual == expected || strings.Contains(actual, expected)
}

func (d *DesktopAdapter) OpenSession(ctx context.Context, a *App, opts TargetSessionOptions) (TargetSession, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if opts.PID == 0 {
		return nil, errors.New("desktop target requires an existing pid")
	}
	client, err := a.broker()
	if err != nil {
		return nil, err
	}
	session, admission, err := client.AttachFocusedReady(ctx, opts.RunID, opts.PID, opts.ReadOnlyTargets)
	if opts.OnAdmission != nil {
		opts.OnAdmission(admission)
	}
	if err != nil {
		err = errors.Join(err, a.discardBroker(client))
		return nil, err
	}
	ds := &desktopSession{
		client:              client,
		session:             session,
		ignoreCleanupErrors: opts.IgnoreCleanupErrors,
	}
	if !matchesFlexibleWindowTitle(session.Window.Title, opts.ExpectedTitle) {
		var mismatchErr error
		if opts.MismatchError != nil {
			mismatchErr = opts.MismatchError(session.Window.Title)
		} else {
			mismatchErr = fmt.Errorf("attached window %q does not match expected title %q", session.Window.Title, opts.ExpectedTitle)
		}
		ds.Close(&mismatchErr, nil)
		return nil, mismatchErr
	}
	return ds, nil
}
