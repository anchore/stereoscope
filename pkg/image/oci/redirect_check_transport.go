package oci

import (
	"net/http"
	"net/url"

	"github.com/anchore/stereoscope/pkg/image"
)

// redirectCheckTransport holds every redirect a client follows through it to permitsRedirect, and
// refuses a hop that fails before anything is sent.
//
// net/http follows a redirect in the client, above any RoundTripper, but sends each hop through the
// client's transport as a request of its own that carries, in Request.Response, the redirect it
// answers. that makes a hop recognisable here, and here is the only place beneath
// go-containerregistry where one can be checked. its registry ping (transport.Ping) follows redirects
// with a client that checks none, so without this a registry could send the unauthenticated GET /v2/
// on to an internal or metadata address. the clients it builds for everything else refuse a hop to a
// private address before it is sent, and a hop they do send is held to a rule at least as strict here
// as theirs, so nothing they allow is widened.
//
// a request with no Response is the first a client sends, and is left alone: what it is sent to is
// the caller's choice, a foreign layer URL that go-containerregistry checks itself, or a hop of a
// redirect the private address transport has already held to its policy.
type redirectCheckTransport struct {
	inner http.RoundTripper
	// registryHost is the host name of the registry, without its port
	registryHost string
	allowPrivate bool
}

// checkRedirects puts the transport that reaches a registry behind the check of every redirect hop.
func checkRedirects(base http.RoundTripper, registryName string, registryOptions image.RegistryOptions) http.RoundTripper {
	return &redirectCheckTransport{
		inner:        base,
		registryHost: (&url.URL{Host: registryName}).Hostname(),
		allowPrivate: registryOptions.AllowPrivateAddresses,
	}
}

func (t *redirectCheckTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Response != nil {
		if err := permitsRedirect(firstRequest(req).URL, req.URL, t.registryHost, t.allowPrivate); err != nil {
			// a RoundTripper closes the body of a request it does not send as well
			if req.Body != nil {
				_ = req.Body.Close()
			}

			return nil, err
		}
	}

	return t.inner.RoundTrip(req)
}
