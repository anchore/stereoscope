package docker

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"testing"

	configTypes "github.com/docker/cli/cli/config/types"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/moby/moby/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anchore/stereoscope/pkg/file"
	"github.com/anchore/stereoscope/pkg/image"
)

func TestEncodeCredentials(t *testing.T) {
	// regression test for https://github.com/anchore/grype/issues/254
	// the JSON encoded credentials should NOT escape characters

	user, pass := "dockerusertest", "WL[cC-<sN#K(zk~NVspmw.PL)3K?v"
	// encoded string: expected := base64encode(`{"password":"WL[cC-<sN#K(zk~NVspmw.PL)3K?v","username":"dockerusertest"}\n`)
	// where the problem character is the "<" within the password, which should NOT be encoded to \u003c

	cfg := configTypes.AuthConfig{
		Username: user,
		Password: pass,
	}

	actual, err := encodeCredentials(cfg)
	if err != nil {
		t.Fatalf("unable to encode credentials: %+v", err)
	}
	actualCfgBytes, err := base64.URLEncoding.DecodeString(actual)
	require.NoError(t, err)

	var actualCfg configTypes.AuthConfig
	require.NoError(t, json.Unmarshal(actualCfgBytes, &actualCfg))
	assert.Equal(t, user, actualCfg.Username)
	assert.Equal(t, pass, actualCfg.Password)
}

func Test_authURL(t *testing.T) {
	tests := []struct {
		imageStr   string
		workaround bool
		want       string
		wantErr    require.ErrorAssertionFunc
	}{
		{
			imageStr:   "alpine:latest",
			workaround: true,
			want:       "index.docker.io/v1/",
		},
		{
			imageStr:   "alpine:latest",
			workaround: false,
			want:       "index.docker.io",
		},
		{
			imageStr:   "myhost.io/alpine:latest",
			workaround: true,
			want:       "myhost.io",
		},
		{
			imageStr:   "someone/something:latest",
			workaround: true,
			want:       "index.docker.io/v1/",
		},
		{
			imageStr:   "somewhere.io/someone/something:latest",
			workaround: true,
			want:       "somewhere.io",
		},
		{
			imageStr:   "host.io:5000/image:latest",
			workaround: true,
			want:       "host.io:5000",
		},
	}
	for _, tt := range tests {
		t.Run(tt.imageStr, func(t *testing.T) {
			if tt.wantErr == nil {
				tt.wantErr = require.NoError
			}
			got, err := authURL(tt.imageStr, tt.workaround)
			tt.wantErr(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

type mockEmitter struct {
	calledEvents []*pullEvent
}

func (m *mockEmitter) onEvent(event *pullEvent) {
	m.calledEvents = append(m.calledEvents, event)
}

func TestHandlePullEventWithMockEmitter(t *testing.T) {
	tests := []struct {
		name          string
		event         *pullEvent
		expectOnEvent bool
		assertFunc    require.ErrorAssertionFunc
	}{
		{
			name: "error in event",
			event: &pullEvent{
				Error: "fetch failed",
			},
			expectOnEvent: false,
			assertFunc: func(t require.TestingT, err error, args ...any) {
				require.Error(t, err)
				var pErr *image.ErrPlatformMismatch
				require.NotErrorAs(t, err, &pErr)
			},
		},
		{
			name: "platform error in event",
			event: &pullEvent{
				Error: "image with reference anchore/test_images:golang was found but its platform (linux/amd64) does not match the specified platform (linux/arm64)",
			},
			expectOnEvent: false,
			assertFunc: func(t require.TestingT, err error, args ...any) {
				require.Error(t, err)
				var pErr *image.ErrPlatformMismatch
				require.ErrorAs(t, err, &pErr)
			},
		},
		{
			name: "digest event",
			event: &pullEvent{
				Status: "Digest: abc123",
			},
			expectOnEvent: false,
			assertFunc:    require.NoError,
		},
		{
			name: "status event",
			event: &pullEvent{
				Status: "Status: Downloaded",
			},
			expectOnEvent: false,
			assertFunc:    require.NoError,
		},
		{
			name: "non-terminal event",
			event: &pullEvent{
				Status: "Downloading layer",
			},
			expectOnEvent: true,
			assertFunc:    require.NoError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := &mockEmitter{}
			err := handlePullEvent(mock, tt.event)
			tt.assertFunc(t, err)

			if tt.expectOnEvent {
				require.Len(t, mock.calledEvents, 1)
				require.Equal(t, tt.event, mock.calledEvents[0])
			} else {
				require.Empty(t, mock.calledEvents)
			}
		})
	}
}

// fakeDaemon stands in for the parts of the Docker API that Provide uses.
type fakeDaemon struct {
	client.APIClient
	inspect client.ImageInspectResult
	saved   []byte
}

func (f fakeDaemon) Ping(context.Context, client.PingOptions) (client.PingResult, error) {
	return client.PingResult{APIVersion: "1.50"}, nil
}

func (f fakeDaemon) ImageInspect(context.Context, string, ...client.ImageInspectOption) (client.ImageInspectResult, error) {
	return f.inspect, nil
}

func (f fakeDaemon) ImageSave(context.Context, []string, ...client.ImageSaveOption) (client.ImageSaveResult, error) {
	return io.NopCloser(bytes.NewReader(f.saved)), nil
}

func (f fakeDaemon) Close() error { return nil }

func TestDaemonImageProvider_Provide_architecture(t *testing.T) {
	tests := []struct {
		name           string
		architecture   string
		configVariant  string
		inspectVariant string
	}{
		{
			name:           "inspect reports the variant",
			architecture:   "arm",
			configVariant:  "v7",
			inspectVariant: "v7",
		},
		{
			name:          "inspect does not report the variant, as with podman",
			architecture:  "arm",
			configVariant: "v7",
		},
		{
			// https://github.com/anchore/stereoscope/issues/143
			name:         "architecture written together with its variant",
			architecture: "arm/v7",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			img, err := mutate.ConfigFile(empty.Image, &v1.ConfigFile{OS: "linux", Architecture: tt.architecture, Variant: tt.configVariant})
			require.NoError(t, err)
			var saved bytes.Buffer
			require.NoError(t, tarball.Write(name.MustParseReference("test:latest"), img, &saved))

			daemon := fakeDaemon{saved: saved.Bytes()}
			daemon.inspect.Os, daemon.inspect.Architecture, daemon.inspect.Variant = "linux", tt.architecture, tt.inspectVariant

			tmpDirGen := file.NewTempDirGenerator("stereoscope-test")
			defer tmpDirGen.Cleanup()

			out, err := NewAPIClientProvider(Daemon, tmpDirGen, "test:latest", nil, func() (client.APIClient, error) {
				return daemon, nil
			}).Provide(context.Background())
			require.NoError(t, err)

			assert.Equal(t, tt.architecture, out.Metadata.Architecture)
			assert.Equal(t, tt.configVariant, out.Metadata.Variant)
		})
	}
}

func TestDaemonImageProvider_validatePlatform(t *testing.T) {
	tests := []struct {
		name         string
		platform     string
		architecture string
		variant      string
		wantErr      require.ErrorAssertionFunc
	}{
		{
			name:         "same variant",
			platform:     "linux/arm/v7",
			architecture: "arm",
			variant:      "v7",
			wantErr:      require.NoError,
		},
		{
			name:         "different variant",
			platform:     "linux/arm/v6",
			architecture: "arm",
			variant:      "v7",
			wantErr:      require.Error,
		},
		{
			name:         "older variant than requested",
			platform:     "linux/arm",
			architecture: "arm",
			variant:      "v6",
			wantErr:      require.NoError,
		},
		{
			name:         "image without a variant",
			platform:     "linux/arm/v6",
			architecture: "arm",
			wantErr:      require.NoError,
		},
		{
			name:         "no variant requested",
			platform:     "linux/arm64",
			architecture: "arm64",
			variant:      "v8",
			wantErr:      require.NoError,
		},
		{
			name:         "newer variant with none requested",
			platform:     "linux/amd64",
			architecture: "amd64",
			variant:      "v3",
			wantErr:      require.NoError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			platform, err := image.NewPlatform(tt.platform)
			require.NoError(t, err)

			var inspect client.ImageInspectResult
			inspect.Os, inspect.Architecture, inspect.Variant = "linux", tt.architecture, tt.variant

			tt.wantErr(t, (&daemonImageProvider{platform: platform}).validatePlatform(inspect))
		})
	}
}
