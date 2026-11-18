package oci

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
