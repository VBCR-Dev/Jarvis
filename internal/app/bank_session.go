package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
)

type appSessionOptions struct {
	RunID               string
	Application         string
	Tenant              string
	PID                 uint32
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
	pid := opts.PID
	if pid == 0 && opts.Application != BankApplication {
		return nil, errPIDRequired(opts.Application)
	}
	client, err := a.broker()
	if err != nil {
		return nil, err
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
	// No deadline of Jarvis's own: AttachFocusedReady bounds itself (25 s) and
	// lets an attempt in flight finish, where a shorter deadline here would cut
	// it off and retire the broker for a slow window instead of reporting it.
	var (
		session   computer.Session
		admission computer.AttachmentReadiness
	)
	if opts.Sandbox != nil {
		session, admission, err = attachFocusedWithSandbox(ctx, client, opts.RunID, pid, opts.ReadOnlyTargets, opts.Sandbox)
	} else {
		session, admission, err = client.AttachFocusedReady(ctx, opts.RunID, pid, opts.ReadOnlyTargets)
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
	if !opts.WindowMatcher.Matches(session.Window) {
		var mismatchErr error
		if opts.MismatchError != nil {
			mismatchErr = opts.MismatchError(session.Window)
		} else {
			mismatchErr = fmt.Errorf("attached window %q (%s) does not match expected %s", session.Window.Title, session.Window.ProcessIdentity, opts.WindowMatcher.describe())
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

// attachFocusedWithSandbox sends the reviewed SandboxManifest on the broker
// attach payload using the exact desktop-core Attach schema.
func attachFocusedWithSandbox(ctx context.Context, client *computer.Client, runID string, pid uint32, readOnly []computer.Selector, sandbox *SandboxManifest) (computer.Session, computer.AttachmentReadiness, error) {
	if runID == "" || pid == 0 {
		return computer.Session{}, computer.AttachmentReadiness{}, errors.New("run identity and target PID required")
	}
	if readOnly == nil {
		readOnly = []computer.Selector{}
	}
	payload, err := json.Marshal(struct {
		PID      uint32              `json:"pid"`
		ReadOnly []computer.Selector `json:"read_only_targets"`
		Focus    bool                `json:"focus"`
		Sandbox  *SandboxManifest    `json:"sandbox,omitempty"`
	}{pid, readOnly, true, sandbox})
	if err != nil {
		return computer.Session{}, computer.AttachmentReadiness{}, err
	}
	var diag computer.AttachmentReadiness
	for attempt := 1; attempt <= 32; attempt++ {
		diag.Attempts = attempt
		s := computer.Session{RunID: runID}
		raw, callErr := client.Call(ctx, "attach", &s, payload)
		if callErr == nil {
			if err := json.Unmarshal(raw, &s); err != nil {
				return s, diag, err
			}
			s.RunID = runID
			if s.ID == "" || s.Epoch == 0 || s.Window.PID != pid {
				return s, diag, errors.New("invalid native attachment identity")
			}
			return s, diag, nil
		}
		var native *computer.BrokerError
		if !errors.As(callErr, &native) || native.Delivery != "not_sent" ||
			(native.Code != "window_missing" && native.Code != "window_ambiguous" && native.Code != "accessibility_pending") {
			return computer.Session{}, diag, callErr
		}
		diag.LastTransientCode = native.Code
		if attempt == 32 {
			return computer.Session{}, diag, fmt.Errorf("native attachment readiness exhausted after %d attempts: %w", diag.Attempts, callErr)
		}
		select {
		case <-ctx.Done():
			return computer.Session{}, diag, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
	return computer.Session{}, diag, errors.New("native attachment readiness exhausted")
}
