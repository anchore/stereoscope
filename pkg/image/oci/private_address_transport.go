package oci

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/containerd/containerd/v2/core/remotes/docker/auth"
	remoteerrors "github.com/containerd/containerd/v2/core/remotes/errors"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"

	"github.com/anchore/stereoscope/internal/log"
	"github.com/anchore/stereoscope/pkg/image"
)

const (
	// maxPrivateRedirects is how many hops a redirect the provider follows itself may take, and how
	// many a token request may. it is what net/http and go-containerregistry stop at.
	maxPrivateRedirects = 10

	// maxTokenScopes caps the scopes asked of a token service at once. a registry chooses them, one
	// challenge at a time, so without a cap it also chooses how long the token request grows.
	maxTokenScopes = 16
)

// authFunc resolves what the registry's credentials are, as late as they are needed.
type authFunc func(context.Context) (authn.Authenticator, error)

// allowPrivateAddresses puts the transport that reaches a registry behind the two round trippers
// that carry out image.RegistryOptions.AllowPrivateAddresses, and returns it as it is when the
// option is not set. registryHost is the registry as go-containerregistry addresses it, which is
// the only host ever sent the token that is obtained here.
func allowPrivateAddresses(base http.RoundTripper, registryHost string, registryOptions image.RegistryOptions, userAgent string, credentials authFunc) http.RoundTripper {
	if !registryOptions.AllowPrivateAddresses {
		return base
	}

	policy := addressPolicy{allowHTTP: registryOptions.InsecureUseHTTP}

	return &privateRealmTransport{
		inner:       &privateRedirectTransport{inner: base, policy: policy},
		direct:      base,
		registry:    registryHost,
		policy:      policy,
		credentials: credentials,
		userAgent:   userAgent,
		slot:        make(chan struct{}, 1),
	}
}

// privateRedirectTransport follows a redirect that go-containerregistry would refuse because it
// leads to a private address, when the address policy allows it, and hands back the response at
// the end of it in place of the redirect.
//
// go-containerregistry refuses such a redirect in the CheckRedirect of clients it builds itself,
// which nothing outside it can change, so the only place left to follow one is beneath those
// clients, where they never see it. every other redirect is handed up untouched, to be followed or
// refused exactly as it is without the option.
type privateRedirectTransport struct {
	inner  http.RoundTripper
	policy addressPolicy
}

func (t *privateRedirectTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.inner.RoundTrip(req)
	if err != nil || (req.Method != http.MethodGet && req.Method != http.MethodHead) {
		return resp, err
	}

	// the request the client began with, which is what go-containerregistry holds a redirect
	// against, and the registry for as long as the client is one of its own
	origin := firstRequest(req).URL

	target, ok := redirectTarget(resp, req.URL)
	if !ok || !redirectRefusedUpstream(origin, target) || t.policy.permits(origin, target) != nil {
		return resp, nil
	}

	for hop := 1; ; hop++ {
		discardBody(resp.Body)

		if hop > maxPrivateRedirects {
			return nil, fmt.Errorf("%w: %q redirected more than %d times", ErrAddressNotAllowed, clip(origin.Host), maxPrivateRedirects)
		}

		// following a redirect is the point, and target has been held to the address policy
		next, err := http.NewRequestWithContext(req.Context(), req.Method, target.String(), nil) //nolint:gosec // G704
		if err != nil {
			return nil, err
		}
		next.Header = forwardedHeader(req.Header)

		log.Debugf("following a redirect from %s to the private address %q", forLog(req), clip(target.Host))

		resp, err = t.inner.RoundTrip(next)
		if err != nil {
			return nil, err
		}

		from := target
		target, ok = redirectTarget(resp, from)
		if !ok {
			// the answer to the request that was redirected, as far as anything above can tell. left
			// naming the last hop, the registry would be taken to have moved to the storage host
			resp.Request = req

			return resp, nil
		}

		// once a redirect has been taken on, every hop after it is held to the policy here, since
		// go-containerregistry no longer sees any of them
		if err := t.policy.permits(origin, target); err != nil {
			discardBody(resp.Body)

			return nil, err
		}
	}
}

// redirectTarget returns where a response redirects to, resolved against the URL that was asked.
func redirectTarget(resp *http.Response, asked *url.URL) (*url.URL, bool) {
	switch resp.StatusCode {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
	default:
		return nil, false
	}

	location := resp.Header.Get("Location")
	if location == "" {
		return nil, false
	}

	target, err := asked.Parse(location)
	if err != nil {
		return nil, false
	}

	return target, true
}

// forwardedHeader copies the header of a redirected request for the request that follows it,
// without anything that identifies the caller to the host that redirected. a blob redirect leads to
// storage that takes its authority from the URL, and the registry's token is not for it.
func forwardedHeader(header http.Header) http.Header {
	out := header.Clone()
	if out == nil {
		out = http.Header{}
	}
	for _, name := range []string{"Authorization", "Cookie", "Cookie2", "Proxy-Authorization", "Www-Authenticate"} {
		out.Del(name)
	}

	return out
}

// privateRealmTransport answers a bearer challenge whose realm go-containerregistry would refuse
// because it is on a private address, when the address policy allows it: it exchanges the
// registry's credentials for a token at that realm and sends the request again with it.
//
// go-containerregistry validates a realm before it makes any request, in a transport nothing
// outside it can configure, so the exchange has to happen beneath it. it then never sees the
// challenge: its ping is answered as though the registry asked for nothing, and the token is added
// here to every request for the registry. a challenge it would accept is handed up untouched, and
// so is one the policy refuses, which go-containerregistry then refuses as it does without the
// option.
//
// only requests without a body are sent again, so a push is not authenticated by this.
type privateRealmTransport struct {
	// inner sends the requests for the registry
	inner http.RoundTripper
	// direct sends the token requests, whose redirects are followed by a client of their own
	direct http.RoundTripper
	// registry is the only host whose challenges are answered and the only one sent the token
	registry    string
	policy      addressPolicy
	credentials authFunc
	userAgent   string

	// slot guards scopes and token, and is held across an exchange so that concurrent requests make
	// one. a channel rather than a mutex, so a request cancelled meanwhile stops waiting
	slot   chan struct{}
	scopes []string
	token  string
}

type bearerChallenge struct {
	realm   *url.URL
	service string
	scopes  []string
}

func (t *privateRealmTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// a redirect hop or a foreign layer, which is neither challenged on the registry's behalf nor
	// sent its token
	if req.URL.Host != t.registry {
		return t.inner.RoundTrip(req)
	}

	sent, err := t.currentToken(req.Context())
	if err != nil {
		return nil, err
	}

	resp, err := t.inner.RoundTrip(withBearer(req, sent))
	if err != nil || resp.StatusCode != http.StatusUnauthorized || (req.Body != nil && req.Body != http.NoBody) {
		return resp, err
	}

	challenge, ok := t.challengeToAnswer(req.URL, resp)
	if !ok {
		return resp, nil
	}
	discardBody(resp.Body)

	token, err := t.exchange(req, challenge, sent)
	if err != nil {
		return nil, err
	}

	return t.inner.RoundTrip(withBearer(req, token))
}

// withBearer returns a copy of the request carrying the token in place of whatever authorization
// it had, or the request itself when there is no token yet.
func withBearer(req *http.Request, token string) *http.Request {
	if token == "" {
		return req
	}

	// a RoundTripper may not modify the request it was given
	out := req.Clone(req.Context())
	out.Header.Set("Authorization", "Bearer "+token)

	return out
}

// challengeToAnswer picks out of a 401 from the registry the bearer challenge that is answered
// here: one whose realm go-containerregistry would refuse and the policy allows.
func (t *privateRealmTransport) challengeToAnswer(asked *url.URL, resp *http.Response) (bearerChallenge, bool) {
	for _, challenge := range auth.ParseAuthHeader(resp.Header) {
		if challenge.Scheme != auth.BearerAuth {
			continue
		}

		realm, err := url.Parse(challenge.Parameters["realm"])
		if err != nil || realm.Host == "" {
			continue
		}

		if !realmRefusedUpstream(asked, realm) || t.policy.permits(asked, realm) != nil {
			continue
		}

		return bearerChallenge{
			realm:   realm,
			service: challenge.Parameters["service"],
			scopes:  strings.Fields(challenge.Parameters["scope"]),
		}, true
	}

	return bearerChallenge{}, false
}

func (t *privateRealmTransport) acquire(ctx context.Context) error {
	select {
	case t.slot <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (t *privateRealmTransport) currentToken(ctx context.Context) (string, error) {
	if err := t.acquire(ctx); err != nil {
		return "", err
	}
	defer func() { <-t.slot }()

	return t.token, nil
}

// exchange returns a token for what the challenge asks, and keeps it for the requests that follow.
// sent is the token the challenged request carried.
func (t *privateRealmTransport) exchange(req *http.Request, challenge bearerChallenge, sent string) (string, error) {
	ctx := req.Context()

	if err := t.acquire(ctx); err != nil {
		return "", err
	}
	defer func() { <-t.slot }()

	// another request was challenged the same way and has already been to the token service
	if t.token != sent && covers(t.scopes, challenge.scopes) {
		return t.token, nil
	}

	// what is newly asked for goes first, since some token services only look at the first scope. the
	// earlier ones are kept so that one token serves the whole pull, as go-containerregistry has it
	scopes := slices.Clone(challenge.scopes)
	for _, scope := range t.scopes {
		if !slices.Contains(scopes, scope) && len(scopes) < maxTokenScopes {
			scopes = append(scopes, scope)
		}
	}
	if len(scopes) > maxTokenScopes {
		scopes = scopes[:maxTokenScopes]
	}

	token, err := t.fetchToken(ctx, req.URL, challenge, scopes)
	if err != nil {
		return "", err
	}

	t.scopes, t.token = scopes, token

	return token, nil
}

func covers(have, want []string) bool {
	for _, scope := range want {
		if !slices.Contains(have, scope) {
			return false
		}
	}

	return true
}

// fetchToken exchanges the registry's credentials for a token at the realm of a challenge, which
// is the one place they are sent.
func (t *privateRealmTransport) fetchToken(ctx context.Context, asked *url.URL, challenge bearerChallenge, scopes []string) (string, error) {
	authenticator, err := t.credentials(ctx)
	if err != nil {
		return "", fmt.Errorf("unable to resolve credentials for registry %q: %w", t.registry, err)
	}

	config, err := authn.Authorization(ctx, authenticator)
	if err != nil {
		return "", fmt.Errorf("unable to resolve credentials for registry %q: %w", t.registry, err)
	}

	// already a token for the registry, so there is nothing to exchange
	if config.RegistryToken != "" {
		return config.RegistryToken, nil
	}

	realm := challenge.realm
	client := &http.Client{
		Transport: t.direct,
		CheckRedirect: func(next *http.Request, via []*http.Request) error {
			if len(via) >= maxPrivateRedirects {
				return fmt.Errorf("%w: the token service %q redirected more than %d times", ErrAddressNotAllowed, clip(realm.Host), maxPrivateRedirects)
			}

			// a redirected POST would carry the refresh token in its body to wherever it was sent
			if via[0].Method != http.MethodGet {
				return fmt.Errorf("%w: the token service %q redirected a token request that may not be", ErrAddressNotAllowed, clip(realm.Host))
			}

			// net/http keeps the header for another port of the same host
			if next.URL.Host != realm.Host {
				next.Header.Del("Authorization")
			}

			return t.policy.permits(asked, next.URL)
		},
	}

	log.Debugf("requesting a token for registry %q from the private address %q", t.registry, clip(realm.Host))

	header := http.Header{"User-Agent": []string{t.userAgent}}
	options := auth.TokenOptions{Realm: realm.String(), Service: challenge.service, Scopes: scopes}

	if config.IdentityToken != "" {
		// an identity token is a refresh token, which is exchanged by POST
		options.Secret = config.IdentityToken

		response, err := auth.FetchTokenWithOAuth(ctx, client, header, t.userAgent, options)
		if err == nil {
			return response.AccessToken, nil
		}

		// not every token service takes a POST, and those are asked the other way without it
		var status remoteerrors.ErrUnexpectedStatus
		if !errors.As(err, &status) || (status.StatusCode != http.StatusNotFound && status.StatusCode != http.StatusMethodNotAllowed) {
			return "", t.tokenError(realm, err)
		}
	}

	options.Username, options.Secret = basicCredentials(config)

	response, err := auth.FetchToken(ctx, client, header, options)
	if err != nil {
		return "", t.tokenError(realm, err)
	}

	return response.Token, nil
}

// basicCredentials returns the username and password of a credential, which a docker config file
// may hold only in their encoded form.
func basicCredentials(config *authn.AuthConfig) (string, string) {
	if config.Username != "" || config.Password != "" || config.Auth == "" {
		return config.Username, config.Password
	}

	decoded, err := base64.StdEncoding.DecodeString(config.Auth)
	if err != nil {
		return "", ""
	}
	username, password, _ := strings.Cut(string(decoded), ":")

	return username, password
}

// tokenError describes a failed token request. a status the token service answered with is
// reported as go-containerregistry reports one, so that a caller telling rejected credentials from
// other failures by *transport.Error still can. the realm is named by its host alone, and nothing
// the service wrote is repeated.
func (t *privateRealmTransport) tokenError(realm *url.URL, err error) error {
	var status remoteerrors.ErrUnexpectedStatus
	if errors.As(err, &status) {
		return fmt.Errorf("unable to get a token for registry %q from %q: %w", t.registry, clip(realm.Host), &transport.Error{StatusCode: status.StatusCode})
	}

	// the client names the URL in its errors, and a realm may carry a query
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		err = urlErr.Err
	}

	return fmt.Errorf("unable to get a token for registry %q from %q: %w", t.registry, clip(realm.Host), quoted(err))
}
