package transfer

import (
	"context"
	"io"
	"net/http"
	"sync"
	"time"
)

const transferIdleTimeout = 2 * time.Minute

// An inactivity watchdog is scoped to an individual attempt, not the total
// transfer. Progress in either direction renews its deadline; a silent
// connection is cancelled so the existing retry loop can resume safely.
type progressWatch struct {
	mu       sync.Mutex
	timeout  time.Duration
	deadline time.Time
	timer    *time.Timer
	cancel   context.CancelFunc
	closed   bool
}

func watchProgress(ctx context.Context, timeout time.Duration) (context.Context, *progressWatch) {
	ctx, cancel := context.WithCancel(ctx)
	w := &progressWatch{timeout: timeout, deadline: time.Now().Add(timeout), cancel: cancel}
	// Start under the mutex so even a very short test deadline cannot invoke
	// expire before the timer has been assigned.
	w.mu.Lock()
	w.timer = time.AfterFunc(timeout, w.expire)
	w.mu.Unlock()
	return ctx, w
}

func (w *progressWatch) progress() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.closed {
		w.deadline = time.Now().Add(w.timeout)
		w.timer.Reset(w.timeout)
	}
}

func (w *progressWatch) expire() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}
	// Reset may race a previously scheduled expiration. Check the current
	// deadline under the same mutex before cancelling a healthy connection.
	if remaining := time.Until(w.deadline); remaining > 0 {
		w.timer.Reset(remaining)
		return
	}
	w.closed = true
	w.timer.Stop()
	w.cancel()
}

func (w *progressWatch) close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.closed {
		w.closed = true
		w.timer.Stop()
		w.cancel()
	}
}

type progressBody struct {
	io.ReadCloser
	watch    *progressWatch
	response bool
}

func (b progressBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.watch.progress()
	}
	return n, err
}

func (b progressBody) Close() error {
	if b.response {
		b.watch.close()
	}
	return b.ReadCloser.Close()
}

// Closing the request body after sending it must not stop the watchdog:
// a peer can leave the response body stalled after sending its headers.
func doWithProgress(ctx context.Context, cl *http.Client, req *http.Request, idle time.Duration) (*http.Response, error) {
	attempt, w := watchProgress(ctx, idle)
	req = req.WithContext(attempt)
	if req.Body != nil && req.Body != http.NoBody {
		req.Body = progressBody{ReadCloser: req.Body, watch: w}
	}
	resp, err := cl.Do(req)
	if err != nil {
		w.close()
		return nil, err
	}
	w.progress()
	resp.Body = progressBody{ReadCloser: resp.Body, watch: w, response: true}
	return resp, nil
}
