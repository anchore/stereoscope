package oci

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net"
	"net/http"
	"syscall"
	"time"

	"github.com/anchore/stereoscope/internal/log"
	"github.com/anchore/stereoscope/pkg/image"
)

// what go-containerregistry retries with by default, which a caller setting only one of
// RetryAttempts and RetryBackoff keeps for the other. it does not export them: they mirror
// defaultRetryBackoff in pkg/v1/remote/options.go as of v0.22.1.
const (
	defaultRetryAttempts = 3
	defaultRetryBackoff  = time.Second
	retryBackoffFactor   = 3.0
	retryBackoffJitter   = 0.1
)

// maxRetryWait caps a single wait between attempts. the waits triple, so without a cap ten attempts
// at the default backoff would end on a wait of nearly two hours.
const maxRetryWait = time.Minute

// maxDiscardedBody is how much of a response that is about to be retried is read before it is
// closed, so the connection can be reused. it is the most go-containerregistry reads of an error
// response.
const maxDiscardedBody = 64 * 1024

// retryStatusCodes are the responses worth asking for again. they mirror defaultRetryStatusCodes in
// go-containerregistry's pkg/v1/remote/options.go as of v0.22.1, which are not exported.
var retryStatusCodes = map[int]struct{}{
	http.StatusRequestTimeout:      {},
	http.StatusTooManyRequests:     {},
	http.StatusInternalServerError: {},
	http.StatusBadGateway:          {},
	http.StatusServiceUnavailable:  {},
	http.StatusGatewayTimeout:      {},
	statusClientClosedRequest:      {},
	522:                            {}, // cloudflare, connection timed out
}

// retryPolicy is how a failed registry request is tried again.
type retryPolicy struct {
	// attempts is the total number of times a request is sent
	attempts int
	// backoff is the wait before the first retry, multiplied by factor for each one after it
	backoff time.Duration
	factor  float64
	// jitter is the most that is added to a wait at random, as a fraction of it
	jitter  float64
	maxWait time.Duration
}

// retryPolicyFor returns the retry the caller asked for, and false when they asked for none, which
// leaves the retry to go-containerregistry.
func retryPolicyFor(registryOptions image.RegistryOptions) (retryPolicy, bool) {
	if registryOptions.RetryAttempts <= 0 && registryOptions.RetryBackoff <= 0 {
		return retryPolicy{}, false
	}

	policy := defaultRetryPolicy()
	if registryOptions.RetryAttempts > 0 {
		policy.attempts = registryOptions.RetryAttempts
	}
	if registryOptions.RetryBackoff > 0 {
		policy.backoff = registryOptions.RetryBackoff
	}

	return policy, true
}

// defaultRetryPolicy is the retry of a caller who asked for nothing in particular.
func defaultRetryPolicy() retryPolicy {
	return retryPolicy{
		attempts: defaultRetryAttempts,
		backoff:  defaultRetryBackoff,
		factor:   retryBackoffFactor,
		jitter:   retryBackoffJitter,
		maxWait:  maxRetryWait,
	}
}

// registryRetryPolicy is the retry for RegistryTransport, which always has one. there is no
// go-containerregistry retry to leave things to there, since that is added by its remote package,
// so an unset retry is the default policy performed here.
func registryRetryPolicy(registryOptions image.RegistryOptions) retryPolicy {
	if policy, ok := retryPolicyFor(registryOptions); ok {
		return policy
	}

	return defaultRetryPolicy()
}

// wait returns how long to hold off before the given retry, counted from 1. random is a value in
// [0, 1) that places the wait within its jitter.
func (p retryPolicy) wait(retry int, random float64) time.Duration {
	// in floating point until capped, since the growth overflows a Duration within a few dozen retries
	wait := float64(p.backoff) * math.Pow(p.factor, float64(retry-1))
	wait += random * p.jitter * wait

	if wait > float64(p.maxWait) {
		return p.maxWait
	}

	return time.Duration(wait)
}

// retryTransport sends a registry request again when it fails before its response headers arrive, or
// is answered with a status that says to try again. it stands in for go-containerregistry's retry
// transport, which is switched off when this one is in use, and differs from it in what a caller
// tuning the retry needs: a request that timed out is retried, a wait ends when the request's context
// does (go-containerregistry sleeps through a cancellation), a wait is capped, and each retry is
// logged.
//
// it sits above the resumable transport, so it only ever sees a request up to its response headers. a
// body that fails partway through is the resumable transport's to deal with.
type retryTransport struct {
	inner  http.RoundTripper
	policy retryPolicy
}

func newRetryTransport(inner http.RoundTripper, policy retryPolicy) *retryTransport {
	return &retryTransport{inner: inner, policy: policy}
}

func (t *retryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	for attempt := 1; ; attempt++ {
		out, err := t.attempt(req, attempt)
		if err != nil {
			return nil, err
		}

		resp, err := t.inner.RoundTrip(out)

		cause := retryCause(req.Context(), resp, err)
		if cause == "" || attempt >= t.policy.attempts || !replayable(req) {
			return resp, err
		}

		if resp != nil {
			discardBody(resp.Body)
		}

		wait := t.policy.wait(attempt, rand.Float64()) //nolint:gosec // spreading retries apart needs no secrecy
		log.Debugf("registry request to %s failed (attempt %d of %d), retrying in %s: %s",
			forLog(req), attempt, t.policy.attempts, wait.Round(time.Millisecond), cause)

		if err := sleep(req.Context(), wait); err != nil {
			return nil, err
		}
	}
}

// attempt returns the request to send for the given attempt, counted from 1.
func (t *retryTransport) attempt(req *http.Request, attempt int) (*http.Request, error) {
	if attempt == 1 || req.GetBody == nil {
		return req, nil
	}

	// the transport below closed the body it was sent, and a RoundTripper may not modify the request
	// it was given, so a later attempt goes out as a copy with a body of its own
	body, err := req.GetBody()
	if err != nil {
		return nil, fmt.Errorf("unable to replay the request body: %w", err)
	}
	out := req.Clone(req.Context())
	out.Body = body

	return out, nil
}

// replayable reports whether a request can be sent a second time. a registry pull only makes
// requests without a body. one with a body that cannot be produced again has been consumed by the
// first attempt.
func replayable(req *http.Request) bool {
	return req.Body == nil || req.Body == http.NoBody || req.GetBody != nil
}

// retryCause says why a request should be sent again, in words safe to log (no URL, and nothing a
// server chose beyond a capped, escaped error text), or returns "" when it should not be.
func retryCause(ctx context.Context, resp *http.Response, err error) string {
	// whatever went wrong, the caller has stopped waiting for it
	if ctx.Err() != nil {
		return ""
	}

	if err != nil {
		if retryableError(err) {
			return quoted(err).Error()
		}

		return ""
	}

	if _, ok := retryStatusCodes[resp.StatusCode]; ok {
		return fmt.Sprintf("status %d", resp.StatusCode)
	}

	return ""
}

// retryableError reports whether a request that failed with err is worth sending again.
func retryableError(err error) bool {
	// a timeout that is not the caller's own, which retryCause has already ruled out: the dial, TLS
	// handshake and response header timeouts of the transport. go-containerregistry retries only the
	// TLS handshake one of those, the other two being deadline errors as far as it can tell
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}

	// the rest mirrors defaultRetryPredicate in go-containerregistry's pkg/v1/remote/options.go, and
	// the IsTemporary it calls in internal/retry/retry.go, as of v0.22.1. neither is exported
	if errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	// as upstream, only the outermost error is asked
	if temporary, ok := err.(interface{ Temporary() bool }); ok && temporary.Temporary() {
		return true
	}

	return errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, net.ErrClosed)
}

// discardBody reads what is left of a response that is being retried, within reason, and closes it, so
// that its connection goes back to the pool rather than being torn down.
func discardBody(body io.ReadCloser) {
	_, _ = io.CopyN(io.Discard, body, maxDiscardedBody)
	closeQuietly(body)
}

// sleep waits for d, or returns the context's error as soon as it is done.
func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
