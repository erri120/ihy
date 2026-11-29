// Client retry behavior: transient failures (5xx responses, network
// errors, per-attempt timeouts) retry with backoff; 404, caller
// cancellation and systemic failures (the cache database) return
// immediately. Backoff is zeroed so tests run in real time; attempts
// are counted via channels, never sleeps.
package musicbrainz

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// attemptCounter is a RoundTripper stub: each call runs behavior and
// records the attempt number on a channel.
type attemptCounter struct {
	calls    chan int
	behavior func(n int) (*http.Response, error)
}

func (a *attemptCounter) RoundTrip(req *http.Request) (*http.Response, error) {
	n := len(a.calls) + 1
	a.calls <- n
	return a.behavior(n)
}

func newClient(t *testing.T, behavior func(n int) (*http.Response, error)) (*Client, chan int) {
	t.Helper()
	calls := make(chan int, 64)
	c := NewClient(DefaultBaseURL, "test", &attemptCounter{calls: calls, behavior: behavior})
	c.backoff = func(int) time.Duration { return 0 }
	return c, calls
}

func statusResponse(code int) *http.Response {
	return &http.Response{
		StatusCode: code,
		Body:       io.NopCloser(strings.NewReader("")),
		Header:     http.Header{},
	}
}

func TestGetRetriesTransient(t *testing.T) {
	c, calls := newClient(t, func(n int) (*http.Response, error) {
		if n < 3 {
			return statusResponse(http.StatusServiceUnavailable), nil
		}
		return statusResponse(http.StatusOK), nil
	})
	body, err := c.get(context.Background(), "/ws/2/recording/x")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	_ = body
	if got := len(calls); got != 3 {
		t.Errorf("attempts = %d, want 3", got)
	}
}

func TestGetRetriesNetworkErrors(t *testing.T) {
	c, calls := newClient(t, func(n int) (*http.Response, error) {
		if n == 1 {
			return nil, fmt.Errorf("dial tcp: connection reset by peer")
		}
		return statusResponse(http.StatusOK), nil
	})
	if _, err := c.get(context.Background(), "/ws/2/artist/x"); err != nil {
		t.Fatalf("get: %v", err)
	}
	if got := len(calls); got != 2 {
		t.Errorf("attempts = %d, want 2", got)
	}
}

func TestGetRetriesExhausted(t *testing.T) {
	c, calls := newClient(t, func(int) (*http.Response, error) {
		return statusResponse(http.StatusServiceUnavailable), nil
	})
	_, err := c.get(context.Background(), "/ws/2/recording/x")
	if !errors.Is(err, ErrTransient) {
		t.Fatalf("err = %v, want ErrTransient", err)
	}
	if got := len(calls); got != maxAttempts {
		t.Errorf("attempts = %d, want %d", got, maxAttempts)
	}
}

func TestGetPerAttemptTimeoutIsTransient(t *testing.T) {
	// A hung upstream surfaces as a per-attempt timeout with a live
	// parent: retried, and if it never recovers the error is
	// transient (the resolver skips and counts it).
	c, calls := newClient(t, func(int) (*http.Response, error) {
		return nil, context.DeadlineExceeded
	})
	_, err := c.get(context.Background(), "/ws/2/recording/x")
	if !errors.Is(err, ErrTransient) {
		t.Fatalf("err = %v, want ErrTransient", err)
	}
	if got := len(calls); got != maxAttempts {
		t.Errorf("attempts = %d, want %d", got, maxAttempts)
	}
}

func TestGetNoRetryNotFound(t *testing.T) {
	c, calls := newClient(t, func(int) (*http.Response, error) {
		return statusResponse(http.StatusNotFound), nil
	})
	_, err := c.get(context.Background(), "/ws/2/recording/x")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
	if got := len(calls); got != 1 {
		t.Errorf("attempts = %d, want 1 (404 is never retried)", got)
	}
}

func TestGetNoRetryClientError(t *testing.T) {
	c, calls := newClient(t, func(int) (*http.Response, error) {
		return statusResponse(http.StatusBadRequest), nil
	})
	_, err := c.get(context.Background(), "/ws/2/recording/x")
	if errors.Is(err, ErrTransient) {
		t.Fatalf("a 400 must not be transient: %v", err)
	}
	if got := len(calls); got != 1 {
		t.Errorf("attempts = %d, want 1", got)
	}
}

func TestGetNoRetryCacheDBFailure(t *testing.T) {
	// The caching transport marks its own failures systemic; retrying
	// them only burns the backoff budget.
	c, calls := newClient(t, func(int) (*http.Response, error) {
		return nil, fmt.Errorf("%w: read mb_cache: connection refused", errCacheDown)
	})
	_, err := c.get(context.Background(), "/ws/2/recording/x")
	if errors.Is(err, ErrTransient) {
		t.Fatalf("a cache DB failure must not be transient: %v", err)
	}
	if got := len(calls); got != 1 {
		t.Errorf("attempts = %d, want 1", got)
	}
}

func TestGetCallerCancelWinsOverBackoff(t *testing.T) {
	// Cancel the parent context while the (real, non-zero) backoff is
	// running: get must return promptly with the context error, not
	// wait out the backoff or retry.
	calls := make(chan int, 64)
	c := NewClient(DefaultBaseURL, "test", &attemptCounter{
		calls: calls,
		behavior: func(int) (*http.Response, error) {
			return statusResponse(http.StatusServiceUnavailable), nil
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-calls // first attempt settled, backoff (2s) starts
		cancel()
	}()
	start := time.Now()
	_, err := c.get(ctx, "/ws/2/recording/x")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if time.Since(start) > time.Second {
		t.Errorf("get took %s after cancellation; backoff must honor ctx", time.Since(start))
	}
}
