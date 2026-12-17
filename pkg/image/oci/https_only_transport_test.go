package oci

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anchore/stereoscope/pkg/file"
	"github.com/anchore/stereoscope/pkg/image"
)

// requestLog fronts a handler and records every request that reaches it.
type requestLog struct {
	next http.Handler

	mu       sync.Mutex
	requests []registryRequest
}

func (l *requestLog) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	l.mu.Lock()
	l.requests = append(l.requests, registryRequest{path: r.URL.Path, authorization: r.Header.Get("Authorization")})
	l.mu.Unlock()

	l.next.ServeHTTP(w, r)
}

func (l *requestLog) seen() []registryRequest {
	l.mu.Lock()
	defer l.mu.Unlock()

	return append([]registryRequest(nil), l.requests...)
}

func Test_httpsOnlyTransport(t *testing.T) {
	var sent atomic.Int64
	guard := &httpsOnlyTransport{inner: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		sent.Add(1)
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: req}, nil
	})}

	t.Run("https goes through", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodGet, "https://registry.example.com/v2/", nil)
		require.NoError(t, err)

		resp, err := guard.RoundTrip(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, int64(1), sent.Load())
	})

	t.Run("anything else is refused before it is sent", func(t *testing.T) {
		sent.Store(0)
		var closed atomic.Int64
		body := &countingBody{Reader: strings.NewReader("a body"), closed: &closed}

		req, err := http.NewRequest(http.MethodPost, "http://user:secret@registry.example.com:5000/token?sig=SIGNED", body)
		require.NoError(t, err)

		resp, err := guard.RoundTrip(req) //nolint:bodyclose
		assert.Nil(t, resp)
		require.ErrorIs(t, err, ErrHTTPSRequired)
		// read by operators in the output of whatever calls this, so no Go identifiers
		assert.Equal(t, `plain HTTP is not allowed: a request to "registry.example.com:5000" was refused because HTTPS is required`, err.Error())
		assert.Zero(t, sent.Load())
		assert.Equal(t, int64(1), closed.Load(), "the body of a request that is not sent must still be closed")
	})
}

func Test_httpsOnlyTransport_refusesWhateverIsNotHTTPS(t *testing.T) {
	// an allow-list of one, so that a scheme nobody thought of is not let through
	guard := &httpsOnlyTransport{inner: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("the request was sent")
		return nil, nil
	})}

	for _, target := range []string{"http://registry.example.com/v2/", "ws://registry.example.com/v2/", "//registry.example.com/v2/"} {
		req, err := http.NewRequest(http.MethodGet, target, nil)
		require.NoError(t, err)

		_, err = guard.RoundTrip(req) //nolint:bodyclose
		require.ErrorIs(t, err, ErrHTTPSRequired, target)
	}
}

func Test_requireHTTPS(t *testing.T) {
	base := getTransport(nil)

	// unset, the transport is handed back untouched, which is what leaves everything as it was
	assert.Same(t, base, requireHTTPS(base, image.RegistryOptions{}))

	guard, ok := requireHTTPS(base, image.RegistryOptions{RequireHTTPS: true}).(*httpsOnlyTransport)
	require.True(t, ok)
	assert.Same(t, base, guard.inner)
}

func Test_RequireHTTPS_plainHTTPRegistryIsRefused(t *testing.T) {
	// a registry on a loopback address, which go-containerregistry would try over http as well as
	// https without being asked to. it holds an image and accepts anything, so the only thing that
	// can stop a pull is the guard
	log := &requestLog{next: registry.New()}
	srv := httptest.NewServer(log)
	t.Cleanup(srv.Close)
	registryHost := strings.TrimPrefix(srv.URL, "http://")
	pushRandomRegistryImage(t, registryHost, "my-image", "the-tag")
	pushed := len(log.seen())
	imageStr := registryHost + "/my-image:the-tag"

	t.Setenv("DOCKER_CONFIG", t.TempDir())

	// credentials that would be volunteered to the registry on every request
	registryOptions := image.RegistryOptions{
		RequireHTTPS: true,
		Credentials:  []image.RegistryCredentials{{Authority: registryHost, Username: "user", Password: "pass"}},
	}

	t.Run("a pull", func(t *testing.T) {
		generator := file.TempDirGenerator{}
		t.Cleanup(func() { _ = generator.Cleanup() })

		img, err := NewRegistryProvider(&generator, registryOptions, imageStr, nil).Provide(within(t, time.Minute))
		assert.Nil(t, img)
		require.ErrorIs(t, err, ErrHTTPSRequired)
	})

	t.Run("calls made with RemoteOptions", func(t *testing.T) {
		ref, err := ParseRegistryReference(imageStr, registryOptions)
		require.NoError(t, err)
		options, err := RemoteOptions(within(t, time.Minute), ref, registryOptions, nil)
		require.NoError(t, err)

		_, err = remote.Head(ref, options...)
		require.ErrorIs(t, err, ErrHTTPSRequired)

		_, err = remote.List(ref.Context(), options...)
		require.ErrorIs(t, err, ErrHTTPSRequired)
	})

	t.Run("a ping made with RegistryTransport", func(t *testing.T) {
		require.ErrorIs(t, pingRegistry(within(t, time.Minute), t, registryHost, registryOptions), ErrHTTPSRequired)
	})

	// the https attempts did open connections, and each got as far as a TLS hello the server could
	// not read. no request, with or without credentials, was ever made
	assert.Empty(t, log.seen()[pushed:], "requests reached the registry over plain HTTP")

	t.Run("the same calls go through, credentials and all, without the option", func(t *testing.T) {
		// the control: this is what the option is there to stop
		allowed := registryOptions
		allowed.RequireHTTPS = false

		require.NoError(t, pingRegistry(within(t, time.Minute), t, registryHost, allowed))

		var withCredentials int
		for _, request := range log.seen()[pushed:] {
			if request.authorization != "" {
				withCredentials++
			}
		}
		assert.Positive(t, withCredentials)
	})
}

func Test_RequireHTTPS_httpsRegistryStillWorks(t *testing.T) {
	// the same loopback address, answering over TLS this time
	t.Setenv("DOCKER_CONFIG", t.TempDir())

	t.Run("a pull", func(t *testing.T) {
		srv := httptest.NewTLSServer(registry.New())
		t.Cleanup(srv.Close)
		registryHost := strings.TrimPrefix(srv.URL, "https://")
		pushRandomRegistryImage(t, registryHost, "my-image", "the-tag", remote.WithTransport(srv.Client().Transport))

		caFile := filepath.Join(t.TempDir(), "ca.pem")
		require.NoError(t, os.WriteFile(caFile, certificatePEM(srv), 0o600))

		generator := file.TempDirGenerator{}
		t.Cleanup(func() { _ = generator.Cleanup() })

		registryOptions := image.RegistryOptions{RequireHTTPS: true, CAFileOrDir: caFile}
		img, err := NewRegistryProvider(&generator, registryOptions, registryHost+"/my-image:the-tag", nil).Provide(within(t, time.Minute))
		require.NoError(t, err)
		require.NoError(t, img.Cleanup())
	})

	for _, scheme := range []string{"basic", "bearer"} {
		t.Run("a ping, "+scheme, func(t *testing.T) {
			srv := newAuthRegistry(t, scheme == "bearer", httptest.NewTLSServer)
			caFile := filepath.Join(t.TempDir(), "ca.pem")
			require.NoError(t, os.WriteFile(caFile, certificatePEM(srv.Server), 0o600))

			require.NoError(t, pingRegistry(within(t, time.Minute), t, srv.host(), image.RegistryOptions{
				RequireHTTPS: true,
				CAFileOrDir:  caFile,
				Credentials:  []image.RegistryCredentials{{Authority: srv.host(), Username: "user", Password: "pass"}},
			}))
		})
	}

	t.Run("a certificate that is not trusted is an error, and nothing falls back to http", func(t *testing.T) {
		srv := newAuthRegistry(t, false, httptest.NewTLSServer)

		err := pingRegistry(within(t, time.Minute), t, srv.host(), image.RegistryOptions{
			RequireHTTPS: true,
			Credentials:  []image.RegistryCredentials{{Authority: srv.host(), Username: "user", Password: "pass"}},
		})

		// both of the attempts go-containerregistry makes are reported, the https one first, so
		// ErrHTTPSRequired being in the chain does not mean the registry is a plain HTTP one
		require.ErrorContains(t, err, "x509")
		require.ErrorIs(t, err, ErrHTTPSRequired)
		assert.Less(t, strings.Index(err.Error(), "x509"), strings.Index(err.Error(), ErrHTTPSRequired.Error()))
		assert.Empty(t, srv.seen())
	})
}

func Test_RequireHTTPS_redirectsToPlainHTTPAreRefused(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", t.TempDir())

	plain := &requestLog{next: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("served over plain HTTP"))
	})}
	storage := httptest.NewServer(plain)
	t.Cleanup(storage.Close)

	t.Run("a registry sending a request elsewhere", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v2/" {
				w.WriteHeader(http.StatusOK)
				return
			}
			http.Redirect(w, r, storage.URL+r.URL.Path, http.StatusTemporaryRedirect)
		}))
		t.Cleanup(srv.Close)

		caFile := filepath.Join(t.TempDir(), "ca.pem")
		require.NoError(t, os.WriteFile(caFile, certificatePEM(srv), 0o600))
		registryOptions := image.RegistryOptions{RequireHTTPS: true, CAFileOrDir: caFile}

		ref, err := ParseRegistryReference(strings.TrimPrefix(srv.URL, "https://")+"/my-image:the-tag", registryOptions)
		require.NoError(t, err)
		options, err := RemoteOptions(within(t, time.Minute), ref, registryOptions, nil)
		require.NoError(t, err)

		_, err = remote.Head(ref, options...)
		require.ErrorIs(t, err, ErrHTTPSRequired)
		require.ErrorContains(t, err, strings.TrimPrefix(storage.URL, "http://"))
	})

	t.Run("a registry sending a resumed blob elsewhere", func(t *testing.T) {
		// the blob drops partway, and the range request that resumes it is redirected. that request
		// goes out through a client of its own rather than the one the pull uses
		srv := httptest.NewTLSServer(&basicAuthRegistry{
			payload:  payloadOfSize(8192),
			location: func(r *http.Request) string { return storage.URL + r.URL.Path },
		})
		t.Cleanup(srv.Close)

		caFile := filepath.Join(t.TempDir(), "ca.pem")
		require.NoError(t, os.WriteFile(caFile, certificatePEM(srv), 0o600))
		registryHost := strings.TrimPrefix(srv.URL, "https://")
		registryOptions := image.RegistryOptions{
			RequireHTTPS: true,
			CAFileOrDir:  caFile,
			Credentials:  []image.RegistryCredentials{{Authority: registryHost, Username: "user", Password: "pass"}},
		}

		ref, err := ParseRegistryReference(registryHost+"/img:latest", registryOptions)
		require.NoError(t, err)
		effective := newEffectiveURLTransport(nil)
		_, err = prepareRemoteOptions(context.Background(), ref, registryOptions, nil, effective)
		require.NoError(t, err)
		resumable, ok := effective.base.(*resumableTransport)
		require.True(t, ok)
		// the wait between attempts is not what is being measured
		resumable.backoff = 0

		req, err := http.NewRequestWithContext(within(t, time.Minute), http.MethodGet, srv.URL+"/v2/img/blobs/sha256:abc", nil)
		require.NoError(t, err)
		req.SetBasicAuth("user", "pass")
		resp, err := (&http.Client{Transport: effective}).Do(req)
		require.NoError(t, err)
		t.Cleanup(func() { _ = resp.Body.Close() })

		_, err = io.ReadAll(resp.Body)
		require.ErrorIs(t, err, ErrHTTPSRequired)
	})

	assert.Empty(t, plain.seen(), "a redirected request reached plain HTTP storage")
}

func Test_RequireHTTPS_withInsecureUseHTTPIsAnError(t *testing.T) {
	// neither may quietly win: one way credentials go out in the clear, the other every request fails
	registryHost := makeRegistry(t)
	pushRandomRegistryImage(t, registryHost, "my-image", "the-tag")
	imageStr := registryHost + "/my-image:the-tag"

	t.Setenv("DOCKER_CONFIG", t.TempDir())

	registryOptions := image.RegistryOptions{RequireHTTPS: true, InsecureUseHTTP: true}
	const want = "RegistryOptions.RequireHTTPS and RegistryOptions.InsecureUseHTTP are both set"

	generator := file.TempDirGenerator{}
	t.Cleanup(func() { _ = generator.Cleanup() })
	img, err := NewRegistryProvider(&generator, registryOptions, imageStr, nil).Provide(context.Background())
	assert.Nil(t, img)
	require.ErrorContains(t, err, want)

	ref, err := ParseRegistryReference(imageStr, registryOptions)
	require.NoError(t, err)
	options, err := RemoteOptions(context.Background(), ref, registryOptions, nil)
	assert.Nil(t, options)
	require.ErrorContains(t, err, want)

	parsed, err := ParseRegistry(registryHost, registryOptions)
	require.NoError(t, err)
	roundTripper, authenticator, err := RegistryTransport(context.Background(), parsed, registryOptions)
	assert.Nil(t, roundTripper)
	assert.Nil(t, authenticator)
	require.ErrorContains(t, err, want)

	// asked for on its own, plain HTTP is still what it was
	registryOptions.RequireHTTPS = false
	img, err = NewRegistryProvider(&generator, registryOptions, imageStr, nil).Provide(context.Background())
	require.NoError(t, err)
	require.NoError(t, img.Cleanup())
}

func Test_RequireHTTPS_TLSSettingsThatCannotBeLoadedAreAnError(t *testing.T) {
	// the exception for settings that cannot be loaded belongs to InsecureUseHTTP, which cannot be
	// set beside this, so there is no exception here
	registry, err := ParseRegistry("127.0.0.1:5000", image.RegistryOptions{})
	require.NoError(t, err)

	_, _, err = RegistryTransport(context.Background(), registry, image.RegistryOptions{
		RequireHTTPS:           true,
		DisableDefaultKeychain: true,
		CAFileOrDir:            filepath.Join(t.TempDir(), "missing.pem"),
	})
	require.ErrorContains(t, err, "unable to configure TLS transport")
}
