package oci

import (
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anchore/go-logger"
	"github.com/anchore/go-logger/adapter/discard"
	"github.com/anchore/stereoscope/internal/log"
	"github.com/anchore/stereoscope/pkg/file"
	"github.com/anchore/stereoscope/pkg/image"
)

func Test_RegistryProvider_TLSConfigurationErrors(t *testing.T) {
	// the registry is plain HTTP on a loopback address and needs no credentials, so every pull here
	// succeeds unless the TLS settings are what stops it
	registryHost := makeRegistry(t)
	pushRandomRegistryImage(t, registryHost, "my-image", "the-tag")
	imageStr := fmt.Sprintf("%s/my-image:the-tag", registryHost)

	t.Setenv("DOCKER_CONFIG", t.TempDir())

	dir := t.TempDir()
	missing := func(name string) string { return filepath.Join(dir, name) }

	notPEM := filepath.Join(dir, "not-a-cert.pem")
	require.NoError(t, os.WriteFile(notPEM, []byte("this is not a certificate"), 0o600))

	dirWithNotPEM := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dirWithNotPEM, "ca.crt"), someCertificatePEM(t), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dirWithNotPEM, "not-a-cert.pem"), []byte("this is not a certificate"), 0o600))

	clientCert := filepath.Join(dir, "client.crt")
	require.NoError(t, os.WriteFile(clientCert, someCertificatePEM(t), 0o600))

	tests := []struct {
		name    string
		options image.RegistryOptions
		// wantErr is what the error must say when the pull fails, the offending path included. empty
		// means the configuration is not an error at all
		wantErr []string
	}{
		{
			name:    "CA file does not exist",
			options: image.RegistryOptions{CAFileOrDir: missing("missing.pem")},
			wantErr: []string{"unable to stat", missing("missing.pem")},
		},
		{
			name:    "CA directory does not exist",
			options: image.RegistryOptions{CAFileOrDir: missing("missing-dir") + string(filepath.Separator)},
			wantErr: []string{"unable to stat", missing("missing-dir")},
		},
		{
			name:    "CA file is not PEM",
			options: image.RegistryOptions{CAFileOrDir: notPEM},
			wantErr: []string{"failed to append certificates from PEM file", fmt.Sprintf("%q", notPEM)},
		},
		{
			name:    "CA directory holds one file that is not PEM beside one that is",
			options: image.RegistryOptions{CAFileOrDir: dirWithNotPEM},
			wantErr: []string{"failed to append certificates from PEM file", fmt.Sprintf("%q", filepath.Join(dirWithNotPEM, "not-a-cert.pem"))},
		},
		{
			name: "client certificate does not exist, on the entry for this registry",
			options: image.RegistryOptions{
				Credentials: []image.RegistryCredentials{{
					Authority:  registryHost,
					ClientCert: missing("missing.crt"),
					ClientKey:  missing("missing.key"),
				}},
			},
			wantErr: []string{"unable to configure TLS client config", missing("missing.crt")},
		},
		{
			name: "client certificate does not exist, on an entry for any registry",
			options: image.RegistryOptions{
				Credentials: []image.RegistryCredentials{{
					ClientCert: missing("missing.crt"),
					ClientKey:  missing("missing.key"),
				}},
			},
			wantErr: []string{"unable to configure TLS client config", missing("missing.crt")},
		},
		{
			name: "client key does not exist",
			options: image.RegistryOptions{
				Credentials: []image.RegistryCredentials{{
					Authority:  registryHost,
					ClientCert: clientCert,
					ClientKey:  missing("missing.key"),
				}},
			},
			wantErr: []string{"unable to configure TLS client config", missing("missing.key")},
		},
		{
			// the CA path is not read at all when verification is off
			name:    "CA file does not exist, with InsecureSkipTLSVerify",
			options: image.RegistryOptions{InsecureSkipTLSVerify: true, CAFileOrDir: missing("missing.pem")},
		},
		{
			name: "client certificate does not exist, on an entry for another registry",
			options: image.RegistryOptions{
				Credentials: []image.RegistryCredentials{{
					Authority:  "registry.example.com",
					ClientCert: missing("missing.crt"),
					ClientKey:  missing("missing.key"),
				}},
			},
		},
		{
			name:    "CA directory is empty",
			options: image.RegistryOptions{CAFileOrDir: t.TempDir()},
		},
	}

	provide := func(t *testing.T, options image.RegistryOptions) (*image.Image, error) {
		t.Helper()

		generator := file.TempDirGenerator{}
		t.Cleanup(func() { _ = generator.Cleanup() })

		return NewRegistryProvider(&generator, options, imageStr, nil).Provide(context.Background())
	}

	remoteOptions := func(t *testing.T, options image.RegistryOptions) ([]remote.Option, error) {
		t.Helper()

		ref, err := ParseRegistryReference(imageStr, options)
		require.NoError(t, err)

		return RemoteOptions(context.Background(), ref, options, nil)
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := captureLogs(t)

			img, provideErr := provide(t, tt.options)
			options, optionsErr := remoteOptions(t, tt.options)

			if len(tt.wantErr) == 0 {
				require.NoError(t, provideErr)
				require.NoError(t, img.Cleanup())
				require.NoError(t, optionsErr)
				assert.NotEmpty(t, options)
				assert.Empty(t, logs.warnings())
				return
			}

			assert.Nil(t, img)
			assert.Nil(t, options)
			for _, err := range []error{provideErr, optionsErr} {
				require.ErrorContains(t, err, fmt.Sprintf("unable to configure TLS transport for registry %q", registryHost))
				for _, want := range tt.wantErr {
					require.ErrorContains(t, err, want)
				}

				// syft's source providers are tried in turn, and an error from one that satisfies
				// errors.Is(err, os.ErrNotExist) is taken to mean the input was not found there: its
				// message is dropped (syft/get_source.go). a missing CA file is not that
				assert.False(t, errors.Is(err, os.ErrNotExist), "the error reads as the image not being found")
				assert.False(t, errors.Is(err, fs.ErrNotExist), "the error reads as the image not being found")
			}
		})

		if len(tt.wantErr) == 0 {
			continue
		}

		t.Run(tt.name+", tolerated with InsecureUseHTTP", func(t *testing.T) {
			// asking for plain HTTP outright is the one case where settings that cannot be loaded do
			// not stop the pull, as they did not before any of them did
			logs := captureLogs(t)

			tolerated := tt.options
			tolerated.InsecureUseHTTP = true

			img, err := provide(t, tolerated)
			require.NoError(t, err)
			require.NoError(t, img.Cleanup())

			options, err := remoteOptions(t, tolerated)
			require.NoError(t, err)
			assert.NotEmpty(t, options)

			// once for the pull and once for the options
			warnings := logs.warnings()
			require.Len(t, warnings, 2)
			for _, warning := range warnings {
				assert.Contains(t, warning, fmt.Sprintf("unable to configure TLS transport for registry %q", registryHost))
				for _, want := range tt.wantErr {
					assert.Contains(t, warning, want)
				}
			}
		})
	}
}

func Test_RegistryProvider_TLSSettingsOverHTTPS(t *testing.T) {
	// every other registry in these tests is plain HTTP, where the TLS settings are built and then
	// never used. this one only answers over TLS, with a certificate no system root signed
	srv := httptest.NewTLSServer(registry.New())
	t.Cleanup(srv.Close)
	registryHost := strings.TrimPrefix(srv.URL, "https://")
	pushRandomRegistryImage(t, registryHost, "my-image", "the-tag", remote.WithTransport(srv.Client().Transport))

	t.Setenv("DOCKER_CONFIG", t.TempDir())

	caFile := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(caFile, certificatePEM(srv), 0o600))
	missingCA := filepath.Join(t.TempDir(), "missing.pem")

	tests := []struct {
		name    string
		options image.RegistryOptions
		wantErr string
	}{
		{
			name:    "trusted through CAFileOrDir",
			options: image.RegistryOptions{CAFileOrDir: caFile},
		},
		{
			name:    "not trusted without it",
			wantErr: "x509",
		},
		{
			name:    "not verified with InsecureSkipTLSVerify",
			options: image.RegistryOptions{InsecureSkipTLSVerify: true},
		},
		{
			// InsecureUseHTTP still tries https first, and the settings must apply to that attempt.
			// nothing here answers plain HTTP, so the pull succeeding is the CA being honored
			name:    "CAFileOrDir is still honored with InsecureUseHTTP",
			options: image.RegistryOptions{InsecureUseHTTP: true, CAFileOrDir: caFile},
		},
		{
			// tolerating settings that cannot be loaded must not leave the https attempt any less
			// verified than it would have been: it falls back to the system roots, which reject this
			// certificate
			name:    "a CA that cannot be loaded leaves the system roots in force with InsecureUseHTTP",
			options: image.RegistryOptions{InsecureUseHTTP: true, CAFileOrDir: missingCA},
			wantErr: "x509",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			generator := file.TempDirGenerator{}
			t.Cleanup(func() { _ = generator.Cleanup() })

			img, err := NewRegistryProvider(&generator, tt.options, registryHost+"/my-image:the-tag", nil).Provide(context.Background())
			if tt.wantErr != "" {
				assert.Nil(t, img)
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.NoError(t, img.Cleanup())
		})
	}
}

func Test_RegistryTransport_TLS(t *testing.T) {
	// the settings and the rule for ones that cannot be loaded are the pull's, so this only shows
	// they are in force for a transport built for a registry as well
	t.Setenv("DOCKER_CONFIG", t.TempDir())

	registry := newAuthRegistry(t, false, httptest.NewTLSServer)
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(caFile, certificatePEM(registry.Server), 0o600))
	missingCA := filepath.Join(t.TempDir(), "missing.pem")

	credentials := []image.RegistryCredentials{{Authority: registry.host(), Username: "user", Password: "pass"}}

	t.Run("trusted through CAFileOrDir", func(t *testing.T) {
		require.NoError(t, pingRegistry(context.Background(), t, registry.host(), image.RegistryOptions{
			CAFileOrDir: caFile,
			Credentials: credentials,
		}))
	})

	t.Run("not trusted without it", func(t *testing.T) {
		err := pingRegistry(context.Background(), t, registry.host(), image.RegistryOptions{Credentials: credentials})
		require.ErrorContains(t, err, "x509")
	})

	t.Run("a CA that cannot be loaded is an error", func(t *testing.T) {
		err := pingRegistry(context.Background(), t, registry.host(), image.RegistryOptions{
			CAFileOrDir: missingCA,
			Credentials: credentials,
		})

		require.ErrorContains(t, err, fmt.Sprintf("unable to configure TLS transport for registry %q", registry.host()))
		require.ErrorContains(t, err, missingCA)
		assert.False(t, errors.Is(err, fs.ErrNotExist))
	})

	t.Run("a CA that cannot be loaded is a warning with InsecureUseHTTP", func(t *testing.T) {
		logs := captureLogs(t)
		registryOptions := image.RegistryOptions{InsecureUseHTTP: true, CAFileOrDir: missingCA, Credentials: credentials}

		parsed, err := ParseRegistry(registry.host(), registryOptions)
		require.NoError(t, err)
		roundTripper, _, err := RegistryTransport(context.Background(), parsed, registryOptions)
		require.NoError(t, err)
		assert.NotNil(t, roundTripper)

		require.Len(t, logs.warnings(), 1)
		assert.Contains(t, logs.warnings()[0], missingCA)

		// and the system roots are what is left, which do not vouch for this registry
		require.ErrorContains(t, pingRegistry(context.Background(), t, registry.host(), registryOptions), "x509")
	})
}

// certificatePEM returns the certificate a TLS test server presents, PEM encoded.
func certificatePEM(srv *httptest.Server) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
}

// someCertificatePEM returns a certificate that parses, for a test that needs one on disk and never
// presents it.
func someCertificatePEM(t *testing.T) []byte {
	t.Helper()

	srv := httptest.NewTLSServer(nil)
	defer srv.Close()

	return certificatePEM(srv)
}

// capturedLogs records what is logged through internal/log at the levels the tests here look at.
type capturedLogs struct {
	logger.Logger

	mu    sync.Mutex
	warns []string
	debug []string
}

// captureLogs replaces the package logger for the length of the test.
func captureLogs(t *testing.T) *capturedLogs {
	t.Helper()

	captured := &capturedLogs{Logger: discard.New()}
	previous := log.Log
	log.Log = captured
	t.Cleanup(func() { log.Log = previous })

	return captured
}

func (c *capturedLogs) Warn(args ...any) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.warns = append(c.warns, fmt.Sprint(args...))
}

func (c *capturedLogs) Warnf(format string, args ...any) {
	c.Warn(fmt.Sprintf(format, args...))
}

func (c *capturedLogs) Debugf(format string, args ...any) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.debug = append(c.debug, fmt.Sprintf(format, args...))
}

func (c *capturedLogs) warnings() []string {
	c.mu.Lock()
	defer c.mu.Unlock()

	return append([]string(nil), c.warns...)
}

func (c *capturedLogs) debugs() []string {
	c.mu.Lock()
	defer c.mu.Unlock()

	return append([]string(nil), c.debug...)
}
