package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
)

type appSessionOptions struct {
	RunID               string
	Application         string
	Tenant              string
	PID                 uint32
	Mode                computer.SessionMode
	BankDirName         string
	ExtraArgs           []string
	ReadOnlyTargets     []computer.Selector
	WindowMatcher       WindowMatcher
	Sandbox             *SandboxManifest
	OnAdmission         func(computer.AttachmentReadiness)
	MismatchError       func(actual computer.Window) error
	IgnoreCleanupErrors bool
}

type appSession struct {
	client              *computer.Client
	session             computer.Session
	bank                *ownedBank
	ignoreCleanupErrors bool
}

// openAppSession is the only way Jarvis opens a desktop session. The synthetic
// bank is launched when no PID is given; every other application is attached by
// PID. A window that does not match the reviewed matcher is detached.
func (a *App) openAppSession(ctx context.Context, opts appSessionOptions) (*appSession, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	mode, err := computer.NormalizeSessionMode(opts.Mode)
	if err != nil {
		return nil, err
	}
	pid := opts.PID
	if pid == 0 && opts.Application != BankApplication {
		return nil, errPIDRequired(opts.Application)
	}
	client, err := a.broker()
	if err != nil {
		return nil, err
	}
	probeCtx, probeCancel := context.WithTimeout(ctx, 5*time.Second)
	probe, probeErr := client.Probe(probeCtx)
	probeCancel()
	if probeErr != nil {
		return nil, errors.Join(fmt.Errorf("broker probe failed: %w", probeErr), a.discardBroker(client))
	}
	if !hasPreEncodePasswordMasking(probe) {
		return nil, errors.Join(errors.New("broker does not advertise pre-encode password-manager masking"), a.discardBroker(client))
	}
	var bank *ownedBank
	if pid == 0 {
		dirName := opts.BankDirName
		if dirName == "" {
			dirName = opts.RunID
		}
		bankDir := filepath.Join(a.cfg.Root, ".local", "bank", dirName)
		if err = os.MkdirAll(bankDir, 0700); err != nil {
			return nil, err
		}
		args := []string{"--tenant", opts.Tenant, "--state", filepath.Join(bankDir, "state.json")}
		args = append(args, opts.ExtraArgs...)
		bank, err = startOwnedBank(ctx, a.cfg.Bank, args...)
		if err != nil {
			return nil, err
		}
		pid = uint32(bank.cmd.Process.Pid)
	}
	// No deadline of Jarvis's own: AttachReadyWithMode bounds itself (25 s) and
	// lets an attempt in flight finish, where a shorter deadline here would cut
	// it off and retire the broker for a slow window instead of reporting it.
	var (
		session   computer.Session
		admission computer.AttachmentReadiness
	)
	if opts.Sandbox != nil {
		session, admission, err = attachWithSandbox(ctx, client, opts.RunID, pid, opts.ReadOnlyTargets, mode, opts.Sandbox)
	} else {
		session, admission, err = client.AttachReadyWithMode(ctx, opts.RunID, pid, opts.ReadOnlyTargets, mode)
	}
	if opts.OnAdmission != nil {
		opts.OnAdmission(admission)
	}
	if err != nil {
		err = bank.admissionError(err)
		err = errors.Join(err, a.discardBroker(client))
		stopErr := bank.stop()
		if !opts.IgnoreCleanupErrors && stopErr != nil {
			err = errors.Join(err, stopErr)
		}
		return nil, err
	}
	as := &appSession{
		client:              client,
		session:             session,
		bank:                bank,
		ignoreCleanupErrors: opts.IgnoreCleanupErrors,
	}
	// Match the window that will be observed: captures are bound to the
	// session's surface, so a reply that names another window must not pass here.
	window, isWindow := session.EffectiveSurface().OSWindow()
	if !isWindow || window.PID != pid || !opts.WindowMatcher.Matches(window) {
		var mismatchErr error
		if opts.MismatchError != nil {
			mismatchErr = opts.MismatchError(window)
		} else {
			mismatchErr = fmt.Errorf("attached window %q (%s) does not match expected %s", window.Title, window.ProcessIdentity, opts.WindowMatcher.describe())
		}
		as.close(&mismatchErr, nil)
		return nil, mismatchErr
	}
	return as, nil
}

func (s *appSession) close(failure *error, resolve func() computer.Session) {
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
	stopErr := s.bank.stop()
	if !s.ignoreCleanupErrors && failure != nil && stopErr != nil {
		*failure = errors.Join(*failure, stopErr)
	}
}

const (
	sandboxAttachWindow  = 25 * time.Second
	sandboxAttachGrace   = 10 * time.Second
	sandboxAttachBackoff = 250 * time.Millisecond
)

// errSandboxUnsupported reports a broker that does not know the sandbox field.
// Jarvis never falls back to attaching without the reviewed sandbox.
var errSandboxUnsupported = errors.New("the policy declares a sandbox, but this native broker does not support sandbox manifests; refusing to attach without it")

// attachWithSandbox sends the reviewed SandboxManifest with the attach
// request. It keeps the bounds and retry rules of Client.AttachReadyWithMode,
// which has no sandbox parameter.
//
// The broker Jarvis pins refuses unknown attach fields, so there a policy that
// declares a sandbox cannot attach at all. That is the intended result: an older
// broker must not turn a reviewed sandbox into no sandbox.
func attachWithSandbox(ctx context.Context, client *computer.Client, runID string, pid uint32, readOnly []computer.Selector, mode computer.SessionMode, sandbox *SandboxManifest) (computer.Session, computer.AttachmentReadiness, error) {
	var diag computer.AttachmentReadiness
	if runID == "" || pid == 0 {
		return computer.Session{}, diag, errors.New("run identity and target PID required")
	}
	if readOnly == nil {
		readOnly = []computer.Selector{}
	}
	// Drive is every broker's default and is left off the wire, as the client
	// does; any other mode is named, so a broker without modes refuses it.
	wireMode := mode
	if mode == computer.ModeDrive {
		wireMode = ""
	}
	payload, err := json.Marshal(struct {
		PID      uint32               `json:"pid"`
		ReadOnly []computer.Selector  `json:"read_only_targets"`
		Focus    bool                 `json:"focus"`
		Mode     computer.SessionMode `json:"mode,omitempty"`
		Sandbox  *SandboxManifest     `json:"sandbox"`
	}{pid, readOnly, mode.RequiresForeground(), wireMode, sandbox})
	if err != nil {
		return computer.Session{}, diag, err
	}
	call, cancelCall := context.WithTimeout(ctx, sandboxAttachWindow+sandboxAttachGrace)
	defer cancelCall()
	window, cancelWindow := context.WithTimeout(call, sandboxAttachWindow)
	defer cancelWindow()
	for {
		diag.Attempts++
		s := computer.Session{RunID: runID, Mode: mode}
		raw, callErr := client.Call(call, "attach", &s, payload)
		if callErr == nil {
			if err := json.Unmarshal(raw, &s); err != nil {
				return s, diag, err
			}
			s.RunID = runID
			if s.Mode != mode {
				return s, diag, fmt.Errorf("broker attached in %q mode, want %q", s.Mode, mode)
			}
			if s.ID == "" || s.Epoch == 0 || s.Window.PID != pid {
				return s, diag, errors.New("invalid native attachment identity")
			}
			return s, diag, nil
		}
		var native *computer.BrokerError
		if !errors.As(callErr, &native) || native.Delivery != "not_sent" {
			return computer.Session{}, diag, callErr
		}
		switch native.Code {
		case "window_missing", "window_ambiguous", "accessibility_pending":
		case "invalid_request":
			if strings.Contains(native.Message, "unknown field `sandbox`") {
				return computer.Session{}, diag, fmt.Errorf("%w: %w", errSandboxUnsupported, callErr)
			}
			return computer.Session{}, diag, callErr
		default:
			return computer.Session{}, diag, callErr
		}
		diag.LastTransientCode = native.Code
		timer := time.NewTimer(sandboxAttachBackoff)
		select {
		case <-window.Done():
			timer.Stop()
			return computer.Session{}, diag, fmt.Errorf("native attachment not ready after %d attempt(s): last reason %s: %w", diag.Attempts, diag.LastTransientCode, window.Err())
		case <-timer.C:
		}
	}
}

func hasPreEncodePasswordMasking(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var payload struct {
		ScreenCapture struct {
			PreEncodePasswordMasking bool `json:"pre_encode_password_masking"`
		} `json:"screen_capture"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return false
	}
	return payload.ScreenCapture.PreEncodePasswordMasking
}
