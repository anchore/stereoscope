package oci

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anchore/stereoscope/pkg/file"
	"github.com/anchore/stereoscope/pkg/image"
)

// stubRegistry answers the ping and counts what else it is asked for, by the first path element
// after /v2/ or, for anything outside it, by the path. the handler decides what those get.
type stubRegistry struct {
	*httptest.Server

	mu       sync.Mutex
	requests map[string]int
}

func newStubRegistry(t *testing.T, handler func(kind string, w http.ResponseWriter, r *http.Request)) *stubRegistry {
	t.Helper()

	// held open until the test ends, for a handler that never answers
	s := &stubRegistry{requests: make(map[string]int)}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		kind := "ping"
		switch {
		case strings.Contains(r.URL.Path, "/manifests/"):
			kind = "manifest"
		case strings.Contains(r.URL.Path, "/blobs/"):
			kind = "blob"
		case r.URL.Path != "/v2/":
			kind = r.URL.Path
		}

		s.mu.Lock()
		s.requests[kind]++
		s.mu.Unlock()

		handler(kind, w, r)
	}))
	t.Cleanup(s.Close)
	// a handler left waiting on its request would otherwise hold Close up
	t.Cleanup(s.CloseClientConnections)

	return s
}

func (s *stubRegistry) count(kind string) int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.requests[kind]
}

func (s *stubRegistry) host() string {
	return strings.TrimPrefix(s.URL, "http://")
}

// head makes the one request most of these tests need, with options built the way a caller would.
func (s *stubRegistry) head(ctx context.Context, t *testing.T, registryOptions image.RegistryOptions) error {
	t.Helper()

	ref, err := ParseRegistryReference(s.host()+"/my-image:the-tag", registryOptions)
	require.NoError(t, err)

	options, err := RemoteOptions(ctx, ref, registryOptions, nil)
	require.NoError(t, err)

	_, err = remote.Head(ref, options...)

	return err
}

// neverAnswer holds a request until the client gives up on it.
func neverAnswer(r *http.Request) {
	<-r.Context().Done()
}

// within bounds a test that would otherwise wait on the thing it is checking, so that a regression
// fails it rather than hanging the package.
func within(t *testing.T, d time.Duration) context.Context {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)

	return ctx
}

func Test_RemoteOptions_retry(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", t.TempDir())

	tests := []struct {
		name    string
		options image.RegistryOptions
		failing string
		want    int
	}{
		{
			name:    "a single attempt disables retry",
			options: image.RegistryOptions{RetryAttempts: 1},
			failing: "manifest",
			want:    1,
		},
		{
			// exactly as many as asked for, so go-containerregistry's retry is not multiplying them
			name:    "attempts are counted in total",
			options: image.RegistryOptions{RetryAttempts: 4, RetryBackoff: time.Millisecond},
			failing: "manifest",
			want:    4,
		},
		{
			name:    "a backoff alone keeps the default number of attempts",
			options: image.RegistryOptions{RetryBackoff: time.Millisecond},
			failing: "manifest",
			want:    3,
		},
		{
			name:    "the registry ping is retried the same way",
			options: image.RegistryOptions{RetryAttempts: 4, RetryBackoff: time.Millisecond},
			failing: "ping",
			want:    4,
		},
		{
			name:    "a single attempt applies to the ping as well",
			options: image.RegistryOptions{RetryAttempts: 1},
			failing: "ping",
			want:    1,
		},
		{
			name:    "the token exchange is retried the same way",
			options: image.RegistryOptions{RetryAttempts: 4, RetryBackoff: time.Millisecond},
			failing: "/token",
			want:    4,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var srv *stubRegistry
			srv = newStubRegistry(t, func(kind string, w http.ResponseWriter, _ *http.Request) {
				switch {
				case kind == tt.failing:
					w.WriteHeader(http.StatusServiceUnavailable)
				case kind == "ping" && tt.failing == "/token":
					// a bearer challenge, so that there is a token exchange to fail
					w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="test"`, srv.URL))
					w.WriteHeader(http.StatusUnauthorized)
				default:
					w.WriteHeader(http.StatusOK)
				}
			})

			err := srv.head(within(t, time.Minute), t, tt.options)

			var transportErr *transport.Error
			require.ErrorAs(t, err, &transportErr)
			assert.Equal(t, http.StatusServiceUnavailable, transportErr.StatusCode)
			assert.Equal(t, tt.want, srv.count(tt.failing))
		})
	}
}

func Test_RemoteOptions_retriesATimedOutRequest(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", t.TempDir())

	tests := []struct {
		name     string
		options  image.RegistryOptions
		stalling string
		want     int
	}{
		{
			name:     "a manifest request that is never answered",
			options:  image.RegistryOptions{ResponseHeaderTimeout: 50 * time.Millisecond, RetryAttempts: 4, RetryBackoff: time.Millisecond},
			stalling: "manifest",
			want:     4,
		},
		{
			name:     "a ping that is never answered",
			options:  image.RegistryOptions{ResponseHeaderTimeout: 50 * time.Millisecond, RetryAttempts: 3, RetryBackoff: time.Millisecond},
			stalling: "ping",
			want:     3,
		},
		{
			name:     "a single attempt is not retried",
			options:  image.RegistryOptions{ResponseHeaderTimeout: 50 * time.Millisecond, RetryAttempts: 1},
			stalling: "manifest",
			want:     1,
		},
		{
			// go-containerregistry's own retry, which is what applies here, takes the timeout for a
			// deadline and gives up. that is its behavior and not something this package changes
			name:     "without the retry options it is not retried",
			options:  image.RegistryOptions{ResponseHeaderTimeout: 50 * time.Millisecond},
			stalling: "manifest",
			want:     1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := newStubRegistry(t, func(kind string, w http.ResponseWriter, r *http.Request) {
				if kind == tt.stalling {
					neverAnswer(r)
					return
				}
				w.WriteHeader(http.StatusOK)
			})

			err := srv.head(within(t, 10*time.Second), t, tt.options)

			// matched on text because a failed ping is reported as the error from each scheme tried,
			// and the first net.Error among them is the https attempt being refused
			require.ErrorContains(t, err, "timeout awaiting response headers")
			assert.Equal(t, tt.want, srv.count(tt.stalling))
		})
	}
}

func Test_RemoteOptions_retryWaitEndsWithTheContext(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", t.TempDir())

	srv := newStubRegistry(t, func(kind string, w http.ResponseWriter, _ *http.Request) {
		if kind == "manifest" {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	})

	// under the cap on a single wait, so the backoff is what would be waited out
	registryOptions := image.RegistryOptions{RetryAttempts: 3, RetryBackoff: 45 * time.Second}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	time.AfterFunc(50*time.Millisecond, cancel)

	start := time.Now()
	err := srv.head(ctx, t, registryOptions)

	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 1, srv.count("manifest"))
	assert.Less(t, time.Since(start), 20*time.Second, "the wait was not interrupted")
}

func Test_RemoteOptions_retryIsLogged(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	logs := captureLogs(t)

	srv := newStubRegistry(t, func(kind string, w http.ResponseWriter, _ *http.Request) {
		if kind == "manifest" {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	})

	err := srv.head(within(t, time.Minute), t, image.RegistryOptions{RetryAttempts: 2, RetryBackoff: time.Millisecond})
	require.Error(t, err)

	var retries []string
	for _, line := range logs.debugs() {
		if strings.Contains(line, "retrying") {
			retries = append(retries, line)
		}
	}
	require.Len(t, retries, 1)
	assert.Contains(t, retries[0], srv.host()+"/v2/my-image/manifests/the-tag failed (attempt 1 of 2)")
	assert.Contains(t, retries[0], "status 503")
}

func Test_prepareRemoteOptions_retryTransportPlacement(t *testing.T) {
	// what the options are built from is the whole of the claim that leaving the retry fields unset
	// changes nothing: no transport of ours is added, and go-containerregistry is given no retry option
	ref, err := name.ParseReference("registry.example.com/img:latest")
	require.NoError(t, err)

	build := func(t *testing.T, registryOptions image.RegistryOptions) http.RoundTripper {
		t.Helper()

		effective := newEffectiveURLTransport(nil)
		_, err := prepareRemoteOptions(context.Background(), ref, registryOptions, nil, effective)
		require.NoError(t, err)

		return effective.base
	}

	t.Run("unset, the resumable transport is the first thing below", func(t *testing.T) {
		for _, registryOptions := range []image.RegistryOptions{
			{},
			{RetryAttempts: -1, RetryBackoff: -time.Second},
			{DialTimeout: time.Second, TLSHandshakeTimeout: time.Second, ResponseHeaderTimeout: time.Second},
		} {
			assert.IsType(t, &resumableTransport{}, build(t, registryOptions))
			assert.Nil(t, retryOptions(registryOptions))
		}

		assertBaseTransport(t, build(t, image.RegistryOptions{DisableBlobResume: true}))
	})

	t.Run("set, the retry sits above the resumable transport", func(t *testing.T) {
		for _, registryOptions := range []image.RegistryOptions{
			{RetryAttempts: 1},
			{RetryBackoff: time.Second},
		} {
			retry, ok := build(t, registryOptions).(*retryTransport)
			require.True(t, ok)
			assert.IsType(t, &resumableTransport{}, retry.inner)

			want, _ := retryPolicyFor(registryOptions)
			assert.Equal(t, want, retry.policy)
		}
	})

	t.Run("set with resuming off, the retry sits on the base transport", func(t *testing.T) {
		retry, ok := build(t, image.RegistryOptions{RetryAttempts: 2, DisableBlobResume: true}).(*retryTransport)
		require.True(t, ok)
		assertBaseTransport(t, retry.inner)
	})
}

// assertBaseTransport asserts that rt is the base transport behind nothing but the check of the
// redirects a client follows, which every transport of the provider sits on.
func assertBaseTransport(t *testing.T, rt http.RoundTripper, msgAndArgs ...any) {
	t.Helper()

	check, ok := rt.(*redirectCheckTransport)
	require.True(t, ok, msgAndArgs...)
	assert.IsType(t, &http.Transport{}, check.inner, msgAndArgs...)
}

func Test_RegistryProvider_aSingleAttemptDoesNotDisableBlobResume(t *testing.T) {
	// the retry and the resume are separate budgets: one covers a request up to its headers, the
	// other a body that drops afterwards
	upstream := makeRegistry(t)
	pushRandomRegistryImage(t, upstream, "my-image", "the-tag")
	proxy, truncations := truncatingProxy(t, upstream, 1)

	t.Setenv("DOCKER_CONFIG", t.TempDir())

	generator := file.TempDirGenerator{}
	t.Cleanup(func() { _ = generator.Cleanup() })

	registryOptions := image.RegistryOptions{
		RetryAttempts: 1,
		Credentials:   []image.RegistryCredentials{{Authority: proxy, Username: "user", Password: "pass"}},
	}
	img, err := NewRegistryProvider(&generator, registryOptions, proxy+"/my-image:the-tag", nil).Provide(context.Background())
	require.NoError(t, err)
	require.NoError(t, img.Cleanup())

	// two layers and a config
	assert.Equal(t, 3, truncations())
}

func Test_prepareRemoteOptions_resumedRequests(t *testing.T) {
	// a blob that drops, after which the registry accepts every range request and never answers one
	payload := payloadOfSize(8192)
	srv := newStubRegistry(t, func(kind string, w http.ResponseWriter, r *http.Request) {
		switch {
		case kind == "ping":
			w.WriteHeader(http.StatusOK)
		case r.Header.Get("Range") != "":
			neverAnswer(r)
		default:
			w.Header().Set("Content-Length", fmt.Sprint(len(payload)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload[:1000])
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}
	})

	t.Setenv("DOCKER_CONFIG", t.TempDir())

	registryOptions := image.RegistryOptions{
		ResponseHeaderTimeout: 50 * time.Millisecond,
		RetryAttempts:         4,
		RetryBackoff:          time.Millisecond,
	}
	ref, err := ParseRegistryReference(srv.host()+"/img:latest", registryOptions)
	require.NoError(t, err)

	effective := newEffectiveURLTransport(nil)
	_, err = prepareRemoteOptions(context.Background(), ref, registryOptions, nil, effective)
	require.NoError(t, err)

	retry, ok := effective.base.(*retryTransport)
	require.True(t, ok)
	resumable, ok := retry.inner.(*resumableTransport)
	require.True(t, ok)
	// the wait between stalls is not what is being measured
	resumable.backoff = 0

	// well short of the two minutes a resume allows a response on its own account
	req, err := http.NewRequestWithContext(within(t, 30*time.Second), http.MethodGet, srv.URL+"/v2/img/blobs/sha256:abc", nil)
	require.NoError(t, err)
	resp, err := (&http.Client{Transport: effective}).Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })

	_, err = io.ReadAll(resp.Body)

	require.ErrorContains(t, err, "timeout awaiting response headers", "the resumed request was not held to ResponseHeaderTimeout")
	// one request that dropped, then a range request for each stall the resume allows. had those gone
	// through the retry there would be four times as many
	assert.Equal(t, 1+maxConsecutiveStalls, srv.count("blob"))
}

func Test_applyTransportTimeouts(t *testing.T) {
	// a dialer that records how long it was given and then fails, so that nothing here waits on a
	// timeout to find out whether it was set
	type dialed struct {
		addr      string
		remaining time.Duration
		bounded   bool
	}
	recordingDialer := func(calls *[]dialed) dialFunc {
		return func(ctx context.Context, _, addr string) (net.Conn, error) {
			deadline, ok := ctx.Deadline()
			*calls = append(*calls, dialed{addr: addr, remaining: time.Until(deadline), bounded: ok})
			return nil, errors.New("not dialing")
		}
	}

	t.Run("the zero value changes nothing", func(t *testing.T) {
		for _, registryOptions := range []image.RegistryOptions{
			{},
			{DialTimeout: -time.Second, TLSHandshakeTimeout: -time.Second, ResponseHeaderTimeout: -time.Second},
		} {
			want := getTransport(nil)
			got := getTransport(nil)
			applyTransportTimeouts(got, registryOptions)

			if d := cmp.Diff(want, got,
				cmpopts.IgnoreFields(http.Transport{}, "Proxy", "DialContext", "TLSNextProto"),
				cmpopts.IgnoreUnexported(http.Transport{})); d != "" {
				t.Errorf("unexpected transport change (-want +got):\n%s", d)
			}

			// functions cannot be compared for equality, only for identity
			assert.Equal(t, funcPointer(want.DialContext), funcPointer(got.DialContext), "the dialer was replaced")
		}
	})

	t.Run("the zero value keeps what the process set", func(t *testing.T) {
		rt := getTransport(nil)
		rt.TLSHandshakeTimeout = 4 * time.Second
		rt.ResponseHeaderTimeout = 5 * time.Second
		applyTransportTimeouts(rt, image.RegistryOptions{})

		assert.Equal(t, 4*time.Second, rt.TLSHandshakeTimeout)
		assert.Equal(t, 5*time.Second, rt.ResponseHeaderTimeout)
	})

	t.Run("timeouts are set on the transport", func(t *testing.T) {
		rt := getTransport(nil)
		applyTransportTimeouts(rt, image.RegistryOptions{
			TLSHandshakeTimeout:   3 * time.Second,
			ResponseHeaderTimeout: 7 * time.Second,
		})

		assert.Equal(t, 3*time.Second, rt.TLSHandshakeTimeout)
		assert.Equal(t, 7*time.Second, rt.ResponseHeaderTimeout)
	})

	t.Run("the dial timeout bounds the inherited dialers", func(t *testing.T) {
		var plain, overTLS []dialed
		rt := getTransport(nil)
		rt.DialContext = recordingDialer(&plain)
		rt.DialTLSContext = recordingDialer(&overTLS)
		applyTransportTimeouts(rt, image.RegistryOptions{DialTimeout: 20 * time.Second})

		_, err := rt.DialContext(context.Background(), "tcp", "registry.example.com:80")
		require.ErrorContains(t, err, "not dialing")
		_, err = rt.DialTLSContext(context.Background(), "tcp", "registry.example.com:443")
		require.ErrorContains(t, err, "not dialing")

		for _, calls := range [][]dialed{plain, overTLS} {
			require.Len(t, calls, 1, "the inherited dialer was not the one called")
			assert.True(t, calls[0].bounded)
			assert.LessOrEqual(t, calls[0].remaining, 20*time.Second)
			assert.Greater(t, calls[0].remaining, 10*time.Second)
		}
		assert.Equal(t, "registry.example.com:80", plain[0].addr)
		assert.Equal(t, "registry.example.com:443", overTLS[0].addr)
	})

	t.Run("the dial timeout does not extend what the caller allows", func(t *testing.T) {
		var calls []dialed
		rt := getTransport(nil)
		rt.DialContext = recordingDialer(&calls)
		applyTransportTimeouts(rt, image.RegistryOptions{DialTimeout: time.Hour})

		_, _ = rt.DialContext(within(t, 20*time.Second), "tcp", "registry.example.com:80")

		require.Len(t, calls, 1)
		assert.LessOrEqual(t, calls[0].remaining, 20*time.Second)
	})

	t.Run("a TLS dialer is not invented", func(t *testing.T) {
		rt := getTransport(nil)
		rt.DialTLSContext = nil
		applyTransportTimeouts(rt, image.RegistryOptions{DialTimeout: time.Second})

		assert.Nil(t, rt.DialTLSContext)
	})

	t.Run("with no dialer at all, the default one is bounded", func(t *testing.T) {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { _ = listener.Close() })

		rt := getTransport(nil)
		rt.DialContext = nil
		rt.Dial = nil //nolint:staticcheck
		applyTransportTimeouts(rt, image.RegistryOptions{DialTimeout: 20 * time.Second})

		require.NotNil(t, rt.DialContext)
		conn, err := rt.DialContext(within(t, 20*time.Second), "tcp", listener.Addr().String())
		require.NoError(t, err)
		require.NoError(t, conn.Close())
	})

	t.Run("a dialer that takes no context is left in use, unbounded", func(t *testing.T) {
		// installing DialContext beside it would stop the transport calling the process's dialer
		var dials int
		rt := getTransport(nil)
		rt.DialContext = nil
		rt.Dial = func(string, string) (net.Conn, error) { //nolint:staticcheck
			dials++
			return nil, errors.New("not dialing")
		}
		applyTransportTimeouts(rt, image.RegistryOptions{DialTimeout: time.Second})

		assert.Nil(t, rt.DialContext)

		req, err := http.NewRequestWithContext(within(t, 20*time.Second), http.MethodGet, "http://registry.example.com/v2/", nil)
		require.NoError(t, err)
		rt.Proxy = nil
		_, err = rt.RoundTrip(req) //nolint:bodyclose
		require.ErrorContains(t, err, "not dialing")
		assert.Equal(t, 1, dials)
	})
}

func Test_retryTransport_retriesADialThatTimesOut(t *testing.T) {
	// the transports a pull is built from, put together as prepareRemoteOptions does, over a dialer
	// that never connects. nothing is listening anywhere: the dial is the whole of the request
	registryOptions := image.RegistryOptions{DialTimeout: 20 * time.Millisecond, RetryAttempts: 3, RetryBackoff: time.Millisecond}

	var dials atomic.Int64
	base := getTransport(nil)
	base.Proxy = nil
	base.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		dials.Add(1)
		<-ctx.Done()

		// what the net package's own dialer returns when its context runs out
		return nil, &net.OpError{Op: "dial", Net: network, Err: ctx.Err()}
	}
	applyTransportTimeouts(base, registryOptions)

	policy, ok := retryPolicyFor(registryOptions)
	require.True(t, ok)

	req, err := http.NewRequestWithContext(within(t, 30*time.Second), http.MethodGet, "http://registry.example.com/v2/", nil)
	require.NoError(t, err)

	_, err = newRetryTransport(base, policy).RoundTrip(req) //nolint:bodyclose

	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NoError(t, req.Context().Err(), "the caller's own deadline ran out, so the dial timeout was not what ended each attempt")
	assert.Equal(t, int64(3), dials.Load())
}

func Test_RemoteOptions_carriesTheConnectionTimeouts(t *testing.T) {
	// the two timeouts that end before a request is ever sent, shown to reach the transport the
	// exported options carry rather than only the one the provider builds
	t.Setenv("DOCKER_CONFIG", t.TempDir())

	t.Run("TLSHandshakeTimeout", func(t *testing.T) {
		// accepts connections and says nothing, so the handshake go-containerregistry tries first
		// never completes
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		var conns sync.WaitGroup
		go func() {
			for {
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				conns.Add(1)
				go func() {
					defer conns.Done()
					_, _ = io.Copy(io.Discard, conn)
					_ = conn.Close()
				}()
			}
		}()
		t.Cleanup(func() {
			_ = listener.Close()
			conns.Wait()
		})

		registryOptions := image.RegistryOptions{
			TLSHandshakeTimeout: 50 * time.Millisecond,
			// for the plain HTTP attempt that follows, which is not answered either
			ResponseHeaderTimeout: 50 * time.Millisecond,
			RetryAttempts:         1,
		}
		ref, err := ParseRegistryReference(listener.Addr().String()+"/my-image:the-tag", registryOptions)
		require.NoError(t, err)

		// under the 10 seconds a handshake is otherwise allowed
		options, err := RemoteOptions(within(t, 5*time.Second), ref, registryOptions, nil)
		require.NoError(t, err)

		_, err = remote.Head(ref, options...)
		require.ErrorContains(t, err, "TLS handshake timeout")
	})

	t.Run("DialTimeout", func(t *testing.T) {
		// the options clone http.DefaultTransport, so that is the only place a dialer can be put
		var remaining atomic.Int64
		blocked := &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				if deadline, ok := ctx.Deadline(); ok {
					remaining.Store(int64(time.Until(deadline)))
				}
				return nil, errors.New("not dialing")
			},
		}
		previous := http.DefaultTransport
		http.DefaultTransport = blocked
		t.Cleanup(func() { http.DefaultTransport = previous })

		registryOptions := image.RegistryOptions{DialTimeout: 2 * time.Second, RetryAttempts: 1}
		ref, err := ParseRegistryReference("registry.example.com/my-image:the-tag", registryOptions)
		require.NoError(t, err)

		options, err := RemoteOptions(within(t, time.Minute), ref, registryOptions, nil)
		require.NoError(t, err)

		_, err = remote.Head(ref, options...)
		require.ErrorContains(t, err, "not dialing")
		assert.Positive(t, remaining.Load(), "the dialer was not called, or was given no deadline")
		assert.LessOrEqual(t, time.Duration(remaining.Load()), 2*time.Second, "the dial was given the caller's minute, not DialTimeout")
	})
}

func Test_newBaseTransport_timeouts(t *testing.T) {
	// the one transport the pull, a resumed blob and RegistryTransport are all built on
	rt, err := newBaseTransport("registry.example.com", image.RegistryOptions{
		DialTimeout:           2 * time.Second,
		TLSHandshakeTimeout:   3 * time.Second,
		ResponseHeaderTimeout: 7 * time.Second,
	})
	require.NoError(t, err)

	assert.Equal(t, 3*time.Second, rt.TLSHandshakeTimeout)
	assert.Equal(t, 7*time.Second, rt.ResponseHeaderTimeout)
	assert.NotEqual(t, funcPointer(getTransport(nil).DialContext), funcPointer(rt.DialContext), "the dialer was not wrapped")
}

func Test_RegistryTransport_retryAndTimeouts(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", t.TempDir())

	tests := []struct {
		name    string
		options image.RegistryOptions
		// stall leaves the ping unanswered, where otherwise it is answered 503
		stall   bool
		want    int
		wantErr string
	}{
		{
			name:    "a ping that is never answered is ended by ResponseHeaderTimeout",
			options: image.RegistryOptions{ResponseHeaderTimeout: 50 * time.Millisecond, RetryAttempts: 1},
			stall:   true,
			want:    1,
			wantErr: "timeout awaiting response headers",
		},
		{
			name:    "and retried",
			options: image.RegistryOptions{ResponseHeaderTimeout: 50 * time.Millisecond, RetryAttempts: 3, RetryBackoff: time.Millisecond},
			stall:   true,
			want:    3,
			wantErr: "timeout awaiting response headers",
		},
		{
			name:    "an unavailable registry is retried",
			options: image.RegistryOptions{RetryAttempts: 4, RetryBackoff: time.Millisecond},
			want:    4,
			wantErr: "503",
		},
		{
			name:    "a backoff alone keeps the default number of attempts",
			options: image.RegistryOptions{RetryBackoff: time.Millisecond},
			want:    3,
			wantErr: "503",
		},
		{
			name:    "a single attempt is a single request",
			options: image.RegistryOptions{RetryAttempts: 1},
			want:    1,
			wantErr: "503",
		},
	}

	t.Run("unset, the retry is the default one", func(t *testing.T) {
		// asserted as a value, since counting three requests on the wire means waiting out the
		// default one second and then three between them
		want := retryPolicy{attempts: 3, backoff: time.Second, factor: 3, jitter: 0.1, maxWait: time.Minute}

		assert.Equal(t, want, registryRetryPolicy(image.RegistryOptions{}))
		assert.Equal(t, want, registryRetryPolicy(image.RegistryOptions{RetryAttempts: -1, RetryBackoff: -time.Second}))

		base := getTransport(nil)
		retry, ok := registryRoundTripper(base, image.RegistryOptions{}).(*retryTransport)
		require.True(t, ok, "there is no retry at all with the fields unset")
		assert.Equal(t, want, retry.policy)
		assert.Same(t, base, retry.inner)

		set := image.RegistryOptions{RetryAttempts: 5, RetryBackoff: time.Minute}
		fromOptions, ok := retryPolicyFor(set)
		require.True(t, ok)
		assert.Equal(t, fromOptions, registryRetryPolicy(set))
	})

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := newStubRegistry(t, func(_ string, w http.ResponseWriter, r *http.Request) {
				if tt.stall {
					neverAnswer(r)
					return
				}
				w.WriteHeader(http.StatusServiceUnavailable)
			})

			err := pingRegistry(within(t, 10*time.Second), t, srv.host(), tt.options)

			require.ErrorContains(t, err, tt.wantErr)
			assert.Equal(t, tt.want, srv.count("ping"))
		})
	}
}

func funcPointer(f any) uintptr {
	return reflect.ValueOf(f).Pointer()
}
