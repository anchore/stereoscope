package oci

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anchore/stereoscope/pkg/image"
)

func Test_ParseRegistry(t *testing.T) {
	tests := []struct {
		name       string
		options    image.RegistryOptions
		wantScheme string
	}{
		{name: "https by default", wantScheme: "https"},
		{name: "http when InsecureUseHTTP is set", options: image.RegistryOptions{InsecureUseHTTP: true}, wantScheme: "http"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			registry, err := ParseRegistry("registry.example.com:5000", tt.options)
			require.NoError(t, err)
			assert.Equal(t, "registry.example.com:5000", registry.Name())
			assert.Equal(t, tt.wantScheme, registry.Scheme())

			repository, err := ParseRepository("registry.example.com:5000/team/app", tt.options)
			require.NoError(t, err)
			assert.Equal(t, "registry.example.com:5000/team/app", repository.Name())
			assert.Equal(t, tt.wantScheme, repository.Scheme())
		})
	}

	_, err := ParseRegistry("not a registry", image.RegistryOptions{})
	require.Error(t, err)
	_, err = ParseRepository("Not/A/Repository", image.RegistryOptions{})
	require.Error(t, err)
}

// registryRequest is what a test registry saw of one request.
type registryRequest struct {
	path          string
	authorization string
	userAgent     string
}

// authRegistry is a registry with nothing in it that accepts one set of credentials (user / pass),
// either as basic auth or in exchange for a bearer token, and records the requests it is sent.
type authRegistry struct {
	*httptest.Server
	bearer bool

	mu       sync.Mutex
	requests []registryRequest
}

func newAuthRegistry(t *testing.T, bearer bool, start func(http.Handler) *httptest.Server) *authRegistry {
	t.Helper()

	r := &authRegistry{bearer: bearer}
	r.Server = start(r)
	t.Cleanup(r.Close)

	return r
}

func (r *authRegistry) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	r.requests = append(r.requests, registryRequest{
		path:          req.URL.Path,
		authorization: req.Header.Get("Authorization"),
		userAgent:     req.Header.Get("User-Agent"),
	})
	r.mu.Unlock()

	user, pass, _ := req.BasicAuth()
	accepted := user == "user" && pass == "pass"

	refuse := func(challenge string) {
		w.Header().Set("WWW-Authenticate", challenge)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"errors":[{"code":"UNAUTHORIZED","message":"authentication required"}]}`))
	}

	switch {
	case !r.bearer && !accepted:
		refuse(`Basic realm="test"`)
	case !r.bearer:
		w.WriteHeader(http.StatusOK)
	case req.URL.Path == "/token" && accepted:
		_, _ = w.Write([]byte(`{"token":"the-token"}`))
	case req.URL.Path == "/token":
		refuse(`Basic realm="token"`)
	case req.Header.Get("Authorization") == "Bearer the-token":
		w.WriteHeader(http.StatusOK)
	default:
		refuse(fmt.Sprintf(`Bearer realm="%s/token",service="test"`, r.URL))
	}
}

func (r *authRegistry) host() string {
	_, host, _ := strings.Cut(r.URL, "://")
	return host
}

func (r *authRegistry) seen() []registryRequest {
	r.mu.Lock()
	defer r.mu.Unlock()

	return append([]registryRequest(nil), r.requests...)
}

// pingRegistry does what a caller of RegistryTransport is expected to: it builds the transport,
// hands it to go-containerregistry to authenticate, and asks the registry for its API root.
func pingRegistry(ctx context.Context, t *testing.T, registryHost string, registryOptions image.RegistryOptions) error {
	t.Helper()

	registry, err := ParseRegistry(registryHost, registryOptions)
	require.NoError(t, err)

	roundTripper, authenticator, err := RegistryTransport(ctx, registry, registryOptions)
	if err != nil {
		return err
	}

	authenticated, err := transport.NewWithContext(ctx, registry, authenticator, roundTripper, []string{registry.Scope(transport.PullScope)})
	if err != nil {
		return err
	}

	// the scheme is put right by the transport go-containerregistry returned
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+registryHost+"/v2/", nil)
	require.NoError(t, err)

	resp, err := (&http.Client{Transport: authenticated}).Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	return transport.CheckError(resp, http.StatusOK)
}

func Test_RegistryTransport(t *testing.T) {
	// nothing here may be answered by credentials on the machine running the test
	t.Setenv("DOCKER_CONFIG", t.TempDir())

	for _, scheme := range []string{"basic", "bearer"} {
		t.Run(scheme, func(t *testing.T) {
			registry := newAuthRegistry(t, scheme == "bearer", httptest.NewServer)
			credentials := func(password string) image.RegistryOptions {
				return image.RegistryOptions{
					Credentials: []image.RegistryCredentials{
						{Authority: "registry.example.com", Username: "someone", Password: "else"},
						{Authority: registry.host(), Username: "user", Password: password},
					},
				}
			}

			t.Run("the right credentials are accepted", func(t *testing.T) {
				require.NoError(t, pingRegistry(context.Background(), t, registry.host(), credentials("pass")))
			})

			t.Run("the wrong credentials are a typed 401", func(t *testing.T) {
				err := pingRegistry(context.Background(), t, registry.host(), credentials("wrong"))

				var transportErr *transport.Error
				require.ErrorAs(t, err, &transportErr)
				assert.Equal(t, http.StatusUnauthorized, transportErr.StatusCode)
			})

			t.Run("no credentials are a typed 401", func(t *testing.T) {
				err := pingRegistry(context.Background(), t, registry.host(), image.RegistryOptions{})

				var transportErr *transport.Error
				require.ErrorAs(t, err, &transportErr)
				assert.Equal(t, http.StatusUnauthorized, transportErr.StatusCode)
			})

			t.Run("an explicit keychain is resolved for the registry", func(t *testing.T) {
				keychain := &staticKeychain{authenticator: authn.FromConfig(authn.AuthConfig{Username: "user", Password: "pass"})}

				require.NoError(t, pingRegistry(context.Background(), t, registry.host(), image.RegistryOptions{Keychain: keychain}))
				assert.Equal(t, []string{registry.host()}, keychain.asked)
			})

			t.Run("the default keychain is resolved for the registry", func(t *testing.T) {
				useDockerConfigWithCredentials(t, registry.host())

				require.NoError(t, pingRegistry(context.Background(), t, registry.host(), image.RegistryOptions{}))
			})

			t.Run("the default keychain is not consulted when disabled", func(t *testing.T) {
				useDockerConfigWithCredentials(t, registry.host())
				before := len(registry.seen())

				err := pingRegistry(context.Background(), t, registry.host(), image.RegistryOptions{DisableDefaultKeychain: true})

				var transportErr *transport.Error
				require.ErrorAs(t, err, &transportErr)
				assert.Equal(t, http.StatusUnauthorized, transportErr.StatusCode)
				for _, request := range registry.seen()[before:] {
					assert.Empty(t, request.authorization, "credentials from the docker config reached %s", request.path)
				}
			})

			t.Run("an explicit keychain is still consulted when disabled", func(t *testing.T) {
				keychain := &staticKeychain{authenticator: authn.FromConfig(authn.AuthConfig{Username: "user", Password: "pass"})}

				require.NoError(t, pingRegistry(context.Background(), t, registry.host(), image.RegistryOptions{
					DisableDefaultKeychain: true,
					Keychain:               keychain,
				}))
			})

			t.Run("the user agent is the provider's", func(t *testing.T) {
				require.NoError(t, pingRegistry(context.Background(), t, registry.host(), credentials("pass")))

				for _, request := range registry.seen() {
					assert.True(t, strings.HasPrefix(request.userAgent, os.Args[0]+" "), "unexpected user agent %q", request.userAgent)
				}
			})
		})
	}

	t.Run("with the default keychain disabled and nothing else, the authenticator is anonymous", func(t *testing.T) {
		registry, err := ParseRegistry("registry.example.com", image.RegistryOptions{})
		require.NoError(t, err)

		_, authenticator, err := RegistryTransport(context.Background(), registry, image.RegistryOptions{DisableDefaultKeychain: true})
		require.NoError(t, err)
		assert.Equal(t, authn.Anonymous, authenticator)
	})

	t.Run("a keychain that fails is an error naming the registry", func(t *testing.T) {
		registry, err := ParseRegistry("registry.example.com", image.RegistryOptions{})
		require.NoError(t, err)

		_, _, err = RegistryTransport(context.Background(), registry, image.RegistryOptions{Keychain: &staticKeychain{err: assert.AnError}})

		require.ErrorIs(t, err, assert.AnError)
		require.ErrorContains(t, err, `unable to resolve credentials for registry "registry.example.com"`)
	})
}

func Test_HasCredentials(t *testing.T) {
	const registryHost = "registry.example.com"
	valid := authn.FromConfig(authn.AuthConfig{Username: "user", Password: "pass"})

	tests := []struct {
		name    string
		options image.RegistryOptions
		// dockerConfig gives the default keychain an entry for the registry to find
		dockerConfig bool
		want         bool
	}{
		{
			name:    "an explicit entry for the registry",
			options: image.RegistryOptions{Credentials: []image.RegistryCredentials{{Authority: registryHost, Username: "user", Password: "pass"}}},
			want:    true,
		},
		{
			name:    "an explicit entry holding a token",
			options: image.RegistryOptions{Credentials: []image.RegistryCredentials{{Authority: registryHost, Token: "token"}}},
			want:    true,
		},
		{
			name:    "an explicit entry for another registry, and nothing else",
			options: image.RegistryOptions{Credentials: []image.RegistryCredentials{{Authority: "other.example.com", Username: "user", Password: "pass"}}},
		},
		{
			name:    "an entry that yields no authenticator, and nothing else",
			options: image.RegistryOptions{Credentials: []image.RegistryCredentials{{Authority: registryHost, Username: "user"}}},
		},
		{
			name:    "an explicit keychain with an entry",
			options: image.RegistryOptions{Keychain: &staticKeychain{authenticator: valid}},
			want:    true,
		},
		{
			name:    "an explicit keychain answering anonymous",
			options: image.RegistryOptions{Keychain: &staticKeychain{authenticator: authn.Anonymous}},
		},
		{
			name:    "an explicit keychain answering with an authenticator of its own that holds nothing",
			options: image.RegistryOptions{Keychain: &staticKeychain{authenticator: authn.FromConfig(authn.AuthConfig{})}},
		},
		{
			name:    "an explicit keychain answering with a username and no password",
			options: image.RegistryOptions{Keychain: &staticKeychain{authenticator: authn.FromConfig(authn.AuthConfig{Username: "user"})}},
		},
		{
			name:         "the default keychain finding an entry",
			dockerConfig: true,
			want:         true,
		},
		{
			name: "the default keychain finding nothing",
		},
		{
			name:         "the default keychain disabled, with an entry it would have found",
			options:      image.RegistryOptions{DisableDefaultKeychain: true},
			dockerConfig: true,
		},
		{
			name: "the default keychain disabled, beside an entry that yields no authenticator",
			options: image.RegistryOptions{
				DisableDefaultKeychain: true,
				Credentials:            []image.RegistryCredentials{{Authority: registryHost, Username: "user"}},
			},
			dockerConfig: true,
		},
		{
			name:    "the default keychain disabled, with an explicit keychain that has an entry",
			options: image.RegistryOptions{DisableDefaultKeychain: true, Keychain: &staticKeychain{authenticator: valid}},
			want:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("DOCKER_CONFIG", t.TempDir())
			if tt.dockerConfig {
				useDockerConfigWithCredentials(t, registryHost)
			}

			registry, err := ParseRegistry(registryHost, tt.options)
			require.NoError(t, err)
			_, authenticator, err := RegistryTransport(context.Background(), registry, tt.options)
			require.NoError(t, err)

			got, err := HasCredentials(context.Background(), authenticator)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}

	t.Run("an authenticator that fails", func(t *testing.T) {
		_, err := HasCredentials(context.Background(), failingAuthenticator{})
		require.ErrorIs(t, err, assert.AnError)
	})
}

type failingAuthenticator struct{}

func (failingAuthenticator) Authorization() (*authn.AuthConfig, error) {
	return nil, assert.AnError
}

// staticKeychain answers every registry with the same authenticator, or the same error, and records
// what it was asked about.
type staticKeychain struct {
	authenticator authn.Authenticator
	err           error
	asked         []string
}

func (k *staticKeychain) Resolve(resource authn.Resource) (authn.Authenticator, error) {
	k.asked = append(k.asked, resource.String())

	return k.authenticator, k.err
}

// useDockerConfigWithCredentials points the default keychain at a docker config holding working
// credentials (user / pass) for the registry, so a test can tell whether that file was consulted.
func useDockerConfigWithCredentials(t *testing.T, registryHost string) {
	t.Helper()

	dockerConfig := t.TempDir()
	auth := base64.StdEncoding.EncodeToString([]byte("user:pass"))
	require.NoError(t, os.WriteFile(
		filepath.Join(dockerConfig, "config.json"),
		[]byte(fmt.Sprintf(`{"auths":{%q:{"auth":%q}}}`, registryHost, auth)),
		0o600,
	))
	t.Setenv("DOCKER_CONFIG", dockerConfig)
}
