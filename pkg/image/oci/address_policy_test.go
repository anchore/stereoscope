package oci

import (
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_classifyHost(t *testing.T) {
	tests := map[string]hostClass{
		"registry.example.com":   hostNamed,
		"localhost":              hostNamed,
		"10.example.com":         hostNamed,
		"8.8.8.8":                hostPublic,
		"100.64.0.1":             hostPublic,
		"2001:4860:4860::8888":   hostPublic,
		"10.0.0.5":               hostPrivate,
		"172.16.0.1":             hostPrivate,
		"172.31.255.255":         hostPrivate,
		"192.168.1.1":            hostPrivate,
		"fd12:3456::1":           hostPrivate,
		"::ffff:10.0.0.5":        hostPrivate,
		"10.0.0.5.":              hostPrivate,
		"127.0.0.1":              hostLoopback,
		"127.8.8.8":              hostLoopback,
		"::1":                    hostLoopback,
		"::ffff:127.0.0.1":       hostLoopback,
		"169.254.169.254":        hostForbidden,
		"169.254.0.1":            hostForbidden,
		"::ffff:169.254.169.254": hostForbidden,
		"169.254.169.254.":       hostForbidden,
		"fe80::1":                hostForbidden,
		"169.254.169.254%eth0":   hostForbidden,
		"fe80::1%eth0":           hostForbidden,
		"febf::1":                hostForbidden,
		"fd00:ec2::254":          hostForbidden,
		"0.0.0.0":                hostForbidden,
		"::":                     hostForbidden,
		"224.0.0.1":              hostForbidden,
		"ff02::1":                hostForbidden,
		"":                       hostForbidden,
		// spellings the resolver or the transport would turn into an address
		"2852039166":      hostForbidden,
		"0xa9fea9fe":      hostForbidden,
		"127.1":           hostForbidden,
		"0177.0.0.1":      hostForbidden,
		"10.0.5":          hostForbidden,
		"１６９.254.169.254": hostForbidden,
	}

	for host, want := range tests {
		t.Run(host, func(t *testing.T) {
			assert.Equal(t, want, classifyHost(host))
		})
	}
}

func Test_addressPolicy_permits(t *testing.T) {
	tests := []struct {
		name      string
		origin    string
		target    string
		allowHTTP bool
		refused   bool
	}{
		{name: "private address", origin: "https://10.0.0.5:5050/v2/", target: "https://10.0.0.9:9000/blob"},
		{name: "private address from a public registry", origin: "https://registry.example.com/v2/", target: "https://192.168.1.9/blob"},
		{name: "unique local address", origin: "https://registry.example.com/v2/", target: "https://[fd12:3456::1]/blob"},
		{name: "public address", origin: "https://10.0.0.5/v2/", target: "https://8.8.8.8/blob"},
		{name: "name", origin: "https://10.0.0.5/v2/", target: "https://storage.example.com/blob"},
		{name: "another port of the registry", origin: "https://10.0.0.5:5050/v2/", target: "https://10.0.0.5/jwt/auth"},

		{name: "instance metadata service", origin: "https://10.0.0.5/v2/", target: "https://169.254.169.254/latest", refused: true},
		{name: "instance metadata service with plain HTTP allowed", origin: "http://10.0.0.5/v2/", target: "http://169.254.169.254/latest", allowHTTP: true, refused: true},
		{name: "link-local", origin: "https://10.0.0.5/v2/", target: "https://169.254.1.1/blob", refused: true},
		{name: "link-local IPv6", origin: "https://10.0.0.5/v2/", target: "https://[fe80::1]/blob", refused: true},
		{name: "link-local IPv6 with a zone", origin: "https://10.0.0.5/v2/", target: "https://[fe80::1%25eth0]/blob", refused: true},
		{name: "IPv6 instance metadata service", origin: "https://10.0.0.5/v2/", target: "https://[fd00:ec2::254]/latest", refused: true},
		{name: "IPv4-mapped instance metadata service", origin: "https://10.0.0.5/v2/", target: "https://[::ffff:169.254.169.254]/latest", refused: true},
		{name: "unspecified", origin: "https://10.0.0.5/v2/", target: "https://0.0.0.0/blob", refused: true},
		{name: "multicast", origin: "https://10.0.0.5/v2/", target: "https://224.0.0.1/blob", refused: true},
		{name: "decimal address", origin: "https://10.0.0.5/v2/", target: "https://2852039166/latest", refused: true},
		{name: "short address", origin: "https://10.0.0.5/v2/", target: "https://127.1/blob", refused: true},

		{name: "loopback from a private registry", origin: "https://10.0.0.5/v2/", target: "https://127.0.0.1:9000/blob", refused: true},
		{name: "loopback from a named registry", origin: "https://registry.example.com/v2/", target: "https://[::1]:9000/blob", refused: true},
		{name: "loopback from a loopback registry", origin: "https://127.0.0.1:5000/v2/", target: "https://127.0.0.2:9000/blob"},
		{name: "loopback from an IPv6 loopback registry", origin: "https://[::1]:5000/v2/", target: "https://127.0.0.1:9000/blob"},
		{name: "loopback from a registry named localhost", origin: "https://localhost:5000/v2/", target: "https://127.0.0.1:9000/blob"},
		{name: "link-local from a loopback registry", origin: "https://127.0.0.1:5000/v2/", target: "https://169.254.169.254/latest", refused: true},

		{name: "http from https", origin: "https://10.0.0.5/v2/", target: "http://10.0.0.9/blob", refused: true},
		{name: "http from https to a name", origin: "https://10.0.0.5/v2/", target: "http://storage.example.com/blob", refused: true},
		{name: "http from https to the registry itself", origin: "https://10.0.0.5/v2/", target: "http://10.0.0.5/blob", refused: true},
		{name: "http from https with plain HTTP allowed", origin: "https://10.0.0.5/v2/", target: "http://10.0.0.9/blob", allowHTTP: true},
		{name: "http from http", origin: "http://10.0.0.5/v2/", target: "http://10.0.0.9/blob"},
		{name: "https from http", origin: "http://10.0.0.5/v2/", target: "https://10.0.0.9/blob"},
		{name: "another scheme", origin: "https://10.0.0.5/v2/", target: "ftp://10.0.0.9/blob", allowHTTP: true, refused: true},
		{name: "no scheme", origin: "https://10.0.0.5/v2/", target: "//10.0.0.9/blob", allowHTTP: true, refused: true},

		// wherever the caller sent the first request is theirs to choose
		{name: "the registry's own link-local host", origin: "https://169.254.10.10:5000/v2/", target: "https://169.254.10.10:9000/blob"},
		{name: "the registry's own loopback host", origin: "https://127.0.0.1:5000/v2/", target: "https://127.0.0.1:9000/blob"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			origin, err := url.Parse(tt.origin)
			require.NoError(t, err)
			target, err := url.Parse(tt.target)
			require.NoError(t, err)

			err = addressPolicy{allowHTTP: tt.allowHTTP}.permits(origin, target)
			if tt.refused {
				require.ErrorIs(t, err, ErrAddressNotAllowed)
				return
			}
			require.NoError(t, err)
		})
	}
}

// what the provider takes on has to be no wider than what go-containerregistry refuses, and is
// checked against its own messages in Test_AllowPrivateAddresses. these are the edges of it.
func Test_refusedUpstream(t *testing.T) {
	parse := func(raw string) *url.URL {
		u, err := url.Parse(raw)
		require.NoError(t, err)
		return u
	}

	registry := parse("https://10.0.0.5:5050/v2/")

	assert.True(t, redirectRefusedUpstream(registry, parse("https://10.0.0.9/blob")))
	assert.True(t, redirectRefusedUpstream(registry, parse("https://169.254.169.254/latest")))
	assert.False(t, redirectRefusedUpstream(registry, parse("https://10.0.0.5:9000/blob")), "the same host on another port")
	assert.False(t, redirectRefusedUpstream(registry, parse("https://storage.example.com/blob")))
	assert.False(t, redirectRefusedUpstream(registry, parse("https://8.8.8.8/blob")))

	assert.True(t, realmRefusedUpstream(registry, parse("https://10.0.0.5/jwt/auth")), "the same host on another port")
	assert.True(t, realmRefusedUpstream(registry, parse("https://10.0.0.7/token")))
	assert.True(t, realmRefusedUpstream(registry, parse("http://tokens.example.com/token")), "http for an https registry")
	assert.True(t, realmRefusedUpstream(registry, parse("http://10.0.0.5:5050/token")), "http for an https registry, on its own host")
	assert.False(t, realmRefusedUpstream(registry, parse("https://10.0.0.5:5050/token")))
	assert.False(t, realmRefusedUpstream(registry, parse("https://tokens.example.com/token")))
	assert.False(t, realmRefusedUpstream(parse("http://10.0.0.5:5050/v2/"), parse("http://tokens.example.com/token")))
}
