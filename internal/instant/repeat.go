package instant

import (
	"sync"
	"time"
)

// RepeatWindow is the maximum age of a prior scroll vector eligible for
// "again", "a little more", and "another page" repeat commands.
const RepeatWindow = 15 * time.Second

// RepeatState tracks per-session scroll repeat state with a 15-second expiry.
type RepeatState struct {
	mu           sync.Mutex
	lastScrollDX int32
	lastScrollDY int32
	lastScrollAt time.Time
}

// RecordScroll records the most recent scroll vector for this session.
func (r *RepeatState) RecordScroll(dx, dy int32, now time.Time) {
	if dx == 0 && dy == 0 {
		return
	}
	if now.IsZero() {
		now = time.Now()
	}
	r.mu.Lock()
	r.lastScrollDX = dx
	r.lastScrollDY = dy
	r.lastScrollAt = now
	r.mu.Unlock()
}

// Resolve computes the scroll vector for a repeat command if a prior scroll
// occurred within RepeatWindow (15s).
func (r *RepeatState) Resolve(kind RepeatKind, now time.Time) (dx, dy int32, ok bool) {
	if now.IsZero() {
		now = time.Now()
	}
	r.mu.Lock()
	lastDX, lastDY, lastAt := r.lastScrollDX, r.lastScrollDY, r.lastScrollAt
	r.mu.Unlock()

	if lastAt.IsZero() || (lastDX == 0 && lastDY == 0) {
		return 0, 0, false
	}
	if now.Sub(lastAt) > RepeatWindow || now.Before(lastAt) {
		return 0, 0, false
	}
	switch kind {
	case RepeatAgain:
		return lastDX, lastDY, true
	case RepeatLittleMore:
		return halfScroll(lastDX), halfScroll(lastDY), true
	case RepeatAnotherPage:
		if lastDY != 0 {
			if lastDY < 0 {
				return 0, -DefaultPageScroll, true
			}
			return 0, DefaultPageScroll, true
		}
		if lastDX < 0 {
			return -DefaultPageScroll, 0, true
		}
		return DefaultPageScroll, 0, true
	default:
		return 0, 0, false
	}
}

func halfScroll(v int32) int32 {
	if v == 0 {
		return 0
	}
	half := v / 2
	if half == 0 {
		if v > 0 {
			return 1
		}
		return -1
	}
	return half
}
