package app

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
)

// AXUpdateSource is an optional lightweight subscription hook that a
// computer.Desktop implementation may expose to push accessibility element
// table updates as they happen, eliminating fixed polling sleeps.
type AXUpdateSource interface {
	SubscribeAX(ctx context.Context) (<-chan computer.Observation, error)
}

// AXElementFingerprint computes a deterministic digest of the accessibility
// element table (ax.elements) without requiring screenshot pixel diffs.
// Modeled on Freefall PR #3409 and PR #109.
func AXElementFingerprint(nodes []computer.Node) string {
	if len(nodes) == 0 {
		return ""
	}
	h := sha256.New()
	sorted := make([]computer.Node, len(nodes))
	copy(sorted, nodes)
	slices.SortFunc(sorted, func(a, b computer.Node) int {
		if c := cmp.Compare(a.ID, b.ID); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Role, b.Role); c != 0 {
			return c
		}
		return cmp.Compare(a.Name, b.Name)
	})
	for _, n := range sorted {
		val := ""
		if n.Value != nil {
			val = *n.Value
		}
		idAttr := ""
		if n.Identifier != nil {
			idAttr = *n.Identifier
		}
		fmt.Fprintf(h, "%s|%s|%s|%s|%s|%t|%t", n.ID, n.Role, n.Name, val, idAttr, n.Enabled, n.Editable)
		if n.Bounds != nil {
			fmt.Fprintf(h, "|%.1f,%.1f,%.1f,%.1f", n.Bounds.X, n.Bounds.Y, n.Bounds.Width, n.Bounds.Height)
		}
		h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// AXWakeup broadcasts accessibility element-table updates to any pending
// Observe or step_done settle checks so they wake immediately instead of
// sleeping on fixed 100ms polling intervals.
type AXWakeup struct {
	mu          sync.Mutex
	latest      *computer.Observation
	fingerprint string
	seq         uint64
	notifyCh    chan struct{}
}

// NewAXWakeup constructs an empty AXWakeup hub.
func NewAXWakeup() *AXWakeup {
	return &AXWakeup{
		notifyCh: make(chan struct{}),
	}
}

// Notify records a sanitized observation and immediately wakes all waiters if
// ax.elements changed or a new observation arrived. Returns true if the AX
// element fingerprint changed relative to the previous observation.
func (w *AXWakeup) Notify(obs computer.Observation) bool {
	fp := AXElementFingerprint(obs.Nodes)
	w.mu.Lock()
	changed := w.latest == nil || fp != w.fingerprint
	cp := obs
	w.latest = &cp
	w.fingerprint = fp
	w.seq++
	close(w.notifyCh)
	w.notifyCh = make(chan struct{})
	w.mu.Unlock()
	return changed
}

// Latest returns the most recently notified observation and its AX element
// fingerprint.
func (w *AXWakeup) Latest() (computer.Observation, string, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.latest == nil {
		return computer.Observation{}, "", false
	}
	return *w.latest, w.fingerprint, true
}

// WaitForChange blocks until an AX update arrives whose element fingerprint
// differs from prevFingerprint (and satisfies predicate when non-nil), or until
// ctx is done. It never sleeps on fixed polling intervals.
func (w *AXWakeup) WaitForChange(ctx context.Context, prevFingerprint string, predicate func(computer.Observation) bool) (computer.Observation, bool, error) {
	for {
		w.mu.Lock()
		if w.latest != nil && w.fingerprint != prevFingerprint {
			obs := *w.latest
			if predicate == nil || predicate(obs) {
				w.mu.Unlock()
				return obs, true, nil
			}
		}
		ch := w.notifyCh
		w.mu.Unlock()

		select {
		case <-ctx.Done():
			return computer.Observation{}, false, ctx.Err()
		case <-ch:
		}
	}
}

// WaitNext blocks until any new Notify call arrives after the current sequence,
// or until ctx is done.
func (w *AXWakeup) WaitNext(ctx context.Context) (computer.Observation, error) {
	w.mu.Lock()
	startSeq := w.seq
	ch := w.notifyCh
	w.mu.Unlock()

	for {
		select {
		case <-ctx.Done():
			return computer.Observation{}, ctx.Err()
		case <-ch:
			w.mu.Lock()
			if w.seq > startSeq && w.latest != nil {
				obs := *w.latest
				w.mu.Unlock()
				return obs, nil
			}
			ch = w.notifyCh
			w.mu.Unlock()
		}
	}
}

// AttachAXSource subscribes to an optional AXUpdateSource on desktop and pumps
// sanitized observations into wakeup until ctx is cancelled or the source
// closes. Returns true if a push subscription was established.
func AttachAXSource(ctx context.Context, desktop any, privacy computer.PrivacyPolicy, wakeup *AXWakeup) bool {
	if wakeup == nil {
		return false
	}
	src, ok := desktop.(AXUpdateSource)
	if !ok {
		return false
	}
	ch, err := src.SubscribeAX(ctx)
	if err != nil || ch == nil {
		return false
	}
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case raw, ok := <-ch:
				if !ok {
					return
				}
				sanitized, err := computer.Sanitize(raw, privacy)
				if err != nil {
					continue
				}
				wakeup.Notify(sanitized)
			}
		}
	}()
	return true
}

// observeWithAXWakeup captures a sanitized observation, waking immediately on
// AX element notifications instead of sleeping on a fixed 100ms retry timer.
func observeWithAXWakeup(ctx context.Context, observer reconciliationObserver, s computer.Session, privacy computer.PrivacyPolicy, wakeup *AXWakeup) (computer.Observation, error) {
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		c, cancel := context.WithTimeout(ctx, 8*time.Second)
		raw, err := observer.Observe(c, s)
		cancel()
		if err == nil {
			sanitized, err := computer.Sanitize(raw, privacy)
			if err != nil {
				return computer.Observation{}, err
			}
			if wakeup != nil {
				wakeup.Notify(sanitized)
			}
			return sanitized, nil
		}
		lastErr = err
		if attempt == 2 {
			break
		}
		// Wait for an AX wakeup notification rather than sleeping unconditionally;
		// use a short bounded safety fallback only if no AX push arrives.
		if wakeup != nil {
			waitCtx, waitCancel := context.WithTimeout(ctx, 100*time.Millisecond)
			obs, waitErr := wakeup.WaitNext(waitCtx)
			waitCancel()
			if waitErr == nil {
				return obs, nil
			}
			if ctx.Err() != nil {
				return computer.Observation{}, ctx.Err()
			}
		} else {
			select {
			case <-ctx.Done():
				return computer.Observation{}, ctx.Err()
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	return computer.Observation{}, lastErr
}
