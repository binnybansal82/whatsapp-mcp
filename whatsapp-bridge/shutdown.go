package main

import (
	"context"
	"net/http"
	"sync"
	"time"
)

const defaultShutdownTimeout = 5 * time.Second

// sleepContext waits for d or returns false immediately if ctx is cancelled.
func sleepContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// bgTracker coordinates bridge background goroutines (history sync, contact
// sync, LID migration, app-state fetch) so shutdown cancels them and waits for
// them to finish before disconnecting or closing storage.
type bgTracker struct {
	ctx    context.Context
	cancel context.CancelFunc
	mu     sync.Mutex
	closed bool
	wg     sync.WaitGroup
}

func newBGTracker(parent context.Context) *bgTracker {
	ctx, cancel := context.WithCancel(parent)
	return &bgTracker{ctx: ctx, cancel: cancel}
}

// Go starts fn in a tracked goroutine unless shutdown has already started.
func (b *bgTracker) Go(fn func(context.Context)) bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	if b.closed || b.ctx.Err() != nil {
		b.mu.Unlock()
		return false
	}
	b.wg.Add(1)
	b.mu.Unlock()

	go func() {
		defer b.wg.Done()
		fn(b.ctx)
	}()
	return true
}

// Cancel marks the tracker closed to new tasks and cancels its context.
func (b *bgTracker) Cancel() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.closed = true
	b.mu.Unlock()
	b.cancel()
}

// CancelAndWait cancels all tracked background work and waits up to timeout for
// running tasks to finish. Returns true if all tasks exited within timeout.
func (b *bgTracker) CancelAndWait(timeout time.Duration) bool {
	if b == nil {
		return true
	}
	b.Cancel()

	done := make(chan struct{})
	go func() {
		b.wg.Wait()
		close(done)
	}()
	if timeout <= 0 {
		<-done
		return true
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

// shutdownBridge performs ordered graceful shutdown:
//  1. Stop accepting new HTTP requests and drain in-flight requests (while
//     simultaneously signalling background tasks to stop).
//  2. Wait for tracked background work to finish within timeout.
//  3. Disconnect the WhatsApp client (if any).
//  4. Close storage handles (if any).
//
// Returns true if HTTP shutdown succeeded without error and all background
// tasks finished before timeout.
func shutdownBridge(
	srv *http.Server,
	bg *bgTracker,
	disconnect func(),
	closeStorage func(),
	timeout time.Duration,
) bool {
	if timeout <= 0 {
		timeout = defaultShutdownTimeout
	}

	// Signal background tasks to begin unwinding immediately.
	if bg != nil {
		bg.Cancel()
	}

	httpOK := true
	if srv != nil {
		httpCtx, cancel := context.WithTimeout(context.Background(), timeout)
		if err := srv.Shutdown(httpCtx); err != nil {
			httpOK = false
		}
		cancel()
	}

	bgDone := true
	if bg != nil {
		bgDone = bg.CancelAndWait(timeout)
	}

	if disconnect != nil {
		disconnect()
	}
	if closeStorage != nil {
		closeStorage()
	}
	return httpOK && bgDone
}
