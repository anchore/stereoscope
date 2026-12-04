package oci

import (
	"context"
	"fmt"
	"net/http"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"

	"github.com/anchore/stereoscope/pkg/image"
)

// ParseRegistryReference parses an image reference the way the registry provider does, so that a
// registry reached with image.RegistryOptions.InsecureUseHTTP is addressed over plain HTTP.
func ParseRegistryReference(imageStr string, registryOptions image.RegistryOptions) (name.Reference, error) {
	return name.ParseReference(imageStr, prepareReferenceOptions(registryOptions)...)
}

// ParseRegistry parses the name of a registry (a host and optional port) the way the registry
// provider does, so that one reached with image.RegistryOptions.InsecureUseHTTP is addressed over
// plain HTTP.
func ParseRegistry(registryStr string, registryOptions image.RegistryOptions) (name.Registry, error) {
	return name.NewRegistry(registryStr, prepareReferenceOptions(registryOptions)...)
}

// ParseRepository parses the name of a repository, registry included, the way the registry provider
// does, so that one reached with image.RegistryOptions.InsecureUseHTTP is addressed over plain HTTP.
func ParseRepository(repositoryStr string, registryOptions image.RegistryOptions) (name.Repository, error) {
	return name.NewRepository(repositoryStr, prepareReferenceOptions(registryOptions)...)
}

// RemoteOptions returns the go-containerregistry options the registry provider uses to reach the
// registry of the given reference: the context, the user agent, the credentials and TLS settings
// selected from registryOptions for that registry, and a transport that resumes blob downloads
// dropped mid-stream (unless image.RegistryOptions.DisableBlobResume is set). It is meant for a
// caller that makes registry calls the provider does not (listing tags or a HEAD on a manifest, say)
// and needs them to authenticate and connect exactly as a pull would.
//
// The reference should come from ParseRegistryReference. A nil platform leaves the platform to
// go-containerregistry, whereas the provider picks a default one when resolving an image index.
//
// Every call builds a transport with a connection pool of its own, so build the options once and
// reuse them for all calls to the same registry. Building them per call leaves each pool's idle
// connections open until they time out (90 seconds unless the process changed
// http.DefaultTransport).
//
// An error is returned when the TLS settings selected for the registry cannot be loaded, such as a CA
// file or client certificate that is missing or does not parse. It names the registry and the
// path, and deliberately does not match fs.ErrNotExist. With image.RegistryOptions.InsecureUseHTTP
// set the failure is logged as a warning instead and the options are built without those settings.
//
// The options are specific to the registry of ref and should not be reused for another. They
// already carry a transport and either an authenticator or a keychain, so credentials belong in
// registryOptions: appending remote.WithTransport discards the transport configured here, and
// go-containerregistry rejects an authenticator and a keychain given together.
func RemoteOptions(ctx context.Context, ref name.Reference, registryOptions image.RegistryOptions, platform *image.Platform) ([]remote.Option, error) {
	return prepareRemoteOptions(ctx, ref, registryOptions, platform, newEffectiveURLTransport(nil))
}

// RegistryTransport returns what go-containerregistry's transport.NewWithContext needs to reach a
// registry the way the registry provider does: a round tripper carrying the TLS settings selected
// from registryOptions for that registry and the provider's user agent, and the authenticator the
// provider would present. It is meant for a call that is about the registry itself rather than an
// image in it (checking that it is reachable and accepts the credentials, say), which RemoteOptions
// cannot serve, since it needs a reference and returns options only the remote package understands:
//
//	registry, err := oci.ParseRegistry("registry.example.com", registryOptions)
//	roundTripper, authenticator, err := oci.RegistryTransport(ctx, registry, registryOptions)
//	authenticated, err := transport.NewWithContext(ctx, registry, authenticator, roundTripper, scopes)
//
// Whether the authenticator carries credentials or the call will be anonymous is not to be read
// off its value: use HasCredentials.
//
// The registry should come from ParseRegistry. The credentials are selected as they are for a pull,
// except that a keychain is asked here, once, about the registry rather than about a repository in
// it, so an entry it holds for one repository only is not found. The context bounds that lookup.
// With image.RegistryOptions.DisableDefaultKeychain set and nothing else to present, the
// authenticator is authn.Anonymous.
//
// An error is returned on the same terms as from RemoteOptions when the TLS settings cannot be
// loaded, and when a keychain fails.
//
// Two things RemoteOptions sets up are left out. Blob downloads are not resumed, there being no blob
// in a call about a registry. And nothing is retried, since go-containerregistry's retry is added by
// its remote package and not by transport.NewWithContext.
//
// Every call builds a transport with a connection pool of its own, so build it once and reuse it
// for all calls to the same registry. It is specific to that registry and should not be used for
// another.
func RegistryTransport(ctx context.Context, registry name.Registry, registryOptions image.RegistryOptions) (http.RoundTripper, authn.Authenticator, error) {
	registryName := registry.RegistryStr()

	authenticator, keychain := selectAuth(registryName, registryOptions)
	if authenticator == nil {
		var err error
		authenticator, err = authn.Resolve(ctx, keychain, registry)
		if err != nil {
			return nil, nil, fmt.Errorf("unable to resolve credentials for registry %q: %w", registryName, err)
		}
	}

	baseTransport, err := newBaseTransport(registryName, registryOptions)
	if err != nil {
		return nil, nil, err
	}

	return transport.NewUserAgent(baseTransport, userAgent()), authenticator, nil
}

// HasCredentials reports whether an authenticator, such as the one RegistryTransport returns, has
// credentials to present, or whether a call made with it will be anonymous. Comparing with
// authn.Anonymous does not answer that: a keychain with no entry for a registry may return it, or
// may as well return an authenticator of its own that holds nothing.
//
// It asks the authenticator for what it would send, which is an error when the authenticator
// fails to produce it. A username without a password counts as nothing, as go-containerregistry
// sends neither.
func HasCredentials(ctx context.Context, authenticator authn.Authenticator) (bool, error) {
	config, err := authn.Authorization(ctx, authenticator)
	if err != nil {
		return false, fmt.Errorf("unable to read registry credentials: %w", err)
	}
	if config == nil {
		return false, nil
	}

	return config.RegistryToken != "" ||
		config.IdentityToken != "" ||
		config.Auth != "" ||
		(config.Username != "" && config.Password != ""), nil
}
