package oci

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anchore/stereoscope/pkg/image"
)

func Test_retryPolicyFor(t *testing.T) {
	// the defaults are go-containerregistry's (defaultRetryBackoff in pkg/v1/remote/options.go,
	// v0.22.1), which it does not export. a caller setting one field must get them for the rest
	defaults := retryPolicy{attempts: 3, backoff: time.Second, factor: 3, jitter: 0.1, maxWait: time.Minute}
	with := func(change func(*retryPolicy)) retryPolicy {
		policy := defaults
		change(&policy)
		return policy
	}

	tests := []struct {
		name    string
		options image.RegistryOptions
		want    retryPolicy
		wantOK  bool
	}{
		{
			name: "nothing set leaves the retry to go-containerregistry",
		},
		{
			name:    "negative values are not a way to ask for something",
			options: image.RegistryOptions{RetryAttempts: -1, RetryBackoff: -time.Second},
		},
		{
			name:    "attempts alone keep the default backoff",
			options: image.RegistryOptions{RetryAttempts: 7},
			want:    with(func(p *retryPolicy) { p.attempts = 7 }),
			wantOK:  true,
		},
		{
			name:    "a single attempt is still a policy, one that never retries",
			options: image.RegistryOptions{RetryAttempts: 1},
			want:    with(func(p *retryPolicy) { p.attempts = 1 }),
			wantOK:  true,
		},
		{
			name:    "a backoff alone keeps the default attempts",
			options: image.RegistryOptions{RetryBackoff: 250 * time.Millisecond},
			want:    with(func(p *retryPolicy) { p.backoff = 250 * time.Millisecond }),
			wantOK:  true,
		},
		{
			name:    "both",
			options: image.RegistryOptions{RetryAttempts: 2, RetryBackoff: time.Minute},
			want:    with(func(p *retryPolicy) { p.attempts, p.backoff = 2, time.Minute }),
			wantOK:  true,
		},
		{
			name:    "negative attempts beside a backoff are the default",
			options: image.RegistryOptions{RetryAttempts: -4, RetryBackoff: time.Millisecond},
			want:    with(func(p *retryPolicy) { p.backoff = time.Millisecond }),
			wantOK:  true,
		},
		{
			name:    "a negative backoff beside attempts is the default",
			options: image.RegistryOptions{RetryAttempts: 5, RetryBackoff: -time.Millisecond},
			want:    with(func(p *retryPolicy) { p.attempts = 5 }),
			wantOK:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := retryPolicyFor(tt.options)
			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.want, got)

			// go-containerregistry's retry is switched off exactly when there is a policy to replace it
			if tt.wantOK {
				assert.Len(t, retryOptions(tt.options), 1)
			} else {
				assert.Nil(t, retryOptions(tt.options))
			}
		})
	}
}

func Test_retryPolicy_wait(t *testing.T) {
	policy, ok := retryPolicyFor(image.RegistryOptions{RetryAttempts: 10})
	require.True(t, ok)

	tests := []struct {
		name   string
		policy retryPolicy
		retry  int
		random float64
		want   time.Duration
	}{
		{name: "the first wait is the backoff", policy: policy, retry: 1, want: time.Second},
		{name: "the second is three times it", policy: policy, retry: 2, want: 3 * time.Second},
		{name: "the third nine", policy: policy, retry: 3, want: 9 * time.Second},
		{name: "the fourth twenty seven", policy: policy, retry: 4, want: 27 * time.Second},
		{name: "the fifth would be 81 seconds and is capped", policy: policy, retry: 5, want: time.Minute},
		{name: "growth far past what a Duration holds is still the cap", policy: policy, retry: 500, want: time.Minute},
		{name: "jitter adds up to a tenth", policy: policy, retry: 1, random: 0.5, want: 1050 * time.Millisecond},
		{name: "jitter scales with the wait", policy: policy, retry: 3, random: 0.5, want: 9450 * time.Millisecond},
		{name: "jitter does not carry a wait past the cap", policy: policy, retry: 4, random: 0.999, want: 29697300 * time.Microsecond},
		{
			name:   "a wait within the cap is pushed no further than it by jitter",
			policy: retryPolicy{backoff: 58 * time.Second, factor: 3, jitter: 0.1, maxWait: time.Minute},
			retry:  1,
			random: 0.999,
			want:   time.Minute,
		},
		{
			name:   "a backoff longer than the cap is the cap from the first wait",
			policy: retryPolicy{backoff: time.Hour, factor: 3, jitter: 0.1, maxWait: time.Minute},
			retry:  1,
			want:   time.Minute,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.policy.wait(tt.retry, tt.random))
		})
	}
}

// timeoutError is a net.Error that is a timeout and nothing else.
type timeoutError struct{}

func (timeoutError) Error() string   { return "timed out" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return false }

// temporaryError is what the net package returns for a failure it expects to pass.
type temporaryError struct{ temporary bool }

func (temporaryError) Error() string     { return "temporary" }
func (e temporaryError) Temporary() bool { return e.temporary }

func Test_retryCause(t *testing.T) {
	done, cancel := context.WithCancel(context.Background())
	cancel()

	tests := []struct {
		name   string
		ctx    context.Context
		status int
		err    error
		want   string
	}{
		{name: "a success", status: http.StatusOK},
		{name: "a missing manifest", status: http.StatusNotFound},
		{name: "rejected credentials", status: http.StatusUnauthorized},
		{name: "a rate limit", status: http.StatusTooManyRequests, want: "status 429"},
		{name: "an unavailable registry", status: http.StatusServiceUnavailable, want: "status 503"},
		{name: "an unavailable registry once the caller has gone", ctx: done, status: http.StatusServiceUnavailable},
		{name: "a connection closed before any response", err: io.EOF, want: "EOF"},
		{name: "a connection closed mid-response", err: fmt.Errorf("reading: %w", io.ErrUnexpectedEOF), want: "reading: unexpected EOF"},
		{name: "a broken pipe", err: &net.OpError{Op: "write", Err: syscall.EPIPE}, want: "write: broken pipe"},
		{name: "a reset connection", err: &net.OpError{Op: "read", Err: syscall.ECONNRESET}, want: "read: connection reset by peer"},
		{name: "a closed connection", err: net.ErrClosed, want: "use of closed network connection"},
		{name: "an error that says it is temporary", err: temporaryError{temporary: true}, want: "temporary"},
		{name: "an error that says it is not", err: temporaryError{}},
		{name: "a refused certificate", err: errors.New("x509: certificate signed by unknown authority")},
		{name: "a transport timeout", err: timeoutError{}, want: "timed out"},
		{name: "a wrapped transport timeout", err: fmt.Errorf("dial: %w", timeoutError{}), want: "dial: timed out"},
		{
			// what a dialer bounded by DialTimeout returns, the caller's own context still being live
			name: "a deadline that is not the caller's",
			err:  context.DeadlineExceeded,
			want: "context deadline exceeded",
		},
		{name: "a transport timeout once the caller has gone", ctx: done, err: timeoutError{}},
		{name: "a cancellation", ctx: done, err: context.Canceled},
		{
			name: "text a server chose is capped and escaped",
			err:  fmt.Errorf("%w: bad header \"\x1b[31m%s\"", io.ErrUnexpectedEOF, strings.Repeat("a", 500)),
			want: `unexpected EOF: bad header \"\x1b[31m` + strings.Repeat("a", 167) + "...",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := tt.ctx
			if ctx == nil {
				ctx = context.Background()
			}

			var resp *http.Response
			if tt.err == nil {
				resp = &http.Response{StatusCode: tt.status}
			}

			assert.Equal(t, tt.want, retryCause(ctx, resp, tt.err))
		})
	}
}

func Test_retryStatusCodes_matchGoContainerRegistry(t *testing.T) {
	// the list is a copy of one go-containerregistry does not export, so it is checked against what
	// the vendored version actually does: a status is in our list exactly when go-containerregistry,
	// left to its own retry with only the waits shortened, asks for it twice
	t.Setenv("DOCKER_CONFIG", t.TempDir())

	var status, requests atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/" {
			w.WriteHeader(http.StatusOK)
			return
		}
		requests.Add(1)
		w.WriteHeader(int(status.Load()))
	}))
	t.Cleanup(srv.Close)

	ref, err := name.ParseReference(strings.TrimPrefix(srv.URL, "http://") + "/my-image:the-tag")
	require.NoError(t, err)

	for code := 400; code < 600; code++ {
		status.Store(int64(code))
		requests.Store(0)

		_, err := remote.Head(ref, remote.WithRetryBackoff(remote.Backoff{Duration: time.Microsecond, Factor: 1, Steps: 2}))
		require.Error(t, err)

		_, ours := retryStatusCodes[code]
		assert.Equalf(t, requests.Load() == 2, ours, "status %d: go-containerregistry sent %d requests", code, requests.Load())
	}
}

// replies answers each request in turn with the next of the given statuses, then 200 for ever, and
// counts the bodies of its responses that were closed.
type replies struct {
	statuses []int
	requests atomic.Int64
	closed   atomic.Int64
	bodies   []string
}

func (r *replies) RoundTrip(req *http.Request) (*http.Response, error) {
	n := int(r.requests.Add(1))

	if req.Body != nil {
		sent, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		_ = req.Body.Close()
		r.bodies = append(r.bodies, string(sent))
	}

	status := http.StatusOK
	if n <= len(r.statuses) {
		status = r.statuses[n-1]
	}

	return &http.Response{
		StatusCode: status,
		Header:     make(http.Header),
		Body:       &countingBody{Reader: strings.NewReader(fmt.Sprintf("response %d", n)), closed: &r.closed},
		Request:    req,
	}, nil
}

type countingBody struct {
	io.Reader
	closed *atomic.Int64
}

func (b *countingBody) Close() error {
	b.closed.Add(1)
	return nil
}

func Test_retryTransport(t *testing.T) {
	quick := retryPolicy{attempts: 3, backoff: time.Microsecond, factor: 3, jitter: 0.1, maxWait: time.Minute}

	// nothing here waits for long unless the code is wrong, and then the context ends the test
	newRequest := func(t *testing.T, method string, body io.Reader) *http.Request {
		t.Helper()

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		t.Cleanup(cancel)

		req, err := http.NewRequestWithContext(ctx, method, "https://registry.example.com/v2/my-image/manifests/the-tag?sig=SECRET", body)
		require.NoError(t, err)

		return req
	}

	t.Run("a response that says to try again is retried until one does not", func(t *testing.T) {
		inner := &replies{statuses: []int{http.StatusServiceUnavailable, http.StatusBadGateway}}

		resp, err := newRetryTransport(inner, quick).RoundTrip(newRequest(t, http.MethodGet, nil))
		require.NoError(t, err)

		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "response 3", string(body))
		assert.Equal(t, int64(3), inner.requests.Load())
		assert.Equal(t, int64(2), inner.closed.Load(), "the responses given up on must be closed, and the one returned left open")
	})

	t.Run("the last response is handed back as it came", func(t *testing.T) {
		// go-containerregistry builds its typed error from this response, body included
		inner := &replies{statuses: []int{503, 503, 503, 503}}

		resp, err := newRetryTransport(inner, quick).RoundTrip(newRequest(t, http.MethodGet, nil))
		require.NoError(t, err)

		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
		assert.Equal(t, "response 3", string(body))
		assert.Equal(t, int64(3), inner.requests.Load())
		assert.Equal(t, int64(2), inner.closed.Load())
	})

	t.Run("an error worth retrying is retried, and the last one returned", func(t *testing.T) {
		var requests atomic.Int64
		inner := roundTripperFunc(func(*http.Request) (*http.Response, error) {
			return nil, fmt.Errorf("attempt %d: %w", requests.Add(1), io.ErrUnexpectedEOF)
		})

		resp, err := newRetryTransport(inner, quick).RoundTrip(newRequest(t, http.MethodGet, nil)) //nolint:bodyclose
		assert.Nil(t, resp)
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)
		require.ErrorContains(t, err, "attempt 3")
		assert.Equal(t, int64(3), requests.Load())
	})

	t.Run("an error not worth retrying is returned at once", func(t *testing.T) {
		var requests atomic.Int64
		inner := roundTripperFunc(func(*http.Request) (*http.Response, error) {
			requests.Add(1)
			return nil, errors.New("x509: certificate signed by unknown authority")
		})

		_, err := newRetryTransport(inner, quick).RoundTrip(newRequest(t, http.MethodGet, nil)) //nolint:bodyclose
		require.ErrorContains(t, err, "x509")
		assert.Equal(t, int64(1), requests.Load())
	})

	t.Run("a wait is capped", func(t *testing.T) {
		// an hour between attempts, were it not for the cap
		policy := retryPolicy{attempts: 3, backoff: time.Hour, factor: 3, jitter: 0.1, maxWait: time.Millisecond}
		inner := &replies{statuses: []int{503, 503}}

		resp, err := newRetryTransport(inner, policy).RoundTrip(newRequest(t, http.MethodGet, nil))
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, int64(3), inner.requests.Load())
	})

	t.Run("a wait ends when the context does", func(t *testing.T) {
		// long enough that waiting it out is unmistakable, short enough that doing so fails the test
		// rather than hanging it
		policy := retryPolicy{attempts: 2, backoff: 30 * time.Second, factor: 3, jitter: 0.1, maxWait: time.Minute}
		inner := &replies{statuses: []int{503, 503, 503}}

		ctx, cancel := context.WithCancel(context.Background())
		req := newRequest(t, http.MethodGet, nil).WithContext(ctx)
		time.AfterFunc(20*time.Millisecond, cancel)

		resp, err := newRetryTransport(inner, policy).RoundTrip(req) //nolint:bodyclose
		assert.Nil(t, resp)
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, int64(1), inner.requests.Load())
		assert.Equal(t, int64(1), inner.closed.Load())
	})

	t.Run("nothing is retried once the context is done", func(t *testing.T) {
		inner := &replies{statuses: []int{503, 503, 503}}

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		resp, err := newRetryTransport(inner, quick).RoundTrip(newRequest(t, http.MethodGet, nil).WithContext(ctx))
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, int64(1), inner.requests.Load())
	})

	t.Run("a body that can be produced again is sent again", func(t *testing.T) {
		inner := &replies{statuses: []int{503, 503}}

		// http.NewRequest gives a request built from a strings.Reader a GetBody
		resp, err := newRetryTransport(inner, quick).RoundTrip(newRequest(t, http.MethodPost, strings.NewReader("grant_type=refresh_token")))
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, []string{"grant_type=refresh_token", "grant_type=refresh_token", "grant_type=refresh_token"}, inner.bodies)
	})

	t.Run("a body that cannot be produced again is not retried", func(t *testing.T) {
		inner := &replies{statuses: []int{503, 503}}

		resp, err := newRetryTransport(inner, quick).RoundTrip(newRequest(t, http.MethodPatch, io.NopCloser(strings.NewReader("a layer"))))
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
		assert.Equal(t, []string{"a layer"}, inner.bodies)
	})

	t.Run("each retry is logged, without the query or any credentials", func(t *testing.T) {
		logs := captureLogs(t)
		inner := &replies{statuses: []int{503, 502, 503}}

		req := newRequest(t, http.MethodGet, nil)
		req.Header.Set("Authorization", "Bearer TOKEN")

		resp, err := newRetryTransport(inner, quick).RoundTrip(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())

		// two retries, and no line for the attempt that was the last
		debugs := logs.debugs()
		require.Len(t, debugs, 2)
		assert.Regexp(t, `^registry request to registry\.example\.com/v2/my-image/manifests/the-tag failed \(attempt 1 of 3\), retrying in \S+: status 503$`, debugs[0])
		assert.Regexp(t, `^registry request to registry\.example\.com/v2/my-image/manifests/the-tag failed \(attempt 2 of 3\), retrying in \S+: status 502$`, debugs[1])
	})
}
