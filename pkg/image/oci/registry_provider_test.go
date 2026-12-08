package oci

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anchore/stereoscope/pkg/file"
	"github.com/anchore/stereoscope/pkg/image"
)

func TestValidatePlatform(t *testing.T) {
	isFetchError := func(t require.TestingT, err error, args ...any) {
		var pErr *image.ErrPlatformMismatch
		require.ErrorAs(t, err, &pErr)
	}
	tests := []struct {
		name           string
		platform       *image.Platform
		givenOs        string
		givenArch      string
		givenVariant   string
		expectedErrMsg string
		expectedErr    require.ErrorAssertionFunc
	}{
		{
			name:        "nil platform",
			platform:    nil,
			givenOs:     "linux",
			givenArch:   "amd64",
			expectedErr: require.NoError,
		},
		{
			name:           "missing OS",
			platform:       &image.Platform{OS: "linux", Architecture: "amd64"},
			givenOs:        "",
			givenArch:      "amd64",
			expectedErr:    isFetchError,
			expectedErrMsg: "missing architecture or OS",
		},
		{
			name:           "missing architecture",
			platform:       &image.Platform{OS: "linux", Architecture: "amd64"},
			givenOs:        "linux",
			givenArch:      "",
			expectedErr:    isFetchError,
			expectedErrMsg: "missing architecture or OS",
		},
		{
			name:           "invalid platform string",
			platform:       &image.Platform{OS: "linux", Architecture: "amd64"},
			givenOs:        "invalid/thing/place",
			givenArch:      "platform",
			expectedErr:    isFetchError,
			expectedErrMsg: "failed to parse platform from image config",
		},
		{
			name:           "mismatched platform",
			platform:       &image.Platform{OS: "linux", Architecture: "amd64"},
			givenOs:        "windows",
			givenArch:      "arm64",
			expectedErr:    isFetchError,
			expectedErrMsg: `image platform="windows/arm64" does not match user specified platform="linux/amd64"`,
		},
		{
			name:        "matching platform",
			platform:    &image.Platform{OS: "linux", Architecture: "amd64"},
			givenOs:     "linux",
			givenArch:   "amd64",
			expectedErr: require.NoError,
		},
		{
			name:         "matching platform with variant v7",
			platform:     &image.Platform{OS: "linux", Architecture: "arm", Variant: "v7"},
			givenOs:      "linux",
			givenArch:    "arm",
			givenVariant: "v7",
			expectedErr:  require.NoError,
		},
		{
			name:         "matching platform with variant arm64/v8",
			platform:     &image.Platform{OS: "linux", Architecture: "arm64", Variant: "v8"},
			givenOs:      "linux",
			givenArch:    "arm64",
			givenVariant: "v8",
			expectedErr:  require.NoError,
		},
		{
			name:           "mismatched variant",
			platform:       &image.Platform{OS: "linux", Architecture: "arm64", Variant: "v8"},
			givenOs:        "linux",
			givenArch:      "arm64",
			givenVariant:   "v7",
			expectedErr:    isFetchError,
			expectedErrMsg: `image platform="linux/arm64/v7" does not match user specified platform="linux/arm64/v8"`,
		},
		{
			name:           "user specifies variant, image does not have one",
			platform:       &image.Platform{OS: "linux", Architecture: "arm64", Variant: "v8"},
			givenOs:        "linux",
			givenArch:      "arm64",
			givenVariant:   "",
			expectedErr:    isFetchError,
			expectedErrMsg: `image platform="linux/arm64" does not match user specified platform="linux/arm64/v8"`,
		},
		{
			name:         "image has variant, user does not specify one",
			platform:     &image.Platform{OS: "linux", Architecture: "arm64"},
			givenOs:      "linux",
			givenArch:    "arm64",
			givenVariant: "v8",
			expectedErr:  require.NoError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validatePlatform(tt.platform, tt.givenOs, tt.givenArch, tt.givenVariant)
			tt.expectedErr(t, err)
			if err != nil {
				assert.ErrorContains(t, err, tt.expectedErrMsg)
			}
		})
	}
}

func Test_RegistryProvider(t *testing.T) {
	imageName := "my-image"
	imageTag := "the-tag"

	registryHost := makeRegistry(t)
	pushRandomRegistryImage(t, registryHost, imageName, imageTag)

	generator := file.TempDirGenerator{}
	defer generator.Cleanup()

	options := image.RegistryOptions{}
	provider := NewRegistryProvider(&generator, options, fmt.Sprintf("%s/%s:%s", registryHost, imageName, imageTag), nil)
	img, err := provider.Provide(context.TODO())
	assert.NoError(t, err)
	assert.NotNil(t, img)
}

func Test_NewProviderFromRegistry(t *testing.T) {
	//GIVEN
	imageStr := "image"
	generator := file.TempDirGenerator{}
	defer generator.Cleanup()
	options := image.RegistryOptions{}
	platform := &image.Platform{}

	//WHEN
	provider := NewRegistryProvider(&generator, options, imageStr, platform).(*registryImageProvider)

	//THEN
	assert.NotNil(t, provider.imageStr)
	assert.NotNil(t, provider.tmpDirGen)
	assert.NotNil(t, provider.registryOptions)
	assert.NotNil(t, provider.platform)
}

func Test_Registry_Provide_FailsUnauthorized(t *testing.T) {
	//GIVEN
	imageStr := "image"
	generator := file.TempDirGenerator{}
	defer generator.Cleanup()
	options := image.RegistryOptions{
		InsecureSkipTLSVerify: true,
		Credentials: []image.RegistryCredentials{
			{
				Authority: "index.docker.io",
				Token:     "token",
			},
		},
	}
	platform := &image.Platform{}
	provider := NewRegistryProvider(&generator, options, imageStr, platform)
	ctx := context.Background()

	//WHEN
	result, err := provider.Provide(ctx)

	//THEN
	assert.Nil(t, result)
	assert.Error(t, err)
}

func Test_Registry_Provide_FailsImageMissingPlatform(t *testing.T) {
	//GIVEN
	imageStr := "docker.io/golang:1.18"
	generator := file.TempDirGenerator{}
	defer generator.Cleanup()
	options := image.RegistryOptions{
		InsecureSkipTLSVerify: true,
	}
	platform := &image.Platform{}
	provider := NewRegistryProvider(&generator, options, imageStr, platform)
	ctx := context.Background()

	//WHEN
	result, err := provider.Provide(ctx)

	//THEN
	assert.Nil(t, result)
	assert.Error(t, err)
}

func Test_DockerMainRegistry_Provide(t *testing.T) {
	//GIVEN
	imageStr := "alpine:3.17"
	generator := file.TempDirGenerator{}
	defer generator.Cleanup()
	options := image.RegistryOptions{
		InsecureSkipTLSVerify: true,
	}
	platform := &image.Platform{
		OS:           "linux",
		Architecture: "amd64",
	}
	provider := NewRegistryProvider(&generator, options, imageStr, platform)
	ctx := context.Background()

	//WHEN
	result, err := provider.Provide(ctx)

	//THEN
	assert.NotNil(t, result)
	assert.NoError(t, err)
}

func Test_prepareReferenceOptions(t *testing.T) {
	tests := []struct {
		name     string
		input    image.RegistryOptions
		expected []name.Option
	}{
		{
			name:     "not InsecureUseHTTP",
			input:    image.RegistryOptions{},
			expected: nil,
		},
		{
			name: "use InsecureUseHTTP",
			input: image.RegistryOptions{
				InsecureUseHTTP: true,
			},
			expected: []name.Option{name.Insecure},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			out := prepareReferenceOptions(test.input)
			assert.Equal(t, len(test.expected), len(out))
			if test.expected == nil {
				assert.Equal(t, test.expected, out)
			} else {
				// cannot compare functions directly
				e1 := reflect.ValueOf(test.expected[0])
				e2 := reflect.ValueOf(out[0])
				assert.Equal(t, e1, e2)
			}
		})
	}
}

func Test_getTransport_haxProxyCfg(t *testing.T) {
	defTransport := http.DefaultTransport.(*http.Transport)
	transport := getTransport(nil)

	assert.NotNil(t, transport.Proxy)
	assert.NotNil(t, transport.DialContext)

	if d := cmp.Diff(defTransport, transport,
		cmpopts.IgnoreFields(http.Transport{}, "TLSClientConfig", "Proxy", "DialContext", "TLSNextProto"),
		cmpopts.IgnoreUnexported(http.Transport{})); d != "" {
		t.Errorf("unexpected proxy config (-want +got):\n%s", d)
	}
}

// pushRandomRegistryImage pushes to a plain HTTP registry, unless given the transport for a TLS one.
func pushRandomRegistryImage(t *testing.T, registryHost, repo, tag string, options ...remote.Option) {
	t.Helper()

	repoTag := repo + ":" + tag

	baseImg, err := random.Image(1024, 2)
	require.NoError(t, err)

	cfg, err := baseImg.ConfigFile()
	require.NoError(t, err)

	// match the default values that stereoscope uses
	cfg.OS = "linux"
	cfg.Architecture = runtime.GOARCH

	// update the image with the modified config with os/arch info
	img, err := mutate.ConfigFile(baseImg, cfg)
	require.NoError(t, err)

	opts := []name.Option{name.Insecure, name.WithDefaultRegistry(registryHost)}
	ref, err := name.ParseReference(repoTag, opts...)
	require.NoError(t, err)

	remoteopts := append([]remote.Option{remote.WithUserAgent("syft-test-util")}, options...)
	err = remote.Write(ref, img, remoteopts...)
	require.NoError(t, err)

	latestTag, err := name.NewTag(tag, opts...)
	require.NoError(t, err)
	err = remote.Tag(latestTag, img, remoteopts...)
	require.NoError(t, err)
}

// truncatingProxy forwards to upstream behind basic auth (user / pass), tearing the connection down partway through the first
// `drops` responses to each blob, so that the read has to be resumed repeatedly. more than one
// drop matters: a single splice exercises neither the budgets nor a second pass through
// verify.ReadCloser's running hash. it returns the proxy's host and a count of the truncations it
// has made.
func truncatingProxy(t *testing.T, upstream string, drops int) (string, func() int) {
	t.Helper()

	var mu sync.Mutex
	truncated := make(map[string]int)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// basic auth in front, so a resume has to authenticate the way the pull did
		if user, pass, ok := r.BasicAuth(); !ok || user != "user" || pass != "pass" {
			w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		req, err := http.NewRequestWithContext(r.Context(), r.Method, "http://"+upstream+r.URL.RequestURI(), nil)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		req.Header = r.Header.Clone()

		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer func() { _ = resp.Body.Close() }()

		body, err := io.ReadAll(resp.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}

		for key, values := range resp.Header {
			for _, value := range values {
				w.Header().Add(key, value)
			}
		}
		w.WriteHeader(resp.StatusCode)

		mu.Lock()
		truncate := r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/blobs/") &&
			len(body) > 1 && truncated[r.URL.Path] < drops
		if truncate {
			truncated[r.URL.Path]++
		}
		mu.Unlock()

		if truncate {
			_, _ = w.Write(body[:len(body)/2])
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}

		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)

	count := func() int {
		mu.Lock()
		defer mu.Unlock()

		total := 0
		for _, n := range truncated {
			total += n
		}
		return total
	}

	return strings.TrimPrefix(srv.URL, "http://"), count
}

func Test_RegistryProvider_resumesAgainstAGoContainerRegistryServer(t *testing.T) {
	// the resumable transport under the real go-containerregistry stack (remote.Get, the retry
	// transport, verify.ReadCloser's digest check, and the reopen client built by reopenClient with
	// the pull's own credentials) against go-containerregistry's own registry, which answers 416 to
	// an open-ended range. the proxy in front demands basic auth, so a resume that did not
	// authenticate the way the pull did would fail. a bearer registry is not exercised, the token
	// exchange being go-containerregistry's own
	upstream := makeRegistry(t)
	pushRandomRegistryImage(t, upstream, "resume-probe", "latest")

	generator := file.TempDirGenerator{}
	defer func() { _ = generator.Cleanup() }()

	// two drops per blob, so each is spliced more than once and the stall backoff engages. blobs this
	// small never make enough progress to reset it, so each extra drop costs a real second
	proxy, truncations := truncatingProxy(t, upstream, 2)
	imageStr := fmt.Sprintf("%s/resume-probe:latest", proxy)
	options := image.RegistryOptions{
		InsecureUseHTTP: true,
		Credentials:     []image.RegistryCredentials{{Authority: proxy, Username: "user", Password: "pass"}},
	}
	provider := NewRegistryProvider(&generator, options, imageStr, nil)

	img, err := provider.Provide(context.TODO())
	require.NoError(t, err, "the layer must survive a mid-stream drop and pass the digest check")
	require.NotNil(t, img)
	t.Cleanup(func() { _ = img.Cleanup() })

	// two layers and a config, and every drop asked for must actually have happened, or this test
	// passes without exercising a resume at all
	assert.Equal(t, 3*2, truncations())
}

func Test_RegistryProvider_blobResumeCanBeDisabled(t *testing.T) {
	// a caller meeting a registry that mishandles range requests needs a way to turn resuming off.
	// the flag governs three things and all three ride on the transport: the resume itself, the idle
	// clock that decides a silent read is a drop, and the client a reopen is reissued through
	ref, err := name.ParseReference("registry.example.com/img:latest")
	require.NoError(t, err)

	enabled := newEffectiveURLTransport(nil)
	_, err = prepareRemoteOptions(context.Background(), ref, image.RegistryOptions{}, nil, enabled)
	require.NoError(t, err)

	resumable, ok := enabled.base.(*resumableTransport)
	require.True(t, ok, "resuming is on by default")
	assert.NotNil(t, resumable.clientFor, "a reopen goes through its own authenticated client")
	assert.Positive(t, resumable.idleTimeout, "a read that falls silent is on a clock")

	disabled := newEffectiveURLTransport(nil)
	_, err = prepareRemoteOptions(context.Background(), ref, image.RegistryOptions{DisableBlobResume: true}, nil, disabled)
	require.NoError(t, err)

	assert.IsType(t, &http.Transport{}, disabled.base,
		"DisableBlobResume removes the transport, and the idle clock and reopen client with it")
}

func Test_reopenClient_aWaitingResumeCanBeCancelled(t *testing.T) {
	// a resume waiting on another's client build must still honour its own Close or cancellation,
	// which a mutex held across the build would not
	ref, err := name.ParseReference("registry.example.com/img:latest")
	require.NoError(t, err)

	building := make(chan struct{})
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	clientFor := reopenClient(ref, http.DefaultTransport, "stereoscope-test", func(context.Context) (authn.Authenticator, error) {
		close(building)
		<-release
		return nil, errors.New("never built")
	})

	go func() { _, _ = clientFor(context.Background()) }()
	<-building

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := clientFor(ctx)
		done <- err
	}()
	cancel()

	select {
	case err := <-done:
		assert.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("a cancelled resume kept waiting on another's client build")
	}
}

// basicAuthRegistry serves one blob behind basic auth, the way a self-hosted registry does: /v2/
// challenges, the first GET of the blob drops partway, and every range request is redirected to cdn
// with location, as a registry fronted by a CDN does.
type basicAuthRegistry struct {
	payload  []byte
	location func(r *http.Request) string

	mu         sync.Mutex
	pings      int
	userAgents []string
}

func (s *basicAuthRegistry) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if r.URL.Path == "/v2/" {
		s.pings++
	}

	if user, pass, ok := r.BasicAuth(); !ok || user != "user" || pass != "pass" {
		w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}

	if r.Header.Get("Range") != "" {
		s.userAgents = append(s.userAgents, r.Header.Get("User-Agent"))
		http.Redirect(w, r, s.location(r), http.StatusTemporaryRedirect)
		return
	}

	w.Header().Set("Content-Length", strconv.Itoa(len(s.payload)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(s.payload[:1000])
	w.(http.Flusher).Flush()
	panic(http.ErrAbortHandler)
}

func Test_reopenClient(t *testing.T) {
	// the resume client is built by hand beside go-containerregistry's, so its wiring is tested here
	// through go-containerregistry's own basic auth transport rather than a stand-in
	payload := payloadOfSize(8192)
	auth := func(context.Context) (authn.Authenticator, error) {
		return &authn.Basic{Username: "user", Password: "pass"}, nil
	}

	fetch := func(t *testing.T, registry *basicAuthRegistry) ([]byte, error) {
		t.Helper()

		srv := httptest.NewServer(registry)
		t.Cleanup(srv.Close)

		ref, err := name.ParseReference(strings.TrimPrefix(srv.URL, "http://")+"/img:latest", name.Insecure)
		require.NoError(t, err)

		transport := newResumableTransport(http.DefaultTransport, reopenClient(ref, http.DefaultTransport, "stereoscope-test", auth))
		transport.backoff = 0
		transport.idleTimeout = 5 * time.Second

		// the original request carries credentials the way go-containerregistry leaves them on it
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/v2/img/blobs/sha256:abc", nil)
		require.NoError(t, err)
		req.SetBasicAuth("user", "pass")

		resp, err := (&http.Client{Transport: transport}).Do(req)
		require.NoError(t, err)
		t.Cleanup(func() { _ = resp.Body.Close() })

		return io.ReadAll(resp.Body)
	}

	t.Run("resumes through auth and a redirect without leaking credentials", func(t *testing.T) {
		cdn := &flakyBlobServer{payload: payload, dropsLeft: 1, bytesPerDrop: 1000}
		cdnSrv := httptest.NewServer(cdn)
		t.Cleanup(cdnSrv.Close)

		registry := &basicAuthRegistry{payload: payload, location: func(*http.Request) string { return cdnSrv.URL }}

		got, err := fetch(t, registry)
		require.NoError(t, err)
		assert.Equal(t, payload, got)

		// the cdn shares the registry's hostname on another port, which is exactly where http.Client
		// would forward an Authorization it had been handed
		for i, h := range cdn.seenHeaders() {
			assert.Empty(t, h.Get("Authorization"), "the cdn saw credentials on request %d", i)
		}

		registry.mu.Lock()
		defer registry.mu.Unlock()
		assert.Equal(t, 1, registry.pings, "the client should be built once and reused across resumes")
		require.Len(t, registry.userAgents, 2)
		for _, ua := range registry.userAgents {
			assert.Contains(t, ua, "stereoscope-test")
		}
	})

	t.Run("refuses a redirect to a private address", func(t *testing.T) {
		registry := &basicAuthRegistry{payload: payload, location: func(*http.Request) string {
			return "http://10.0.0.1/blob?sig=sekrit"
		}}

		_, err := fetch(t, registry)
		require.Error(t, err)
		assert.ErrorIs(t, err, errResumeRefused)
		assert.NotContains(t, err.Error(), "sekrit", "a signed URL must not reach the error")
	})
}

func makeRegistry(t *testing.T) (registryHost string) {
	memoryBlobHandler := registry.NewInMemoryBlobHandler()
	registryInstance := registry.New(registry.WithBlobHandler(memoryBlobHandler))
	ts := httptest.NewServer(http.HandlerFunc(registryInstance.ServeHTTP))
	t.Cleanup(ts.Close)
	return strings.TrimPrefix(ts.URL, "http://")
}

func TestEffectiveURLTransport(t *testing.T) {
	tests := []struct {
		name           string
		originalHost   string
		redirectHost   string
		expectRedirect bool
	}{
		{
			name:           "no redirect",
			originalHost:   "example.com",
			redirectHost:   "example.com",
			expectRedirect: false,
		},
		{
			name:           "with redirect",
			originalHost:   "old.example.com",
			redirectHost:   "new.example.com",
			expectRedirect: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			transport := newEffectiveURLTransport(nil)

			// Create a mock request
			req := &http.Request{
				URL: &url.URL{Host: tt.originalHost},
			}

			// Create a mock response with effective URL
			resp := &http.Response{
				Request: &http.Request{
					URL: &url.URL{Host: tt.redirectHost},
				},
			}

			// Mock the base transport
			transport.base = &mockRoundTripper{resp: resp}

			// Make the request
			_, err := transport.RoundTrip(req)
			require.NoError(t, err)

			// Check effective host
			effectiveHost := transport.getEffectiveHost(tt.originalHost)
			if tt.expectRedirect {
				assert.Equal(t, tt.redirectHost, effectiveHost)
			} else {
				assert.Equal(t, tt.originalHost, effectiveHost)
			}
		})
	}
}

func TestRegistryProviderWithRedirect(t *testing.T) {
	// Create a test server that redirects
	redirectServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Redirect to the actual registry
		registryHost := makeRegistry(t)
		redirectURL := fmt.Sprintf("http://%s%s", registryHost, r.URL.Path)
		http.Redirect(w, r, redirectURL, http.StatusMovedPermanently)
	}))
	defer redirectServer.Close()

	// Create a registry provider with redirect server
	tmpDirGen := file.NewTempDirGenerator("oci-test")
	defer tmpDirGen.Cleanup()

	redirectHost := strings.TrimPrefix(redirectServer.URL, "http://")
	imageStr := fmt.Sprintf("%s/test:latest", redirectHost)

	provider := NewRegistryProvider(tmpDirGen, image.RegistryOptions{InsecureUseHTTP: true}, imageStr, nil)

	// Test that the provider handles redirects gracefully
	// Note: This test may not fully verify redirect behavior with a real image
	// due to complexity of setting up a complete registry with redirects,
	// but it ensures our code doesn't break with the redirect transport
	assert.NotNil(t, provider)
	assert.Equal(t, Registry, provider.Name())
}

// mockRoundTripper is a helper for testing
type mockRoundTripper struct {
	resp *http.Response
	err  error
}

func (m *mockRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return m.resp, m.err
}

func Test_reopenClient_permanentAuthFailuresAreRefused(t *testing.T) {
	// a rejected token request will not mend on retry, so it must end the resume rather than spend the
	// stall budget on backoff. anything else is retried, since the pull itself already got this far
	tests := []struct {
		name        string
		authErr     error
		pingStatus  int
		tokenStatus int
		tokenBody   string
		refused     bool
		wantClipped bool
	}{
		// a networked helper (ecr-login, gcloud) can fail for the same reason the blob dropped
		{name: "credential helper fails", authErr: errors.New("docker-credential-ecr-login: dial tcp: i/o timeout")},
		{name: "token request rejected", tokenStatus: http.StatusUnauthorized, refused: true},
		{name: "token server busy", tokenStatus: http.StatusServiceUnavailable},
		{
			// this registry is pinged over https and http, and the https attempt fails at the handshake.
			// the 400 is all go-containerregistry has to report, but it says nothing about credentials
			name:       "a ping that fails without rejecting credentials",
			pingStatus: http.StatusBadRequest,
		},
		{
			// go-containerregistry copies the response body into its error message, up to a 64 KiB
			// limit it refuses outright above. that error is wrapped into the one the layer read
			// fails with, so a registry must not be able to push raw bytes to a terminal through it
			name:        "a hostile token response is escaped and capped",
			tokenStatus: http.StatusForbidden,
			tokenBody:   "\x1b]0;pwned\x07" + strings.Repeat("A", 32*1024),
			refused:     true,
			wantClipped: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// a retry may stop at the credential helper and never reach the registry, so both count
			var attempts atomic.Int64
			var srv *httptest.Server
			srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempts.Add(1)
				if r.URL.Path == "/token" {
					w.WriteHeader(tt.tokenStatus)
					_, _ = io.WriteString(w, tt.tokenBody)
					return
				}
				if tt.pingStatus != 0 {
					w.WriteHeader(tt.pingStatus)
					return
				}
				w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="test"`, srv.URL))
				w.WriteHeader(http.StatusUnauthorized)
			}))
			t.Cleanup(srv.Close)

			ref, err := name.ParseReference(strings.TrimPrefix(srv.URL, "http://") + "/img:latest")
			require.NoError(t, err)

			clientFor := reopenClient(ref, http.DefaultTransport, "stereoscope-test", func(context.Context) (authn.Authenticator, error) {
				attempts.Add(1)
				return authn.Anonymous, tt.authErr
			})

			_, err = clientFor(context.Background())
			require.Error(t, err)
			if tt.refused {
				assert.ErrorIs(t, err, errResumeRefused)
			} else {
				assert.NotErrorIs(t, err, errResumeRefused)
			}

			if tt.wantClipped {
				assert.NotContains(t, err.Error(), "\x1b", "control characters must be escaped")
				assert.Less(t, len(err.Error()), maxErrorText+256, "the server's text must be capped")
			}

			// every blob of a fat image drops independently, so a refusal that is re-derived rather
			// than remembered costs another ping and token exchange each time
			spent := attempts.Load()
			_, again := clientFor(context.Background())
			require.Error(t, again)
			if tt.refused {
				assert.Equal(t, spent, attempts.Load(), "a settled refusal must not ping the registry again")
				assert.ErrorIs(t, again, errResumeRefused)
			} else {
				assert.Greater(t, attempts.Load(), spent, "a transient failure must be retried")
			}
		})
	}
}
