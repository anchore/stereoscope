package oci

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"strings"
)

// ErrAddressNotAllowed is returned, wrapped, when a registry redirects a request to an address it may
// not lead to: one that is link-local (the instance metadata service of most clouds among them),
// unspecified or multicast, a loopback address for a registry that is not on loopback, or a private
// address unless image.RegistryOptions.AllowPrivateAddresses is set. Every redirect a request made
// through the provider's transport follows is checked, go-containerregistry's registry ping
// included. It is also returned when a registry reached with AllowPrivateAddresses sends the provider
// on to an address the option does not cover, partway through a redirect or token exchange the
// provider had taken on.
var ErrAddressNotAllowed = errors.New("address not allowed")

// ec2MetadataV6 is the instance metadata service of EC2 over IPv6. it sits inside fc00::/7, so
// it has to be named to stay out of the private addresses that are allowed.
var ec2MetadataV6 = netip.MustParseAddr("fd00:ec2::254")

// schemeHTTP is the scheme of a URL that is reached in the clear.
const schemeHTTP = "http"

type hostClass int

const (
	// hostNamed is a host given by name. what it resolves to is not looked at, here or in
	// go-containerregistry.
	hostNamed hostClass = iota
	hostPublic
	hostPrivate
	hostLoopback
	// hostForbidden is an address nothing a registry says may lead to: link-local (which holds the
	// instance metadata service of most clouds), unspecified or multicast, and any host that might be
	// an address in a spelling this cannot read.
	hostForbidden
)

// classifyHost sorts the host of a URL, without its port, by what kind of address it is.
func classifyHost(host string) hostClass {
	// the dialer ignores a zone, and a trailing dot does not make a name of an address
	host, _, _ = strings.Cut(host, "%")
	host = strings.TrimSuffix(host, ".")

	addr, err := netip.ParseAddr(host)
	if err != nil {
		// the resolver takes legacy spellings such as 127.1 or 0x7f000001, and the transport maps
		// full-width digits onto an address. neither is decoded here: no registry needs them
		if host == "" || !isASCII(host) || numericHost(host) {
			return hostForbidden
		}

		return hostNamed
	}

	// an IPv4-mapped address is sorted as the IPv4 address inside it, which is what gets dialed
	switch {
	case addr.IsUnspecified(), addr.IsLinkLocalUnicast(), addr.IsMulticast(), addr == ec2MetadataV6:
		return hostForbidden
	case addr.IsLoopback():
		return hostLoopback
	case addr.IsPrivate():
		return hostPrivate
	default:
		return hostPublic
	}
}

// onLoopback reports whether a registry is on the machine making the request, which is the only
// kind allowed to lead to a loopback address.
func onLoopback(host string) bool {
	return classifyHost(host) == hostLoopback || strings.EqualFold(strings.TrimSuffix(host, "."), "localhost")
}

// addressPolicy is what image.RegistryOptions.AllowPrivateAddresses permits a registry to lead to.
type addressPolicy struct {
	// allowHTTP is whether the caller asked for plain HTTP outright
	allowHTTP bool
}

// permits returns nil when a request made on behalf of origin, a request to the registry, may be
// sent to target, and otherwise an error wrapping ErrAddressNotAllowed that names no more of
// either than its host.
func (p addressPolicy) permits(origin, target *url.URL) error {
	switch target.Scheme {
	case "https":
	case schemeHTTP:
		// not a downgrade for a registry that is itself reached over http
		if origin.Scheme != schemeHTTP && !p.allowHTTP {
			return fmt.Errorf("%w: %q is reached over https and may not lead to %q over plain HTTP unless RegistryOptions.InsecureUseHTTP is set",
				ErrAddressNotAllowed, clip(origin.Host), clip(target.Host))
		}
	default:
		return fmt.Errorf("%w: %q leads to %q with the scheme %q", ErrAddressNotAllowed, clip(origin.Host), clip(target.Host), clip(target.Scheme))
	}

	// the registry's own host is where the caller chose to send requests
	if target.Hostname() == origin.Hostname() {
		return nil
	}

	switch classifyHost(target.Hostname()) {
	case hostForbidden:
		return fmt.Errorf("%w: %q leads to %q, which is a link-local, unspecified or multicast address, or one in a form that is not accepted",
			ErrAddressNotAllowed, clip(origin.Host), clip(target.Host))
	case hostLoopback:
		if !onLoopback(origin.Hostname()) {
			return fmt.Errorf("%w: %q is not on loopback and may not lead to the loopback address %q",
				ErrAddressNotAllowed, clip(origin.Host), clip(target.Host))
		}
	}

	return nil
}

// permitsRedirect returns nil when a redirect followed by a client may take a request that began at
// origin, made on behalf of the registry at registryHost (a host name, without its port), on to
// target, and otherwise an error wrapping ErrAddressNotAllowed that names no more of either than its
// host.
//
// it is what go-containerregistry's checkRedirectSSRF (as of v0.22.1) refuses, made a little stricter:
// a redirect to another host that is a private, loopback, link-local, unspecified or multicast
// address literal, the IPv6 instance metadata service, or a host that might be an address in a
// spelling classifyHost does not read. a loopback address is allowed to a registry on loopback, and a
// private one when allowPrivate is set. the scheme is not looked at, as it is not upstream.
func permitsRedirect(origin, target *url.URL, registryHost string, allowPrivate bool) error {
	host := target.Hostname()

	// the registry's own host is where the caller chose to send requests
	if strings.EqualFold(host, origin.Hostname()) || (registryHost != "" && strings.EqualFold(host, registryHost)) {
		return nil
	}

	switch classifyHost(host) {
	case hostForbidden:
		return fmt.Errorf("%w: %q redirected to %q, which is a link-local, unspecified or multicast address, or one in a form that is not accepted",
			ErrAddressNotAllowed, clip(origin.Host), clip(target.Host))
	case hostLoopback:
		if !onLoopback(registryHost) {
			return fmt.Errorf("%w: %q redirected to the loopback address %q, and the registry is not on loopback",
				ErrAddressNotAllowed, clip(origin.Host), clip(target.Host))
		}
	case hostPrivate:
		if !allowPrivate {
			return fmt.Errorf("%w: %q redirected to the private address %q, which RegistryOptions.AllowPrivateAddresses is not set to allow",
				ErrAddressNotAllowed, clip(origin.Host), clip(target.Host))
		}
	}

	return nil
}

// refusedAddress reports whether a host is one go-containerregistry turns away: anything but a
// name or a public address.
func refusedAddress(host string) bool {
	class := classifyHost(host)

	return class != hostNamed && class != hostPublic
}

// redirectRefusedUpstream reports whether go-containerregistry would refuse to follow a redirect
// of a request that began at origin to target (checkRedirectSSRF, as of v0.22.1): one to another
// host that is a loopback, private, link-local or unspecified address literal.
//
// this decides what the provider takes on, never what is allowed, so being wrong about upstream
// only ever leaves a redirect to be refused there as it is without the option.
func redirectRefusedUpstream(origin, target *url.URL) bool {
	return target.Hostname() != origin.Hostname() && refusedAddress(target.Hostname())
}

// realmRefusedUpstream reports whether go-containerregistry would refuse the realm of a bearer
// challenge answering a request to origin (validateRealmURL, as of v0.22.1): one that is http for a
// registry reached over https, or on another host and port that is such an address literal.
func realmRefusedUpstream(origin, realm *url.URL) bool {
	if realm.Scheme == schemeHTTP && origin.Scheme != schemeHTTP {
		return true
	}

	return realm.Host != origin.Host && refusedAddress(realm.Hostname())
}
