package providers

import (
	"context"
	"io"
	"math"
	"net/http"
	"sync"
	"time"

	"github.com/kayiik/llmgw-core/extension"
)

// DefaultUpstreamTimeout is how long a provider's answer may take to begin,
// and then pause between two reads, when the operation carries no timeout.
const DefaultUpstreamTimeout = 300 * time.Second

// upstreamTimeout is the timeout the operation on ctx carries, which the
// product sent in extension.HeaderTimeout, or DefaultUpstreamTimeout.
func upstreamTimeout(ctx context.Context) time.Duration {
	if timeout := extension.TimeoutFrom(ctx); timeout > 0 {
		return timeout
	}
	return DefaultUpstreamTimeout
}

// sendInference sends an inference request through client and waits for
// the answer as the operation's timeout says: the answer may take that long
// to begin, and then pause that long between two reads. An answer that keeps
// arriving is never cut, however long it runs, so client's own Timeout,
// which would cut it, does not apply; it still bounds the client's catalog,
// session and refresh requests. Closing the answer's body ends the request.
func sendInference(client *http.Client, request *http.Request) (*http.Response, error) {
	wait := upstreamTimeout(request.Context())
	unbounded := *client
	unbounded.Timeout = 0
	ctx, cancel := context.WithCancelCause(request.Context())
	timer := time.AfterFunc(wait, func() { cancel(&upstreamWaitError{wait: wait}) })
	response, err := unbounded.Do(request.WithContext(ctx))
	if !timer.Stop() {
		cause := context.Cause(ctx)
		cancel(cause)
		if err == nil {
			_ = response.Body.Close()
		}
		return nil, cause
	}
	if err != nil {
		cancel(nil)
		return nil, err
	}
	response.Body = newIdleBody(response.Body, wait, func() { cancel(nil) })
	return response, nil
}

// upstreamWaitError ends a request whose answer did not begin, or paused,
// for the operation's timeout.
type upstreamWaitError struct {
	wait  time.Duration
	begun bool
}

func (e *upstreamWaitError) Error() string {
	if e.begun {
		return "the provider sent nothing for " + e.wait.String()
	}
	return "the provider's answer did not begin within " + e.wait.String()
}

// idleBody is an answer whose reads wait at most idle: a timer closes the
// body under a read that waits longer, which ends the read with an
// upstreamWaitError. Only time spent waiting for the provider counts, so a
// reader that is slow to ask for more never ends its own answer. Close
// releases the request.
type idleBody struct {
	body    io.ReadCloser
	idle    time.Duration
	timer   *time.Timer
	release func()

	mu      sync.Mutex
	expired bool
	closed  bool
}

func newIdleBody(body io.ReadCloser, idle time.Duration, release func()) *idleBody {
	b := &idleBody{body: body, idle: idle, release: release}
	b.timer = time.AfterFunc(math.MaxInt64, b.expire)
	b.timer.Stop()
	return b
}

func (b *idleBody) expire() {
	b.mu.Lock()
	b.expired = true
	b.mu.Unlock()
	_ = b.body.Close()
}

func (b *idleBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	if b.expired {
		b.mu.Unlock()
		return 0, &upstreamWaitError{wait: b.idle, begun: true}
	}
	b.timer.Reset(b.idle)
	b.mu.Unlock()
	n, err := b.body.Read(p)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.timer.Stop() || b.closed {
		return n, err
	}
	// The timer fired during the read: the body is closed, or closing.
	return n, &upstreamWaitError{wait: b.idle, begun: true}
}

func (b *idleBody) Close() error {
	b.mu.Lock()
	b.closed = true
	b.timer.Stop()
	b.mu.Unlock()
	defer b.release()
	return b.body.Close()
}
