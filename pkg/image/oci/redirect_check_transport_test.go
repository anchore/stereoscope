package oci

import (
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anchore/stereoscope/pkg/image"
)

func Test_permitsRedirect(t *testing.T) {
	tests := []struct {
		name     string
		origin   string
		target   string
		registry string
		// refused is whether the redirect is refused without, and with, AllowPrivateAddresses
		refused [2]bool
	}{
		{name: "the same host", origin: "https://10.0.0.5:5050/v2/", target: "https://10.0.0.5:5051/v2/", registry: "10.0.0.5"},
		{name: "the same host by name, in another case", origin: "https://Registry.Test/v2", target: "https://registry.test/v2/", registry: "registry.test"},
		{name: "the registry's host, from elsewhere", origin: "https://cdn.test/x", target: "https://10.0.0.5/v2/", registry: "10.0.0.5"},
		{name: "a public name", origin: "https://registry.test/v2/", target: "https://cdn.test/v2/", registry: "registry.test"},
		{name: "a public address", origin: "https://registry.test/v2/", target: "https://8.8.8.8/v2/", registry: "registry.test"},
		{name: "a private address", origin: "https://registry.test/v2/", target: "http://10.0.0.9/", registry: "registry.test", refused: [2]bool{true, false}},
		{name: "a private IPv6 address", origin: "https://registry.test/v2/", target: "http://[fd12::1]/", registry: "registry.test", refused: [2]bool{true, false}},
		{name: "the instance metadata service", origin: "https://registry.test/v2/", target: "http://169.254.169.254/latest", registry: "registry.test", refused: [2]bool{true, true}},
		{name: "the IPv6 instance metadata service", origin: "https://registry.test/v2/", target: "http://[fd00:ec2::254]/", registry: "registry.test", refused: [2]bool{true, true}},
		{name: "an IPv4-mapped metadata address", origin: "https://registry.test/v2/", target: "http://[::ffff:169.254.169.254]/", registry: "registry.test", refused: [2]bool{true, true}},
		{name: "a link-local IPv6 address", origin: "https://registry.test/v2/", target: "http://[fe80::1]:9000/", registry: "registry.test", refused: [2]bool{true, true}},
		{name: "a link-local IPv6 address with a zone", origin: "https://registry.test/v2/", target: "http://[fe80::1%25eth0]/", registry: "registry.test", refused: [2]bool{true, true}},
		{name: "the metadata service as a decimal", origin: "https://registry.test/v2/", target: "http://2852039166/", registry: "registry.test", refused: [2]bool{true, true}},
		{name: "a loopback address in short form", origin: "https://registry.test/v2/", target: "http://127.1/", registry: "registry.test", refused: [2]bool{true, true}},
		{name: "the unspecified address", origin: "https://registry.test/v2/", target: "http://0.0.0.0/", registry: "registry.test", refused: [2]bool{true, true}},
		{name: "a multicast address", origin: "https://registry.test/v2/", target: "http://224.0.0.1/", registry: "registry.test", refused: [2]bool{true, true}},
		{name: "loopback, for a registry not on loopback", origin: "https://registry.test/v2/", target: "http://127.0.0.1:9000/", registry: "registry.test", refused: [2]bool{true, true}},
		{name: "loopback, for a registry on loopback", origin: "http://127.0.0.1:5000/v2/", target: "http://127.0.0.2:9000/", registry: "127.0.0.1"},
		{name: "loopback, for a registry named localhost", origin: "http://localhost:5000/v2/", target: "http://[::1]:9000/", registry: "localhost"},
	}

	for _, tt := range tests {
		for i, allowPrivate := range []bool{false, true} {
			t.Run(tt.name, func(t *testing.T) {
				origin, err := url.Parse(tt.origin)
				require.NoError(t, err)
				target, err := url.Parse(tt.target)
				require.NoError(t, err)

				err = permitsRedirect(origin, target, tt.registry, allowPrivate)
				if !tt.refused[i] {
					require.NoError(t, err, "AllowPrivateAddresses=%v", allowPrivate)
					return
				}

				require.ErrorIs(t, err, ErrAddressNotAllowed, "AllowPrivateAddresses=%v", allowPrivate)
				// the host alone, since the rest of a URL may be signed
				assert.NotContains(t, err.Error(), target.Path)
			})
		}
	}
}

// fakeTransport answers every request with the response it is given, and counts what it is sent.
type fakeTransport struct {
	sent int
}

func (f *fakeTransport) RoundTrip(*http.Request) (*http.Response, error) {
	f.sent++

	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}}, nil
}

func Test_redirectCheckTransport_onlyHopsAreChecked(t *testing.T) {
	inner := &fakeTransport{}
	rt := checkRedirects(inner, "registry.test:5000", image.RegistryOptions{})

	// the first request of a client is whatever the caller chose, here an address no hop may go to
	first, err := http.NewRequest(http.MethodGet, "http://169.254.169.254/", nil)
	require.NoError(t, err)

	resp, err := rt.RoundTrip(first)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, 1, inner.sent)

	// the same request as a hop of a redirect from the registry
	origin, err := http.NewRequest(http.MethodGet, "https://registry.test:5000/v2/", nil)
	require.NoError(t, err)

	body := &closeRecorder{Reader: strings.NewReader("x")}
	hop, err := http.NewRequest(http.MethodPut, "http://169.254.169.254/", body)
	require.NoError(t, err)
	hop.Response = &http.Response{StatusCode: http.StatusTemporaryRedirect, Request: origin}

	_, err = rt.RoundTrip(hop)
	require.ErrorIs(t, err, ErrAddressNotAllowed)
	assert.Equal(t, 1, inner.sent, "a refused hop is never sent")
	assert.True(t, body.closed, "the body of a refused hop is closed")
}

type closeRecorder struct {
	io.Reader
	closed bool
}

func (c *closeRecorder) Close() error {
	c.closed = true

	return nil
}

// redirectPing answers the registry ping, GET /v2/, with a redirect to target, and hands everything
// else to next.
func redirectPing(target string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/" && r.URL.RawQuery == "" {
			http.Redirect(w, r, target, http.StatusFound)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func Test_checkRedirects_registryPing(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", t.TempDir())

	content := registryContent(t)

	// where a ping redirected by the registry is sent, and whether it may be with and without
	// AllowPrivateAddresses
	targets := []struct {
		name string
		// url is where the registry redirects its ping, and dial the address that is dialed for it
		url  string
		dial string
		// registry is the registry's address, when it is not registryAddr
		registry string
		refused  [2]bool
	}{
		{name: "the instance metadata service", url: "http://169.254.169.254/v2/", dial: "169.254.169.254:80", refused: [2]bool{true, true}},
		{name: "a link-local IPv6 address", url: "http://[fe80::1]:9000/v2/", dial: "[fe80::1]:9000", refused: [2]bool{true, true}},
		{name: "the metadata service as a decimal", url: "http://2852039166/v2/", dial: "2852039166:80", refused: [2]bool{true, true}},
		{name: "a loopback address", url: "http://127.0.0.1:9000/v2/", dial: "127.0.0.1:9000", refused: [2]bool{true, true}},
		{name: "a private address", url: "http://" + storageAddr + "/v2/", dial: storageAddr, refused: [2]bool{true, false}},
		{name: "the same host", url: "/v2/?moved", dial: registryAddr},
		{name: "another port of the same host", url: "http://10.0.0.5:5051/v2/", dial: "10.0.0.5:5051"},
		{name: "a public name", url: "http://registry.test:5000/v2/", dial: "registry.test:5000"},
		{name: "another loopback address, for a registry on loopback", url: "http://127.0.0.2:9000/v2/", dial: "127.0.0.2:9000", registry: "127.0.0.1:5050"},
	}

	for _, target := range targets {
		for i, allowPrivate := range []bool{false, true} {
			for _, way := range waysIn {
				name := target.name + "/AllowPrivateAddresses=" + map[bool]string{false: "off", true: "on"}[allowPrivate] + "/" + way.name
				t.Run(name, func(t *testing.T) {
					registryHost := registryAddr
					if target.registry != "" {
						registryHost = target.registry
					}

					n := newFakeNetwork(t)
					n.serve(t, registryHost, redirectPing(target.url, content))
					reached := n.serve(t, target.dial, content)
					if target.dial == registryHost {
						reached = nil
					}

					err := way.do(t, registryHost, image.RegistryOptions{AllowPrivateAddresses: allowPrivate})
					if !target.refused[i] {
						require.NoError(t, err)
						if reached != nil {
							assert.NotEmpty(t, reached.seen(), "the ping followed the redirect")
						}
						return
					}

					require.ErrorIs(t, err, ErrAddressNotAllowed)
					assert.Empty(t, reached.seen())
					assert.False(t, n.wasDialed(target.dial), "nothing is sent to a refused address")
				})
			}
		}
	}

	t.Run("by way of a public name", func(t *testing.T) {
		for _, allowPrivate := range []bool{false, true} {
			n := newFakeNetwork(t)
			n.serve(t, registryAddr, redirectPing("http://cdn.test:9000/v2/", content))
			cdn := n.serve(t, "cdn.test:9000", redirectAll("http://169.254.169.254"))
			metadata := n.serve(t, "169.254.169.254:80", content)

			err := provide(t, registryAddr, image.RegistryOptions{AllowPrivateAddresses: allowPrivate})
			require.ErrorIs(t, err, ErrAddressNotAllowed)
			assert.NotEmpty(t, cdn.seen())
			assert.Empty(t, metadata.seen())
			assert.False(t, n.wasDialed("169.254.169.254:80"))
		}
	})
}

// a refusal, as the client hands it up, is not one of the failures the retry sends a request again for
func Test_checkRedirects_notRetried(t *testing.T) {
	origin, err := url.Parse("https://registry.test/v2/")
	require.NoError(t, err)
	target, err := url.Parse("http://169.254.169.254/")
	require.NoError(t, err)

	refusal := permitsRedirect(origin, target, "registry.test", false)
	require.ErrorIs(t, refusal, ErrAddressNotAllowed)

	assert.False(t, retryableError(&url.Error{Op: http.MethodGet, URL: target.String(), Err: refusal}))
}
