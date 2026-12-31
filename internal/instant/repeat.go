package instant

import (
	"sync"
	"time"
)

// RepeatWindow is the maximum age of a prior scroll vector eligible for
// "again", "a little more", and "another page" repeat commands.
const RepeatWindow = 15 * time.Second

// RepeatState remembers the last scroll. A scope is the window it was made in;
// a scroll in another one replaces it.
type RepeatState struct {
	mu      sync.Mutex
	scope   string
	control string
	scrollY int32
	at      time.Time
}

// Record remembers a scroll of a control.
func (r *RepeatState) Record(scope, control string, scrollY int32, now time.Time) {
	if scope == "" || scrollY == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.scope, r.control, r.scrollY, r.at = scope, control, scrollY, now
}

// Resolve gives the scroll that a repeat phrase asks for, if there was one in
// the same scope within RepeatWindow.
func (r *RepeatState) Resolve(scope string, kind RepeatKind, now time.Time) (control string, scrollY int32, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if scope == "" || scope != r.scope || now.Before(r.at) || now.Sub(r.at) > RepeatWindow {
		return "", 0, false
	}
	switch kind {
	case RepeatAgain:
		return r.control, r.scrollY, true
	case RepeatLittleMore:
		if half := r.scrollY / 2; half != 0 {
			return r.control, half, true
		}
		return r.control, r.scrollY, true
	case RepeatAnotherPage:
		if r.scrollY < 0 {
			return r.control, -DefaultPageScroll, true
		}
		return r.control, DefaultPageScroll, true
	default:
		return "", 0, false
	}
}
