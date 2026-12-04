package oci

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/anchore/stereoscope/pkg/image"
)

// ErrHTTPSRequired is returned, wrapped, for a request that image.RegistryOptions.RequireHTTPS did
// not allow out because it was not https.
var ErrHTTPSRequired = errors.New("plain HTTP is not allowed")

// errSchemeOptionsContradict is what asking for plain HTTP and ruling it out at once gets. one of
// them winning would either send credentials in the clear for a caller who asked that they never
// be, or refuse every request of a caller who asked for HTTP, and neither says what went wrong.
var errSchemeOptionsContradict = errors.New("RegistryOptions.RequireHTTPS and RegistryOptions.InsecureUseHTTP are both set, and contradict each other")

// httpsOnlyTransport refuses any request that is not https.
//
// it is the last thing before the real transport, below everything that issues a request of its
// own: go-containerregistry's ping (which tries http beside https for a registry on a loopback,
// private or .local address whether or not anyone asked for http) and token exchange, the redirects
// a client follows, a foreign layer URL taken from a manifest, the retry, and the client a dropped
// blob is resumed through. a request refused here never opens a connection.
type httpsOnlyTransport struct {
	inner http.RoundTripper
}

// requireHTTPS puts the base transport behind the https-only guard when the caller asked for it,
// and otherwise returns it as it is.
func requireHTTPS(base *http.Transport, registryOptions image.RegistryOptions) http.RoundTripper {
	if !registryOptions.RequireHTTPS {
		return base
	}

	return &httpsOnlyTransport{inner: base}
}

func (t *httpsOnlyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme == "https" {
		return t.inner.RoundTrip(req)
	}

	// a RoundTripper closes the body of a request it does not send as well
	if req.Body != nil {
		_ = req.Body.Close()
	}

	// the host alone, since the rest of a URL may be signed
	return nil, fmt.Errorf("%w: refusing a request to %q over %q, since RegistryOptions.RequireHTTPS is set (unset it to allow plain HTTP)",
		ErrHTTPSRequired, req.URL.Host, req.URL.Scheme)
}
