package app

import (
	"context"
	"sync"
	"time"
)

// backgroundWork counts the work an App does after it has answered: started
// tasks and the memory of finished runs. Close waits for it within a bound.
type backgroundWork struct {
	mu     sync.Mutex
	ctx    context.Context
	cancel context.CancelFunc
	idle   chan struct{} // closed when running reaches zero; nil while it is zero
	count  int
	closed bool
}

// start runs fn, and reports false without running it once the App is closing.
// The context fn gets ends only when Close gives up waiting. A panic in fn ends
// that work and nothing else.
func (b *backgroundWork) start(fn func(ctx context.Context)) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return false
	}
	if b.ctx == nil {
		b.ctx, b.cancel = context.WithCancel(context.Background())
	}
	if b.count == 0 {
		b.idle = make(chan struct{})
	}
	b.count++
	ctx := b.ctx
	go func() {
		defer func() {
			_ = recover()
			b.mu.Lock()
			defer b.mu.Unlock()
			if b.count--; b.count == 0 {
				close(b.idle)
				b.idle = nil
			}
		}()
		fn(ctx)
	}()
	return true
}

// wait reports whether everything started so far finished within d.
func (b *backgroundWork) wait(d time.Duration) bool {
	b.mu.Lock()
	idle := b.idle
	b.mu.Unlock()
	if idle == nil {
		return true
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-idle:
		return true
	case <-timer.C:
		return false
	}
}

// close refuses new work, waits up to d for the rest, then cancels it and waits
// briefly for it to notice.
func (b *backgroundWork) close(d time.Duration) bool {
	b.mu.Lock()
	b.closed = true
	cancel := b.cancel
	b.mu.Unlock()
	if cancel == nil {
		return true
	}
	defer cancel()
	if b.wait(d) {
		return true
	}
	cancel()
	return b.wait(time.Second)
}
