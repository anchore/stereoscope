package oci

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anchore/stereoscope/pkg/file"
	"github.com/anchore/stereoscope/pkg/image"
)

func Test_ParseRegistryReference(t *testing.T) {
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
			ref, err := ParseRegistryReference("registry.example.com/repo/img:1.0", tt.options)
			require.NoError(t, err)
			assert.Equal(t, "registry.example.com/repo/img:1.0", ref.Name())
			assert.Equal(t, tt.wantScheme, ref.Context().Scheme())
		})
	}

	_, err := ParseRegistryReference("not a reference", image.RegistryOptions{})
	require.Error(t, err)
}

func Test_RemoteOptions(t *testing.T) {
	// the options have to work for calls the provider itself never makes, with the credentials the
	// provider would have picked for that registry. the proxy asks for basic auth and drops each blob
	// once, so a read only completes through the resumable transport
	upstream := makeRegistry(t)
	pushRandomRegistryImage(t, upstream, "my-image", "the-tag")
	guarded, truncations := truncatingProxy(t, upstream, 1)

	// nothing here may be answered by credentials on the machine running the test
	t.Setenv("DOCKER_CONFIG", t.TempDir())

	imageStr := fmt.Sprintf("%s/my-image:the-tag", guarded)
	registryOptions := image.RegistryOptions{
		Credentials: []image.RegistryCredentials{
			{Authority: "registry.example.com", Username: "someone", Password: "else"},
			{Authority: guarded, Username: "user", Password: "pass"},
		},
	}

	t.Run("with matching credentials", func(t *testing.T) {
		ref, err := ParseRegistryReference(imageStr, registryOptions)
		require.NoError(t, err)

		options, err := RemoteOptions(context.Background(), ref, registryOptions, nil)
		require.NoError(t, err)

		descriptor, err := remote.Head(ref, options...)
		require.NoError(t, err)
		assert.NotEmpty(t, descriptor.Digest.String())

		tags, err := remote.List(ref.Context(), options...)
		require.NoError(t, err)
		assert.Equal(t, []string{"the-tag"}, tags)

		img, err := remote.Image(ref, options...)
		require.NoError(t, err)
		layers, err := img.Layers()
		require.NoError(t, err)
		require.NotEmpty(t, layers)
		blob, err := layers[0].Compressed()
		require.NoError(t, err)
		_, err = io.Copy(io.Discard, blob)
		require.NoError(t, err, "a blob dropped mid-stream must be resumed by the transport the options carry")
		require.NoError(t, blob.Close())
		assert.Positive(t, truncations(), "the proxy never dropped a blob, so no resume was exercised")
	})

	t.Run("without credentials", func(t *testing.T) {
		registryOptions := image.RegistryOptions{}

		ref, err := ParseRegistryReference(imageStr, registryOptions)
		require.NoError(t, err)

		options, err := RemoteOptions(context.Background(), ref, registryOptions, nil)
		require.NoError(t, err)

		_, err = remote.List(ref.Context(), options...)
		var transportErr *transport.Error
		require.ErrorAs(t, err, &transportErr)
		assert.Equal(t, http.StatusUnauthorized, transportErr.StatusCode)
	})

	t.Run("the context governs the calls", func(t *testing.T) {
		ref, err := ParseRegistryReference(imageStr, registryOptions)
		require.NoError(t, err)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		options, err := RemoteOptions(ctx, ref, registryOptions, nil)
		require.NoError(t, err)

		_, err = remote.Head(ref, options...)
		require.ErrorIs(t, err, context.Canceled)
	})

	t.Run("the platform selects from an image index", func(t *testing.T) {
		// neither platform is go-containerregistry's default (linux/amd64), so only the one asked
		// for can be what comes back
		var index v1.ImageIndex = empty.Index
		digests := make(map[string]v1.Hash)
		for _, arch := range []string{"s390x", "ppc64le"} {
			img, err := random.Image(256, 1)
			require.NoError(t, err)
			digests[arch], err = img.Digest()
			require.NoError(t, err)
			index = mutate.AppendManifests(index, mutate.IndexAddendum{
				Add:        img,
				Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: arch}},
			})
		}
		indexRef, err := name.ParseReference(upstream + "/my-index:the-tag")
		require.NoError(t, err)
		require.NoError(t, remote.WriteIndex(indexRef, index))

		ref, err := ParseRegistryReference(fmt.Sprintf("%s/my-index:the-tag", guarded), registryOptions)
		require.NoError(t, err)

		options, err := RemoteOptions(context.Background(), ref, registryOptions, &image.Platform{OS: "linux", Architecture: "s390x"})
		require.NoError(t, err)

		img, err := remote.Image(ref, options...)
		require.NoError(t, err)
		digest, err := img.Digest()
		require.NoError(t, err)
		assert.Equal(t, digests["s390x"], digest)
	})
}

func Test_RegistryProvider_DisableDefaultKeychain(t *testing.T) {
	// the docker config the default keychain would find holds working credentials for the registry,
	// so the pull succeeding or not shows whether that file was consulted
	upstream := makeRegistry(t)
	pushRandomRegistryImage(t, upstream, "my-image", "the-tag")
	guarded, _ := truncatingProxy(t, upstream, 0)
	useDockerConfigWithCredentials(t, guarded)

	imageStr := fmt.Sprintf("%s/my-image:the-tag", guarded)
	provide := func(t *testing.T, registryOptions image.RegistryOptions) (*image.Image, error) {
		t.Helper()

		generator := file.TempDirGenerator{}
		t.Cleanup(func() { _ = generator.Cleanup() })

		return NewRegistryProvider(&generator, registryOptions, imageStr, nil).Provide(context.Background())
	}

	t.Run("the default keychain is used by default", func(t *testing.T) {
		img, err := provide(t, image.RegistryOptions{})
		require.NoError(t, err)
		require.NotNil(t, img)
		require.NoError(t, img.Cleanup())
	})

	t.Run("the default keychain is not used when disabled", func(t *testing.T) {
		img, err := provide(t, image.RegistryOptions{DisableDefaultKeychain: true})
		assert.Nil(t, img)

		var transportErr *transport.Error
		require.ErrorAs(t, err, &transportErr)
		assert.Equal(t, http.StatusUnauthorized, transportErr.StatusCode)
	})

	t.Run("credentials that do not match the registry do not bring the default keychain back", func(t *testing.T) {
		img, err := provide(t, image.RegistryOptions{
			DisableDefaultKeychain: true,
			Credentials: []image.RegistryCredentials{
				{Authority: "registry.example.com", Username: "someone", Password: "else"},
			},
		})
		assert.Nil(t, img)

		var transportErr *transport.Error
		require.ErrorAs(t, err, &transportErr)
		assert.Equal(t, http.StatusUnauthorized, transportErr.StatusCode)
	})

	t.Run("an entry that yields no authenticator is skipped, leaving the call anonymous", func(t *testing.T) {
		img, err := provide(t, image.RegistryOptions{
			DisableDefaultKeychain: true,
			Credentials:            []image.RegistryCredentials{{Authority: guarded, Username: "user"}},
		})
		assert.Nil(t, img)

		var transportErr *transport.Error
		require.ErrorAs(t, err, &transportErr)
		assert.Equal(t, http.StatusUnauthorized, transportErr.StatusCode)
	})

	t.Run("an explicit keychain is still consulted when disabled", func(t *testing.T) {
		img, err := provide(t, image.RegistryOptions{
			DisableDefaultKeychain: true,
			Keychain:               &staticKeychain{authenticator: authn.FromConfig(authn.AuthConfig{Username: "user", Password: "pass"})},
		})
		require.NoError(t, err)
		require.NotNil(t, img)
		require.NoError(t, img.Cleanup())
	})

	t.Run("supplied credentials still work when disabled", func(t *testing.T) {
		img, err := provide(t, image.RegistryOptions{
			DisableDefaultKeychain: true,
			Credentials:            []image.RegistryCredentials{{Authority: guarded, Username: "user", Password: "pass"}},
		})
		require.NoError(t, err)
		require.NotNil(t, img)
		require.NoError(t, img.Cleanup())
	})
}

func Test_RegistryProvider_DisableDefaultKeychain_resumedBlob(t *testing.T) {
	// a blob dropped mid-stream is reissued through a client of its own, which resolves credentials
	// separately from the pull and so has to be told about the option separately too. the registry
	// here never asks for credentials, so any that show up were volunteered from the docker config
	upstream := makeRegistry(t)
	pushRandomRegistryImage(t, upstream, "my-image", "the-tag")

	tests := []struct {
		name            string
		options         image.RegistryOptions
		wantCredentials bool
	}{
		{
			// the control, showing the docker config is found and its credentials do reach the proxy
			name:            "the default keychain is used by default",
			wantCredentials: true,
		},
		{
			name:    "nothing is presented when disabled",
			options: image.RegistryOptions{DisableDefaultKeychain: true},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dropping, truncations := truncatingProxy(t, upstream, 1)
			open, presented := credentialRecordingProxy(t, dropping)
			useDockerConfigWithCredentials(t, open)

			generator := file.TempDirGenerator{}
			t.Cleanup(func() { _ = generator.Cleanup() })

			img, err := NewRegistryProvider(&generator, tt.options, open+"/my-image:the-tag", nil).Provide(context.Background())
			require.NoError(t, err)
			require.NoError(t, img.Cleanup())

			// two layers and a config, each dropped once, or nothing was resumed at all
			require.Equal(t, 3, truncations())

			var resumed []string
			for _, request := range presented() {
				if strings.Contains(request, "Range=bytes") {
					resumed = append(resumed, request)
				}
			}
			if tt.wantCredentials {
				assert.Len(t, resumed, 3, "every resumed request should have carried the docker config credentials")
				return
			}
			assert.Empty(t, presented(), "credentials from the docker config reached the registry")
		})
	}
}

// credentialRecordingProxy stands an open registry in front of one made by truncatingProxy: it asks
// for no credentials, records every request that arrives with some anyway, and supplies the ones
// the proxy behind it wants. it returns its host and the requests recorded so far.
func credentialRecordingProxy(t *testing.T, guarded string) (string, func() []string) {
	t.Helper()

	var mu sync.Mutex
	var presented []string

	forward := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.Out.URL.Scheme = "http"
			r.Out.URL.Host = guarded
			r.Out.Host = guarded
			r.Out.SetBasicAuth("user", "pass")
		},
		// what arrived of a blob has to be passed on before the proxy behind drops it, or the pull
		// sees a request that failed outright rather than a body cut short
		FlushInterval: -1,
		// the drop is an error here, and an expected one
		ErrorLog: log.New(io.Discard, "", 0),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			mu.Lock()
			presented = append(presented, fmt.Sprintf("%s %s Range=%s", r.Method, r.URL.Path, r.Header.Get("Range")))
			mu.Unlock()
		}
		forward.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	return strings.TrimPrefix(srv.URL, "http://"), func() []string {
		mu.Lock()
		defer mu.Unlock()

		return append([]string(nil), presented...)
	}
}
