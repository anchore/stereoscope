package oci

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	containerregistryV1Types "github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anchore/stereoscope/pkg/file"
	"github.com/anchore/stereoscope/pkg/image"
)

const (
	registryAddr = "10.0.0.5:5050"
	storageAddr  = "10.0.0.9:9000"
	tokensAddr   = "10.0.0.7:8080"

	// what go-containerregistry says when it refuses a redirect and a realm
	upstreamRedirectRefusal = "SSRF protection"
	upstreamRealmRefusal    = "is a private or link-local address"
	upstreamSchemeRefusal   = `realm scheme "http" not allowed`
)

// fakeNetwork stands in for the network beneath the provider, so that a test can put a server at
// 10.0.0.5 or see that nothing was sent to 169.254.169.254. the provider clones
// http.DefaultTransport, which is the only place a dialer can be put. an address with no server is
// never dialed for real.
type fakeNetwork struct {
	mu     sync.Mutex
	routes map[string]string
	dialed []string
}

func newFakeNetwork(t *testing.T) *fakeNetwork {
	t.Helper()

	n := &fakeNetwork{routes: make(map[string]string)}
	dialer := &net.Dialer{}

	previous := http.DefaultTransport
	http.DefaultTransport = &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			n.mu.Lock()
			n.dialed = append(n.dialed, addr)
			to, ok := n.routes[addr]
			n.mu.Unlock()

			if !ok {
				return nil, fmt.Errorf("fake network: nothing is listening at %s", addr)
			}

			return dialer.DialContext(ctx, network, to)
		},
	}
	t.Cleanup(func() { http.DefaultTransport = previous })

	return n
}

func (n *fakeNetwork) wasDialed(addr string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()

	for _, dialed := range n.dialed {
		if dialed == addr {
			return true
		}
	}

	return false
}

type seenRequest struct {
	method        string
	path          string
	query         url.Values
	authorization string
	byteRange     string
}

// site is a server at an address of the fake network that records what it is sent.
type site struct {
	mu       sync.Mutex
	requests []seenRequest
}

func (n *fakeNetwork) serve(t *testing.T, addr string, handler http.Handler) *site {
	t.Helper()

	return n.start(t, addr, handler, (*httptest.Server).Start)
}

func (n *fakeNetwork) serveTLS(t *testing.T, addr string, handler http.Handler) *site {
	t.Helper()

	return n.start(t, addr, handler, (*httptest.Server).StartTLS)
}

func (n *fakeNetwork) start(t *testing.T, addr string, handler http.Handler, start func(*httptest.Server)) *site {
	t.Helper()

	s := &site{}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.requests = append(s.requests, seenRequest{
			method:        r.Method,
			path:          r.URL.Path,
			query:         r.URL.Query(),
			authorization: r.Header.Get("Authorization"),
			byteRange:     r.Header.Get("Range"),
		})
		s.mu.Unlock()

		handler.ServeHTTP(w, r)
	}))
	// the failed TLS handshakes of go-containerregistry's ping are expected
	server.Config.ErrorLog = nil
	start(server)
	t.Cleanup(server.Close)

	n.mu.Lock()
	n.routes[addr] = server.Listener.Addr().String()
	n.mu.Unlock()

	return s
}

func (s *site) seen() []seenRequest {
	s.mu.Lock()
	defer s.mu.Unlock()

	return append([]seenRequest(nil), s.requests...)
}

func (s *site) authorizations() []string {
	var out []string
	for _, r := range s.seen() {
		out = append(out, r.authorization)
	}

	return out
}

// registryContent is an in-memory registry holding my-image:the-tag, to be put behind the handlers
// below at whatever address a test wants.
func registryContent(t *testing.T) http.Handler {
	t.Helper()

	handler := registry.New()
	direct := httptest.NewServer(handler)
	t.Cleanup(direct.Close)

	pushRandomRegistryImage(t, strings.TrimPrefix(direct.URL, "http://"), "my-image", "the-tag")

	return handler
}

func isBlobPath(path string) bool {
	return strings.Contains(path, "/blobs/sha256:")
}

// redirectBlobs answers a request for a blob with a redirect to the same path at base.
func redirectBlobs(base string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isBlobPath(r.URL.Path) {
			http.Redirect(w, r, base+r.URL.Path, http.StatusTemporaryRedirect)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// redirectAll answers every request with a redirect to the same path at base.
func redirectAll(base string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, base+r.URL.Path, http.StatusTemporaryRedirect)
	})
}

// requireBearer asks for the token the token service below gives out, naming realm as where to
// get it.
func requireBearer(realm string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer the-token" {
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm=%q,service="the-service",scope="repository:my-image:pull"`, realm))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// requireBasic asks for user / pass on every request.
func requireBasic(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, pass, _ := r.BasicAuth(); user != "user" || pass != "pass" {
			w.Header().Set("WWW-Authenticate", `Basic realm="registry"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// tokenService gives the token out in exchange for user / pass, or to anyone when anonymous.
func tokenService(anonymous bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, pass, _ := r.BasicAuth(); !anonymous && (user != "user" || pass != "pass") {
			w.Header().Set("WWW-Authenticate", `Basic realm="tokens"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"token":"the-token"}`))
	})
}

func userPass(authority string) []image.RegistryCredentials {
	return []image.RegistryCredentials{{Authority: authority, Username: "user", Password: "pass"}}
}

// the three ways into the provider's transport. each is handed the host of a registry holding
// my-image:the-tag.
type wayIn struct {
	name string
	// reads says whether it fetches blobs, which a ping of the registry does not
	reads bool
	do    func(t *testing.T, registryHost string, registryOptions image.RegistryOptions) error
}

var waysIn = []wayIn{
	{
		name:  "Provide",
		reads: true,
		do: func(t *testing.T, registryHost string, registryOptions image.RegistryOptions) error {
			t.Helper()

			generator := file.TempDirGenerator{}
			t.Cleanup(func() { _ = generator.Cleanup() })

			img, err := NewRegistryProvider(&generator, registryOptions, registryHost+"/my-image:the-tag", nil).Provide(within(t, time.Minute))
			if err != nil {
				return err
			}

			return img.Cleanup()
		},
	},
	{
		name:  "RemoteOptions",
		reads: true,
		do: func(t *testing.T, registryHost string, registryOptions image.RegistryOptions) error {
			t.Helper()

			ref, err := ParseRegistryReference(registryHost+"/my-image:the-tag", registryOptions)
			require.NoError(t, err)

			options, err := RemoteOptions(within(t, time.Minute), ref, registryOptions, nil)
			if err != nil {
				return err
			}

			img, err := remote.Image(ref, options...)
			if err != nil {
				return err
			}

			layers, err := img.Layers()
			if err != nil {
				return err
			}

			for _, layer := range layers {
				if err := readLayer(layer); err != nil {
					return err
				}
			}

			return nil
		},
	},
	{
		name: "RegistryTransport",
		do: func(t *testing.T, registryHost string, registryOptions image.RegistryOptions) error {
			t.Helper()

			return pingRegistry(within(t, time.Minute), t, registryHost, registryOptions)
		},
	},
}

func readLayer(layer v1.Layer) error {
	rc, err := layer.Compressed()
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()

	_, err = io.Copy(io.Discard, rc)

	return err
}

func provide(t *testing.T, registryHost string, registryOptions image.RegistryOptions) error {
	t.Helper()

	return waysIn[0].do(t, registryHost, registryOptions)
}

func Test_AllowPrivateAddresses(t *testing.T) {
	// nothing here may be answered by credentials on the machine running the test
	t.Setenv("DOCKER_CONFIG", t.TempDir())

	content := registryContent(t)

	tests := []struct {
		name string
		// realm says the shape is about authentication, which a ping of the registry exercises
		realm bool
		// build puts the registry and whatever it leads to on the network, and returns its host
		build   func(t *testing.T, n *fakeNetwork) string
		options image.RegistryOptions
		// what go-containerregistry refuses the shape with by default, or "" when it works
		refusal string
		// whether it is still refused with AllowPrivateAddresses set
		stillRefused bool
	}{
		{
			name:  "registry at a private address with the realm on its own host and port",
			realm: true,
			build: func(t *testing.T, n *fakeNetwork) string {
				mux := http.NewServeMux()
				mux.Handle("/token", tokenService(false))
				mux.Handle("/", requireBearer("http://"+registryAddr+"/token", content))
				n.serve(t, registryAddr, mux)
				return registryAddr
			},
		},
		{
			name:  "realm given by hostname",
			realm: true,
			build: func(t *testing.T, n *fakeNetwork) string {
				n.serve(t, registryAddr, requireBearer("http://tokens.test:8080/token", content))
				n.serve(t, "tokens.test:8080", tokenService(false))
				return registryAddr
			},
		},
		{
			name:  "realm on another port of the registry's private address",
			realm: true,
			build: func(t *testing.T, n *fakeNetwork) string {
				n.serve(t, registryAddr, requireBearer("http://10.0.0.5:8080/token", content))
				n.serve(t, "10.0.0.5:8080", tokenService(false))
				return registryAddr
			},
			refusal: upstreamRealmRefusal,
		},
		{
			name:  "realm on another private address",
			realm: true,
			build: func(t *testing.T, n *fakeNetwork) string {
				n.serve(t, registryAddr, requireBearer("http://"+tokensAddr+"/token", content))
				n.serve(t, tokensAddr, tokenService(false))
				return registryAddr
			},
			refusal: upstreamRealmRefusal,
		},
		{
			name:  "https realm on another private address of an https registry",
			realm: true,
			build: func(t *testing.T, n *fakeNetwork) string {
				n.serveTLS(t, registryAddr, requireBearer("https://"+tokensAddr+"/token", content))
				n.serveTLS(t, tokensAddr, tokenService(false))
				return registryAddr
			},
			options: image.RegistryOptions{InsecureSkipTLSVerify: true},
			refusal: upstreamRealmRefusal,
		},
		{
			name:  "http realm of an https registry",
			realm: true,
			build: func(t *testing.T, n *fakeNetwork) string {
				n.serveTLS(t, registryAddr, requireBearer("http://"+tokensAddr+"/token", content))
				n.serve(t, tokensAddr, tokenService(false))
				return registryAddr
			},
			options: image.RegistryOptions{InsecureSkipTLSVerify: true},
			refusal: upstreamSchemeRefusal,
			// plain HTTP was not asked for
			stillRefused: true,
		},
		{
			name:  "http realm of an https registry, with plain HTTP allowed",
			realm: true,
			build: func(t *testing.T, n *fakeNetwork) string {
				n.serveTLS(t, registryAddr, requireBearer("http://"+tokensAddr+"/token", content))
				n.serve(t, tokensAddr, tokenService(false))
				return registryAddr
			},
			options: image.RegistryOptions{InsecureSkipTLSVerify: true, InsecureUseHTTP: true},
			refusal: upstreamSchemeRefusal,
		},
		{
			name: "blob redirect to storage given by hostname",
			build: func(t *testing.T, n *fakeNetwork) string {
				n.serve(t, registryAddr, redirectBlobs("http://storage.test:9000", content))
				n.serve(t, "storage.test:9000", content)
				return registryAddr
			},
		},
		{
			name: "blob redirect to another private address",
			build: func(t *testing.T, n *fakeNetwork) string {
				n.serve(t, registryAddr, redirectBlobs("http://"+storageAddr, content))
				n.serve(t, storageAddr, content)
				return registryAddr
			},
			refusal: upstreamRedirectRefusal,
		},
		{
			name: "blob redirect from a registry given by hostname to a private address",
			build: func(t *testing.T, n *fakeNetwork) string {
				n.serve(t, "registry.test:5050", redirectBlobs("http://"+storageAddr, content))
				n.serve(t, storageAddr, content)
				return "registry.test:5050"
			},
			options: image.RegistryOptions{InsecureUseHTTP: true},
			refusal: upstreamRedirectRefusal,
		},
		{
			name: "blob redirect of an https registry to https storage at a private address",
			build: func(t *testing.T, n *fakeNetwork) string {
				n.serveTLS(t, registryAddr, redirectBlobs("https://"+storageAddr, content))
				n.serveTLS(t, storageAddr, content)
				return registryAddr
			},
			options: image.RegistryOptions{InsecureSkipTLSVerify: true},
			refusal: upstreamRedirectRefusal,
		},
		{
			name: "blob redirect of an https registry to http storage at a private address",
			build: func(t *testing.T, n *fakeNetwork) string {
				n.serveTLS(t, registryAddr, redirectBlobs("http://"+storageAddr, content))
				n.serve(t, storageAddr, content)
				return registryAddr
			},
			options: image.RegistryOptions{InsecureSkipTLSVerify: true},
			refusal: upstreamRedirectRefusal,
			// plain HTTP was not asked for
			stillRefused: true,
		},
		{
			name: "blob redirect of an https registry to http storage at a private address, with plain HTTP allowed",
			build: func(t *testing.T, n *fakeNetwork) string {
				n.serveTLS(t, registryAddr, redirectBlobs("http://"+storageAddr, content))
				n.serve(t, storageAddr, content)
				return registryAddr
			},
			options: image.RegistryOptions{InsecureSkipTLSVerify: true, InsecureUseHTTP: true},
			refusal: upstreamRedirectRefusal,
		},
		{
			name: "blob redirect of a registry named localhost to a loopback address",
			build: func(t *testing.T, n *fakeNetwork) string {
				n.serve(t, "localhost:5050", redirectBlobs("http://127.0.0.1:9000", content))
				n.serve(t, "127.0.0.1:9000", content)
				return "localhost:5050"
			},
			refusal: upstreamRedirectRefusal,
		},
		{
			name: "blob redirect of a registry at a private address to a loopback address",
			build: func(t *testing.T, n *fakeNetwork) string {
				n.serve(t, registryAddr, redirectBlobs("http://127.0.0.1:9000", content))
				n.serve(t, "127.0.0.1:9000", content)
				return registryAddr
			},
			refusal: upstreamRedirectRefusal,
			// what is local to the caller is not the registry's to reach
			stillRefused: true,
		},
		{
			name:  "realm at a loopback address for a registry at a private address",
			realm: true,
			build: func(t *testing.T, n *fakeNetwork) string {
				n.serve(t, registryAddr, requireBearer("http://127.0.0.1:8080/token", content))
				n.serve(t, "127.0.0.1:8080", tokenService(false))
				return registryAddr
			},
			refusal:      upstreamRealmRefusal,
			stillRefused: true,
		},
	}

	for _, tt := range tests {
		for _, way := range waysIn {
			if !way.reads && !tt.realm {
				continue
			}

			t.Run(tt.name+"/"+way.name, func(t *testing.T) {
				options := tt.options
				options.Credentials = userPass("")

				t.Run("default", func(t *testing.T) {
					err := way.do(t, tt.build(t, newFakeNetwork(t)), options)
					if tt.refusal == "" {
						require.NoError(t, err)
						return
					}
					require.ErrorContains(t, err, tt.refusal)
				})

				t.Run("allowed", func(t *testing.T) {
					options.AllowPrivateAddresses = true

					err := way.do(t, tt.build(t, newFakeNetwork(t)), options)
					if !tt.stillRefused {
						require.NoError(t, err)
						return
					}
					// left to go-containerregistry, which says what it says without the option
					require.ErrorContains(t, err, tt.refusal)
				})
			})
		}
	}
}

func Test_AllowPrivateAddresses_neverReached(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", t.TempDir())

	content := registryContent(t)

	// where nothing a registry says may lead, with the address a request for it would be dialed at
	forbidden := []struct {
		name string
		host string
		dial string
	}{
		{name: "the instance metadata service", host: "169.254.169.254", dial: "169.254.169.254:80"},
		{name: "a link-local IPv4 address with a port", host: "169.254.10.10:9000", dial: "169.254.10.10:9000"},
		{name: "a link-local IPv6 address", host: "[fe80::1]:9000", dial: "[fe80::1]:9000"},
		{name: "the IPv6 instance metadata service", host: "[fd00:ec2::254]", dial: "[fd00:ec2::254]:80"},
		{name: "the IPv4-mapped instance metadata service", host: "[::ffff:169.254.169.254]", dial: "[::ffff:169.254.169.254]:80"},
		{name: "the unspecified address", host: "0.0.0.0:9000", dial: "0.0.0.0:9000"},
		{name: "the instance metadata service as a decimal", host: "2852039166", dial: "2852039166:80"},
		{name: "a loopback address", host: "127.0.0.1:9000", dial: "127.0.0.1:9000"},
		{name: "a loopback address in short form", host: "127.1:9000", dial: "127.1:9000"},
	}

	allowed := image.RegistryOptions{AllowPrivateAddresses: true, Credentials: userPass("")}

	for _, target := range forbidden {
		t.Run(target.name, func(t *testing.T) {
			t.Run("redirect", func(t *testing.T) {
				n := newFakeNetwork(t)
				n.serve(t, registryAddr, redirectBlobs("http://"+target.host, content))
				reached := n.serve(t, target.dial, content)

				require.Error(t, provide(t, registryAddr, allowed))
				assert.Empty(t, reached.seen())
				assert.False(t, n.wasDialed(target.dial))
			})

			t.Run("redirect after one to a private address", func(t *testing.T) {
				n := newFakeNetwork(t)
				n.serve(t, registryAddr, redirectBlobs("http://"+storageAddr, content))
				n.serve(t, storageAddr, redirectAll("http://"+target.host))
				reached := n.serve(t, target.dial, content)

				// the provider had taken the redirect on by then, so the refusal is its own
				require.ErrorIs(t, provide(t, registryAddr, allowed), ErrAddressNotAllowed)
				assert.Empty(t, reached.seen())
				assert.False(t, n.wasDialed(target.dial))
			})

			t.Run("redirect after ones to a public name and a private address", func(t *testing.T) {
				n := newFakeNetwork(t)
				n.serve(t, registryAddr, redirectBlobs("http://cdn.test:9000", content))
				n.serve(t, "cdn.test:9000", redirectAll("http://"+storageAddr))
				n.serve(t, storageAddr, redirectAll("http://"+target.host))
				reached := n.serve(t, target.dial, content)

				require.ErrorIs(t, provide(t, registryAddr, allowed), ErrAddressNotAllowed)
				assert.Empty(t, reached.seen())
				assert.False(t, n.wasDialed(target.dial))
			})

			t.Run("realm", func(t *testing.T) {
				n := newFakeNetwork(t)
				n.serve(t, registryAddr, requireBearer("http://"+target.host+"/token", content))
				reached := n.serve(t, target.dial, tokenService(true))

				require.Error(t, provide(t, registryAddr, allowed))
				assert.Empty(t, reached.seen())
				assert.False(t, n.wasDialed(target.dial))
			})

			t.Run("redirect of a token request", func(t *testing.T) {
				n := newFakeNetwork(t)
				n.serve(t, registryAddr, requireBearer("http://"+tokensAddr+"/token", content))
				n.serve(t, tokensAddr, redirectAll("http://"+target.host))
				reached := n.serve(t, target.dial, tokenService(true))

				require.ErrorIs(t, provide(t, registryAddr, allowed), ErrAddressNotAllowed)
				assert.Empty(t, reached.seen())
				assert.False(t, n.wasDialed(target.dial))
			})
		})
	}

	t.Run("a redirect loop is bounded", func(t *testing.T) {
		n := newFakeNetwork(t)
		n.serve(t, registryAddr, redirectBlobs("http://"+storageAddr, content))
		storage := n.serve(t, storageAddr, redirectAll("http://"+storageAddr))

		err := provide(t, registryAddr, allowed)
		require.ErrorIs(t, err, ErrAddressNotAllowed)
		require.ErrorContains(t, err, "redirected more than 10 times")
		assert.Len(t, storage.seen(), maxPrivateRedirects)
	})

	t.Run("a token request redirect loop is bounded", func(t *testing.T) {
		n := newFakeNetwork(t)
		n.serve(t, registryAddr, requireBearer("http://"+tokensAddr+"/token", content))
		tokens := n.serve(t, tokensAddr, redirectAll("http://"+tokensAddr))

		err := provide(t, registryAddr, allowed)
		require.ErrorIs(t, err, ErrAddressNotAllowed)
		assert.Len(t, tokens.seen(), maxPrivateRedirects)
	})

	t.Run("https storage at a private address redirecting to http", func(t *testing.T) {
		n := newFakeNetwork(t)
		n.serveTLS(t, registryAddr, redirectBlobs("https://"+storageAddr, content))
		n.serveTLS(t, storageAddr, redirectAll("http://10.0.0.10:9000"))
		downgraded := n.serve(t, "10.0.0.10:9000", content)

		options := allowed
		options.InsecureSkipTLSVerify = true

		require.ErrorIs(t, provide(t, registryAddr, options), ErrAddressNotAllowed)
		assert.Empty(t, downgraded.seen())
		assert.False(t, n.wasDialed("10.0.0.10:9000"))
	})

	t.Run("RequireHTTPS keeps plain HTTP out", func(t *testing.T) {
		options := allowed
		options.InsecureSkipTLSVerify = true
		options.RequireHTTPS = true

		t.Run("redirect", func(t *testing.T) {
			n := newFakeNetwork(t)
			n.serveTLS(t, registryAddr, redirectBlobs("http://"+storageAddr, content))
			storage := n.serve(t, storageAddr, content)

			require.Error(t, provide(t, registryAddr, options))
			assert.Empty(t, storage.seen())
			assert.False(t, n.wasDialed(storageAddr))
		})

		t.Run("realm", func(t *testing.T) {
			n := newFakeNetwork(t)
			n.serveTLS(t, registryAddr, requireBearer("http://"+tokensAddr+"/token", content))
			tokens := n.serve(t, tokensAddr, tokenService(false))

			require.Error(t, provide(t, registryAddr, options))
			assert.Empty(t, tokens.seen())
			assert.False(t, n.wasDialed(tokensAddr))
		})

		t.Run("https all the way works", func(t *testing.T) {
			n := newFakeNetwork(t)
			n.serveTLS(t, registryAddr, requireBearer("https://"+tokensAddr+"/token", redirectBlobs("https://"+storageAddr, content)))
			n.serveTLS(t, tokensAddr, tokenService(false))
			n.serveTLS(t, storageAddr, content)

			require.NoError(t, provide(t, registryAddr, options))
		})
	})
}

func Test_AllowPrivateAddresses_credentials(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", t.TempDir())

	content := registryContent(t)

	const basic = "Basic dXNlcjpwYXNz" // user:pass

	only := func(t *testing.T, got []string, allowed ...string) {
		t.Helper()

		require.NotEmpty(t, got)
		for _, authorization := range got {
			assert.Contains(t, allowed, authorization)
		}
	}

	for _, way := range waysIn {
		if !way.reads {
			continue
		}

		t.Run(way.name, func(t *testing.T) {
			options := image.RegistryOptions{AllowPrivateAddresses: true, Credentials: userPass(registryAddr)}

			t.Run("basic credentials are not sent to the storage host", func(t *testing.T) {
				n := newFakeNetwork(t)
				reg := n.serve(t, registryAddr, requireBasic(redirectBlobs("http://"+storageAddr, content)))
				storage := n.serve(t, storageAddr, content)

				require.NoError(t, way.do(t, registryAddr, options))

				only(t, storage.authorizations(), "")
				assert.Contains(t, reg.authorizations(), basic)
			})

			t.Run("nor to a later hop on another port of the storage host", func(t *testing.T) {
				n := newFakeNetwork(t)
				n.serve(t, "registry.test:5050", requireBasic(redirectBlobs("http://"+storageAddr, content)))
				storage := n.serve(t, storageAddr, redirectAll("http://10.0.0.9:9001"))
				second := n.serve(t, "10.0.0.9:9001", content)

				byName := image.RegistryOptions{AllowPrivateAddresses: true, InsecureUseHTTP: true, Credentials: userPass("registry.test:5050")}
				require.NoError(t, way.do(t, "registry.test:5050", byName))

				only(t, storage.authorizations(), "")
				only(t, second.authorizations(), "")
			})

			t.Run("a token goes to the registry and the credentials to the realm", func(t *testing.T) {
				n := newFakeNetwork(t)
				reg := n.serve(t, registryAddr, requireBearer("http://"+tokensAddr+"/token", redirectBlobs("http://"+storageAddr, content)))
				tokens := n.serve(t, tokensAddr, tokenService(false))
				storage := n.serve(t, storageAddr, content)

				require.NoError(t, way.do(t, registryAddr, options))

				// the registry is never shown the password, with or without the token
				only(t, reg.authorizations(), "", "Bearer the-token")
				assert.Contains(t, reg.authorizations(), "Bearer the-token")
				only(t, tokens.authorizations(), basic)
				only(t, storage.authorizations(), "")

				for _, request := range tokens.seen() {
					assert.Equal(t, "the-service", request.query.Get("service"))
					assert.Equal(t, []string{"repository:my-image:pull"}, request.query["scope"])
				}
			})

			t.Run("the token is not sent to a host go-containerregistry follows a redirect to", func(t *testing.T) {
				n := newFakeNetwork(t)
				n.serve(t, registryAddr, requireBearer("http://"+tokensAddr+"/token", redirectBlobs("http://storage.test:9000", content)))
				n.serve(t, tokensAddr, tokenService(false))
				storage := n.serve(t, "storage.test:9000", content)

				require.NoError(t, way.do(t, registryAddr, options))

				only(t, storage.authorizations(), "")
			})

			t.Run("a redirected token request does not take the credentials along", func(t *testing.T) {
				n := newFakeNetwork(t)
				n.serve(t, registryAddr, requireBearer("http://"+tokensAddr+"/token", content))
				tokens := n.serve(t, tokensAddr, redirectAll("http://10.0.0.7:8081"))
				second := n.serve(t, "10.0.0.7:8081", tokenService(true))

				require.NoError(t, way.do(t, registryAddr, options))

				only(t, tokens.authorizations(), basic)
				only(t, second.authorizations(), "")
			})

			t.Run("credentials the token service rejects", func(t *testing.T) {
				n := newFakeNetwork(t)
				n.serve(t, registryAddr, requireBearer("http://"+tokensAddr+"/token", content))
				n.serve(t, tokensAddr, tokenService(false))

				wrong := options
				wrong.Credentials = []image.RegistryCredentials{{Authority: registryAddr, Username: "user", Password: "wrong"}}

				err := way.do(t, registryAddr, wrong)

				var transportErr *transport.Error
				require.ErrorAs(t, err, &transportErr)
				assert.Equal(t, http.StatusUnauthorized, transportErr.StatusCode)
				assert.NotContains(t, err.Error(), "wrong")
			})

			t.Run("the default keychain is asked unless it is disabled", func(t *testing.T) {
				useDockerConfigWithCredentials(t, registryAddr)

				build := func(t *testing.T) *site {
					n := newFakeNetwork(t)
					n.serve(t, registryAddr, requireBearer("http://"+tokensAddr+"/token", content))
					return n.serve(t, tokensAddr, tokenService(true))
				}

				tokens := build(t)
				require.NoError(t, way.do(t, registryAddr, image.RegistryOptions{AllowPrivateAddresses: true}))
				only(t, tokens.authorizations(), basic)

				tokens = build(t)
				require.NoError(t, way.do(t, registryAddr, image.RegistryOptions{AllowPrivateAddresses: true, DisableDefaultKeychain: true}))
				only(t, tokens.authorizations(), "")
			})
		})
	}

	t.Run("an identity token is exchanged by POST and only with the realm", func(t *testing.T) {
		// a token service that speaks OAuth, and one that only takes a GET
		oauth := func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.PostFormValue("grant_type") != "refresh_token" || r.PostFormValue("refresh_token") != "the-identity-token" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"access_token":"the-token"}`))
		}
		getOnly := func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			_, _ = w.Write([]byte(`{"token":"the-token"}`))
		}
		options := image.RegistryOptions{
			AllowPrivateAddresses: true,
			Keychain:              &staticKeychain{authenticator: authn.FromConfig(authn.AuthConfig{IdentityToken: "the-identity-token"})},
		}

		t.Run("OAuth", func(t *testing.T) {
			n := newFakeNetwork(t)
			reg := n.serve(t, registryAddr, requireBearer("http://"+tokensAddr+"/token", content))
			n.serve(t, tokensAddr, http.HandlerFunc(oauth))

			require.NoError(t, provide(t, registryAddr, options))
			only(t, reg.authorizations(), "", "Bearer the-token")
		})

		t.Run("falling back to GET", func(t *testing.T) {
			n := newFakeNetwork(t)
			n.serve(t, registryAddr, requireBearer("http://"+tokensAddr+"/token", content))
			tokens := n.serve(t, tokensAddr, http.HandlerFunc(getOnly))

			require.NoError(t, provide(t, registryAddr, options))
			only(t, tokens.authorizations(), "")
		})

		t.Run("a redirected POST is not followed", func(t *testing.T) {
			n := newFakeNetwork(t)
			n.serve(t, registryAddr, requireBearer("http://"+tokensAddr+"/token", content))
			n.serve(t, tokensAddr, redirectAll("http://10.0.0.7:8081"))
			second := n.serve(t, "10.0.0.7:8081", http.HandlerFunc(oauth))

			require.ErrorIs(t, provide(t, registryAddr, options), ErrAddressNotAllowed)
			assert.Empty(t, second.seen())
		})
	})

	t.Run("RegistryTransport reports credentials the token service rejects", func(t *testing.T) {
		n := newFakeNetwork(t)
		n.serve(t, registryAddr, requireBearer("http://"+tokensAddr+"/token", content))
		n.serve(t, tokensAddr, tokenService(false))

		err := pingRegistry(within(t, time.Minute), t, registryAddr, image.RegistryOptions{
			AllowPrivateAddresses: true,
			Credentials:           []image.RegistryCredentials{{Authority: registryAddr, Username: "user", Password: "wrong"}},
		})

		var transportErr *transport.Error
		require.ErrorAs(t, err, &transportErr)
		assert.Equal(t, http.StatusUnauthorized, transportErr.StatusCode)
	})
}

// droppingStorage serves blobs, cutting the first response to each short of its declared length.
func droppingStorage(content http.Handler) http.Handler {
	var mu sync.Mutex
	dropped := make(map[string]bool)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		first := !dropped[r.URL.Path]
		dropped[r.URL.Path] = true
		mu.Unlock()

		if !first || !isBlobPath(r.URL.Path) || r.Method != http.MethodGet {
			content.ServeHTTP(w, r)
			return
		}

		whole := httptest.NewRecorder()
		content.ServeHTTP(whole, r)
		body := whole.Body.Bytes()

		w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body[:len(body)/2])
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}

		panic(http.ErrAbortHandler)
	})
}

func Test_AllowPrivateAddresses_resumeAndRetry(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", t.TempDir())

	content := registryContent(t)

	t.Run("a blob dropped by storage at a private address is resumed there", func(t *testing.T) {
		n := newFakeNetwork(t)
		reg := n.serve(t, registryAddr, requireBearer("http://"+tokensAddr+"/token", redirectBlobs("http://"+storageAddr, content)))
		n.serve(t, tokensAddr, tokenService(false))
		storage := n.serve(t, storageAddr, droppingStorage(content))

		options := image.RegistryOptions{AllowPrivateAddresses: true, Credentials: userPass(registryAddr)}
		require.NoError(t, provide(t, registryAddr, options))

		var ranged int
		for _, request := range storage.seen() {
			assert.Empty(t, request.authorization)
			if request.byteRange != "" {
				ranged++
			}
		}
		assert.Positive(t, ranged, "no blob was resumed with a range request")

		// the resume went back to the registry for a fresh redirect, with the token and never the password
		var rangedAtRegistry int
		for _, request := range reg.seen() {
			assert.Contains(t, []string{"", "Bearer the-token"}, request.authorization)
			if request.byteRange != "" {
				rangedAtRegistry++
			}
		}
		assert.Equal(t, ranged, rangedAtRegistry)
	})

	t.Run("without the option the same pull is refused", func(t *testing.T) {
		n := newFakeNetwork(t)
		n.serve(t, registryAddr, redirectBlobs("http://"+storageAddr, content))
		storage := n.serve(t, storageAddr, droppingStorage(content))

		require.ErrorContains(t, provide(t, registryAddr, image.RegistryOptions{}), upstreamRedirectRefusal)
		assert.Empty(t, storage.seen())
	})

	t.Run("a request storage at a private address fails is retried from the registry", func(t *testing.T) {
		var mu sync.Mutex
		failed := make(map[string]bool)
		failing := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			first := !failed[r.URL.Path]
			failed[r.URL.Path] = true
			mu.Unlock()

			if first {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			content.ServeHTTP(w, r)
		})

		n := newFakeNetwork(t)
		reg := n.serve(t, registryAddr, redirectBlobs("http://"+storageAddr, content))
		storage := n.serve(t, storageAddr, failing)

		options := image.RegistryOptions{AllowPrivateAddresses: true, RetryAttempts: 2, RetryBackoff: time.Millisecond}
		require.NoError(t, provide(t, registryAddr, options))

		blobsAt := func(s *site) (count int) {
			for _, request := range s.seen() {
				if isBlobPath(request.path) {
					count++
				}
			}
			return count
		}
		// every attempt began at the registry, so a retry gets a redirect of its own
		assert.Equal(t, blobsAt(reg), blobsAt(storage))
		assert.Greater(t, blobsAt(storage), len(failed))
	})

	t.Run("a refusal is not retried", func(t *testing.T) {
		n := newFakeNetwork(t)
		n.serve(t, registryAddr, redirectBlobs("http://"+storageAddr, content))
		storage := n.serve(t, storageAddr, redirectAll("http://169.254.169.254"))

		options := image.RegistryOptions{AllowPrivateAddresses: true, RetryAttempts: 3, RetryBackoff: time.Millisecond}
		require.ErrorIs(t, provide(t, registryAddr, options), ErrAddressNotAllowed)
		assert.Len(t, storage.seen(), 1)
	})
}

// Test_AllowPrivateAddresses_notCovered pins the two shapes the option cannot reach, both refused
// by go-containerregistry on what a response says before any request is made for it.
func Test_AllowPrivateAddresses_notCovered(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", t.TempDir())

	for _, allow := range []bool{false, true} {
		registryOptions := image.RegistryOptions{AllowPrivateAddresses: allow}

		t.Run(fmt.Sprintf("allowed=%t", allow), func(t *testing.T) {
			t.Run("foreign layer URL at a private address", func(t *testing.T) {
				handler := registry.New()
				direct := httptest.NewServer(handler)
				t.Cleanup(direct.Close)

				// the layer is not pushed, as one that may not be distributed would not have been
				layer, err := random.Layer(1024, containerregistryV1Types.DockerForeignLayer)
				require.NoError(t, err)
				img, err := mutate.Append(mutate.MediaType(empty.Image, containerregistryV1Types.DockerManifestSchema2), mutate.Addendum{
					Layer:     layer,
					MediaType: containerregistryV1Types.DockerForeignLayer,
					URLs:      []string{"http://" + storageAddr + "/the-layer"},
				})
				require.NoError(t, err)
				pushed, err := name.ParseReference(strings.TrimPrefix(direct.URL, "http://")+"/my-image:the-tag", name.Insecure)
				require.NoError(t, err)
				require.NoError(t, remote.Write(pushed, img))

				n := newFakeNetwork(t)
				n.serve(t, registryAddr, handler)
				storage := n.serve(t, storageAddr, http.NotFoundHandler())

				ref, err := ParseRegistryReference(registryAddr+"/my-image:the-tag", registryOptions)
				require.NoError(t, err)
				options, err := RemoteOptions(within(t, time.Minute), ref, registryOptions, nil)
				require.NoError(t, err)
				got, err := remote.Image(ref, options...)
				require.NoError(t, err)
				layers, err := got.Layers()
				require.NoError(t, err)
				require.Len(t, layers, 1)

				require.ErrorContains(t, readLayer(layers[0]), "foreign layer URL host")
				assert.Empty(t, storage.seen())
			})

			t.Run("tag list continued on another host", func(t *testing.T) {
				n := newFakeNetwork(t)
				n.serve(t, registryAddr, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if strings.HasSuffix(r.URL.Path, "/tags/list") {
						w.Header().Set("Link", `<http://`+storageAddr+`/v2/my-image/tags/list?last=a>; rel="next"`)
						_, _ = w.Write([]byte(`{"name":"my-image","tags":["a"]}`))
						return
					}
					w.WriteHeader(http.StatusOK)
				}))
				other := n.serve(t, storageAddr, http.NotFoundHandler())

				repository, err := ParseRepository(registryAddr+"/my-image", registryOptions)
				require.NoError(t, err)
				ref, err := ParseRegistryReference(registryAddr+"/my-image:a", registryOptions)
				require.NoError(t, err)
				options, err := RemoteOptions(within(t, time.Minute), ref, registryOptions, nil)
				require.NoError(t, err)

				_, err = remote.List(repository, options...)
				require.ErrorContains(t, err, "pagination URL host does not match registry host")
				assert.Empty(t, other.seen())
			})
		})
	}
}

func Test_AllowPrivateAddresses_onlyReads(t *testing.T) {
	anonymous := func(context.Context) (authn.Authenticator, error) { return authn.Anonymous, nil }
	build := func() http.RoundTripper {
		return allowPrivateAddresses(getTransport(nil), registryAddr, image.RegistryOptions{AllowPrivateAddresses: true}, "stereoscope-test", anonymous)
	}

	do := func(t *testing.T, method, body string) *http.Response {
		t.Helper()

		var reader io.Reader
		if body != "" {
			reader = strings.NewReader(body)
		}
		req, err := http.NewRequestWithContext(within(t, time.Minute), method, "http://"+registryAddr+"/v2/my-image/blobs/uploads/", reader)
		require.NoError(t, err)

		resp, err := build().RoundTrip(req)
		require.NoError(t, err)
		t.Cleanup(func() { _ = resp.Body.Close() })

		return resp
	}

	t.Run("a redirect of a request that is not a read is handed up", func(t *testing.T) {
		n := newFakeNetwork(t)
		n.serve(t, registryAddr, redirectAll("http://"+storageAddr))
		storage := n.serve(t, storageAddr, http.NotFoundHandler())

		for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
			assert.Equal(t, http.StatusTemporaryRedirect, do(t, method, "").StatusCode)
		}
		assert.Empty(t, storage.seen())

		// where a read is followed
		assert.Equal(t, http.StatusNotFound, do(t, http.MethodGet, "").StatusCode)
		assert.Len(t, storage.seen(), 1)
	})

	t.Run("a followed redirect is answered as the request that was made", func(t *testing.T) {
		n := newFakeNetwork(t)
		n.serve(t, registryAddr, redirectAll("http://"+storageAddr))
		n.serve(t, storageAddr, http.NotFoundHandler())

		// the provider records the host a response names as where the registry is
		resp := do(t, http.MethodGet, "")
		assert.Equal(t, registryAddr, resp.Request.URL.Host)
	})

	t.Run("a challenge to a request with a body is handed up", func(t *testing.T) {
		n := newFakeNetwork(t)
		n.serve(t, registryAddr, requireBearer("http://"+tokensAddr+"/token", http.NotFoundHandler()))
		tokens := n.serve(t, tokensAddr, tokenService(true))

		assert.Equal(t, http.StatusUnauthorized, do(t, http.MethodPost, "a body").StatusCode)
		assert.Empty(t, tokens.seen())

		// where one to a request without a body is answered
		assert.Equal(t, http.StatusNotFound, do(t, http.MethodGet, "").StatusCode)
		assert.Len(t, tokens.seen(), 1)
	})
}
