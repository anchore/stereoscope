package oci

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"

	"github.com/anchore/stereoscope/internal/log"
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
// dropped mid-stream (unless image.RegistryOptions.DisableBlobResume is set), along with any retry
// and timeout settings. It is meant for a caller that makes registry calls the provider does not
// (listing tags or a HEAD on a manifest, say) and needs them to authenticate and connect exactly as
// a pull would.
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
// With image.RegistryOptions.RequireHTTPS set, the transport these options carry refuses any request
// that is not https with an error wrapping ErrHTTPSRequired, and setting InsecureUseHTTP beside it
// is an error here.
//
// With image.RegistryOptions.RetryAttempts or RetryBackoff set, a failed request is retried by the
// transport these options carry and go-containerregistry's own retry is switched off. That retry is
// built for reads. A push made with the options loses go-containerregistry's retry of a whole blob
// upload, and a request whose body cannot be replayed is not retried at all.
//
// Every redirect a request made with the options follows is checked before it is sent, the registry
// ping go-containerregistry makes before any other request included, and one to an address the
// registry may not lead to fails with an error wrapping ErrAddressNotAllowed: a link-local (the
// instance metadata service of most clouds among them), unspecified or multicast address, a loopback
// address for a registry not on loopback, or a private address without
// image.RegistryOptions.AllowPrivateAddresses.
//
// With image.RegistryOptions.AllowPrivateAddresses set, the transport follows a redirect to a private
// address, and answers a bearer challenge whose realm is on one, where go-containerregistry would
// refuse to. What it will not be led to fails with an error wrapping ErrAddressNotAllowed, or with
// go-containerregistry's own refusal.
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
// The round tripper has the image.RegistryOptions timeouts applied, and retries a failed request,
// the ping and token exchange transport.NewWithContext makes included. RetryAttempts and
// RetryBackoff mean what they do for RemoteOptions: unset is 3 attempts, one second and then three
// apart, and RetryAttempts of 1 is a single request. The retry is always the provider's own here,
// go-containerregistry's being added by its remote package and not by transport.NewWithContext,
// so with the fields unset it differs from RemoteOptions in the ways RetryAttempts lists: a request
// that timed out is retried, and a wait ends with the context.
//
// With image.RegistryOptions.RequireHTTPS set, the round tripper refuses any request that is not
// https, as RemoteOptions does.
//
// Every redirect a request made through the round tripper follows is checked as it is for
// RemoteOptions, the ping transport.NewWithContext makes included.
//
// With image.RegistryOptions.AllowPrivateAddresses set, the round tripper follows a redirect to a
// private address and answers a bearer challenge whose realm is on one, as RemoteOptions does. A
// registry with such a realm then looks to transport.NewWithContext like one that asks for no
// token: the round tripper obtains it and adds it to each request, and credentials the token
// service rejects fail the ping with a *transport.Error carrying its status.
//
// Blob downloads are not resumed, there being no blob in a call about a registry.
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

	guarded := allowPrivateAddresses(checkRedirects(requireHTTPS(baseTransport, registryOptions), registryName, registryOptions), registryName, registryOptions, userAgent(),
		func(context.Context) (authn.Authenticator, error) { return authenticator, nil })

	return transport.NewUserAgent(registryRoundTripper(guarded, registryOptions), userAgent()), authenticator, nil
}

// registryRoundTripper puts the retry RegistryTransport always makes on top of the guarded transport.
func registryRoundTripper(guarded http.RoundTripper, registryOptions image.RegistryOptions) http.RoundTripper {
	return newRetryTransport(guarded, registryRetryPolicy(registryOptions))
}

// retryOptions switches off go-containerregistry's retry of a failed request when the caller asked
// for a retry of their own, which retryTransport then performs. left on, every attempt made here
// would be made again that many times over. it returns nothing otherwise, so that
// go-containerregistry's defaults, and any change to them upstream, apply untouched.
func retryOptions(registryOptions image.RegistryOptions) []remote.Option {
	if _, ok := retryPolicyFor(registryOptions); !ok {
		return nil
	}

	// a single step is one attempt and no wait
	return []remote.Option{remote.WithRetryBackoff(remote.Backoff{Steps: 1})}
}

// applyTransportTimeouts sets the timeouts the caller asked for on the base transport, which the pull
// and any resumed blob request share, so both are held to them.
func applyTransportTimeouts(rt *http.Transport, registryOptions image.RegistryOptions) {
	if registryOptions.TLSHandshakeTimeout > 0 {
		rt.TLSHandshakeTimeout = registryOptions.TLSHandshakeTimeout
	}

	if registryOptions.ResponseHeaderTimeout > 0 {
		rt.ResponseHeaderTimeout = registryOptions.ResponseHeaderTimeout
	}

	timeout := registryOptions.DialTimeout
	if timeout <= 0 {
		return
	}

	// the inherited dialers are wrapped rather than replaced, so that whatever the process set up on
	// http.DefaultTransport (a custom resolver, say) still applies
	switch {
	case rt.DialContext != nil:
		rt.DialContext = dialWithin(timeout, rt.DialContext)
	case rt.Dial == nil: //nolint:staticcheck // deprecated, but still what the transport dials with when set
		// what the transport falls back to with no dialer at all
		rt.DialContext = dialWithin(timeout, (&net.Dialer{}).DialContext)
	default:
		// a dialer that takes no context cannot be given a deadline. setting DialContext beside it
		// would take the process's dialer out of use, which is worse than not bounding it
		log.Debugf("registry DialTimeout of %s not applied: http.DefaultTransport dials with the deprecated Dial, which takes no context", timeout)
	}

	// used in place of DialContext for https when set. the deprecated DialTLS is left alone for the
	// same reason as Dial
	if rt.DialTLSContext != nil {
		rt.DialTLSContext = dialWithin(timeout, rt.DialTLSContext)
	}
}

type dialFunc = func(ctx context.Context, network, addr string) (net.Conn, error)

// dialWithin bounds a dialer by a timeout of its own, on top of whatever the context it is called
// with allows.
func dialWithin(timeout time.Duration, dial dialFunc) dialFunc {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		// the deadline only governs the dial, so cancelling on return leaves the connection alone
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()

		return dial(ctx, network, addr)
	}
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
