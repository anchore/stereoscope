package oci

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	containerregistryV1Types "github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anchore/stereoscope/pkg/file"
	"github.com/anchore/stereoscope/pkg/image"
)

func Test_RegistryProvider_preservesTransportErrors(t *testing.T) {
	// a caller has to tell a rejected credential from a missing image without reading the message,
	// which only works while go-containerregistry's *transport.Error stays reachable in the chain
	upstream := makeRegistry(t)
	pushRandomRegistryImage(t, upstream, "my-image", "the-tag")
	guarded, _ := truncatingProxy(t, upstream, 0)

	// the unknown manifest case names no credentials, so without this it is answered by whatever
	// docker config and credential helper the machine running the test has
	t.Setenv("DOCKER_CONFIG", t.TempDir())

	tests := []struct {
		name       string
		imageStr   string
		options    image.RegistryOptions
		wantStatus int
		wantCode   transport.ErrorCode
	}{
		{
			// the proxy answers 401 without a body, so there is no code to read
			name:     "rejected credentials",
			imageStr: fmt.Sprintf("%s/my-image:the-tag", guarded),
			options: image.RegistryOptions{
				Credentials: []image.RegistryCredentials{{Authority: guarded, Username: "user", Password: "wrong"}},
			},
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "unknown manifest",
			imageStr:   fmt.Sprintf("%s/my-image:no-such-tag", upstream),
			wantStatus: http.StatusNotFound,
			wantCode:   transport.ManifestUnknownErrorCode,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			generator := file.TempDirGenerator{}
			t.Cleanup(func() { _ = generator.Cleanup() })

			img, err := NewRegistryProvider(&generator, tt.options, tt.imageStr, nil).Provide(context.Background())
			require.Error(t, err)
			assert.Nil(t, img)

			var transportErr *transport.Error
			require.ErrorAs(t, err, &transportErr)
			assert.Equal(t, tt.wantStatus, transportErr.StatusCode)
			if tt.wantCode != "" {
				require.Len(t, transportErr.Errors, 1)
				assert.Equal(t, tt.wantCode, transportErr.Errors[0].Code)
			}
		})
	}
}

func Test_RegistryProvider_preservesErrorsFromEveryStep(t *testing.T) {
	// one case for each place Provide hands back an error from below it, other than the manifest
	// request covered above
	t.Setenv("DOCKER_CONFIG", t.TempDir())

	provide := func(t *testing.T, imageStr string) error {
		t.Helper()

		generator := file.TempDirGenerator{}
		t.Cleanup(func() { _ = generator.Cleanup() })

		img, err := NewRegistryProvider(&generator, image.RegistryOptions{}, imageStr, nil).Provide(context.Background())
		require.Error(t, err)
		assert.Nil(t, img)

		return err
	}

	t.Run("a reference that does not parse", func(t *testing.T) {
		err := provide(t, "not a reference")

		var badName *name.ErrBadName
		require.ErrorAs(t, err, &badName)
	})

	t.Run("a manifest that is not an image", func(t *testing.T) {
		// schema 1 is the one manifest go-containerregistry fetches and then refuses to turn into an image
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v2/" {
				w.WriteHeader(http.StatusOK)
				return
			}
			w.Header().Set("Content-Type", string(containerregistryV1Types.DockerManifestSchema1))
			_, _ = w.Write([]byte(`{"schemaVersion":1}`))
		}))
		t.Cleanup(srv.Close)

		err := provide(t, strings.TrimPrefix(srv.URL, "http://")+"/my-image:the-tag")

		require.ErrorIs(t, err, remote.ErrSchema1)
		require.ErrorContains(t, err, "failed to get image from registry")
	})

	t.Run("a config blob the registry does not have", func(t *testing.T) {
		upstream := makeRegistry(t)
		pushRandomRegistryImage(t, upstream, "my-image", "the-tag")

		ref, err := name.ParseReference(upstream + "/my-image:the-tag")
		require.NoError(t, err)
		pushed, err := remote.Image(ref)
		require.NoError(t, err)
		config, err := pushed.ConfigName()
		require.NoError(t, err)

		upstreamURL, err := url.Parse("http://" + upstream)
		require.NoError(t, err)
		forward := httputil.NewSingleHostReverseProxy(upstreamURL)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/blobs/"+config.String()) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"errors":[{"code":"BLOB_UNKNOWN","message":"blob unknown to registry"}]}`))
				return
			}
			forward.ServeHTTP(w, r)
		}))
		t.Cleanup(srv.Close)

		err = provide(t, strings.TrimPrefix(srv.URL, "http://")+"/my-image:the-tag")

		var transportErr *transport.Error
		require.ErrorAs(t, err, &transportErr)
		assert.Equal(t, http.StatusNotFound, transportErr.StatusCode)
		require.ErrorContains(t, err, "failed to get image config from registry")
	})
}
