package image

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/docker/go-connections/tlsconfig"
	"github.com/google/go-containerregistry/pkg/authn"

	"github.com/anchore/stereoscope/internal/log"
)

// RegistryOptions for the OCI registry provider and containerd provider.
// If no specific Credential is found in the RegistryCredentials, will check
// for Keychain, and barring that will use Default Keychain (unless DisableDefaultKeychain is set).
type RegistryOptions struct {
	InsecureSkipTLSVerify bool
	InsecureUseHTTP       bool
	Credentials           []RegistryCredentials
	Keychain              authn.Keychain

	// CAFileOrDir is a PEM file, or a directory whose *.crt, *.pem and *.cert files are PEM, holding
	// certificate authorities to trust in addition to the system roots. It is not read when
	// InsecureSkipTLSVerify is set.
	//
	// The OCI registry provider fails a pull when this, or a client certificate or key in the
	// Credentials selected for the registry, cannot be loaded. With InsecureUseHTTP set it logs a
	// warning and carries on without them instead, since they may never be used.
	CAFileOrDir string

	// RequireHTTPS makes the OCI registry provider refuse to send any request that is not https, and
	// fail with an error wrapping oci.ErrHTTPSRequired instead. It is off by default.
	//
	// It exists because plain HTTP is not only used when InsecureUseHTTP asks for it.
	// go-containerregistry takes a registry on a loopback, private (10/8, 172.16/12, 192.168/16) or
	// .local address, or named localhost with a port, to be one that may speak plain HTTP, and for
	// those it tries http beside https and uses whichever answers. A caller that set nothing insecure
	// and expects a verified TLS connection therefore has its credentials sent in the clear to such
	// a registry whenever the https attempt fails, which anyone able to interfere with that attempt
	// can arrange. A caller that must never do that sets this.
	//
	// It covers every request made on the registry's behalf, not only those to the registry: the
	// ping and token exchange, a redirect to blob storage (an https registry redirecting to http is
	// refused), a foreign layer URL from a manifest, and a resumed blob. A refused request never
	// opens a connection. A registry on a private address is still reached over https.
	//
	// InsecureUseHTTP is its opposite, and setting both is an error rather than one of them winning.
	// To allow plain HTTP again, unset this. See oci.ErrHTTPSRequired for what finding that error
	// does and does not say about the registry.
	RequireHTTPS bool

	// AllowPrivateAddresses lets the OCI registry provider follow a registry to a private address
	// that go-containerregistry refuses. It is off by default.
	//
	// go-containerregistry will not let a registry send it to an IP address literal that is loopback,
	// private, link-local or unspecified, unless that is the registry's own host: not by a redirect
	// (a registry handing a blob to object storage at 10.0.0.9, say), and not as the realm of a
	// bearer challenge (a registry at 10.0.0.5:5050 whose token service is https://10.0.0.5/jwt/auth).
	// That protects a caller pointed at a registry somebody else chose from being made to send
	// requests into its own network. It also breaks registries that live in a data center and are
	// addressed by IP, which whoever runs the caller can say is expected by setting this.
	//
	// With it set, a redirect of a GET or HEAD, and the realm of a bearer challenge, may name:
	//   - a private address (10/8, 172.16/12, 192.168/16, fc00::/7);
	//   - a loopback address, only when the registry itself is on loopback or named localhost.
	//
	// They may never name a link-local address (169.254/16, which holds the instance metadata
	// service of most clouds, and fe80::/10), fd00:ec2::254, a multicast or unspecified address, or
	// an address written in a form that cannot be told apart from one of those. Those stay refused,
	// as does everything else go-containerregistry refuses, and a host given by name is treated as it
	// is without this option, whatever it resolves to.
	//
	// Set or not, every redirect a request to the registry follows is held to these rules, with
	// private addresses refused unless this is set. That includes the unauthenticated GET /v2/ ping
	// go-containerregistry sends before anything else, whose redirects it follows without any check
	// of its own.
	//
	// A redirect to a private address is followed for at most 10 hops, each held to the same rule,
	// and none of them is sent the Authorization header of the request that was redirected. When a
	// bearer realm is on a private address the provider performs the token exchange itself: the
	// credentials selected for the registry go to that realm, as the protocol has it, and nowhere
	// else. Requests with a body are not authenticated this way, so the option serves reads, and a
	// failed token request is not retried by RetryAttempts.
	//
	// Plain HTTP is not widened by it. A redirect or realm that is http, for a registry reached over
	// https, is followed only when InsecureUseHTTP is set as well, and never with RequireHTTPS.
	//
	// It does not cover a foreign layer URL in a manifest or the Link header of a tag listing, which
	// go-containerregistry checks without making a request that could be answered for it.
	AllowPrivateAddresses bool

	// DisableBlobResume turns off resuming a registry blob download from where it stopped when the
	// connection drops partway through, so the layer fails outright instead. Resuming is on by
	// default, and applies to the OCI registry provider only. It also turns off what comes with it:
	// a read that receives nothing for two minutes is treated as a drop, and the first resume of a
	// pull pings and authenticates against the registry again.
	//
	// The idle clock is the part worth knowing, since it is the one piece that changes a pull which
	// previously only ran slowly: a registry that pauses longer than that mid-blob is reopened rather
	// than waited on. One that then ignores the range costs a re-download of what had already
	// arrived, and one that refuses it outright (a 416, say) fails the layer where waiting would have
	// finished it. Two minutes is picked to sit well above a pull-through cache filling from upstream.
	//
	// Note that this is a Go API only: syft, grype and anchorectl would each need to plumb a config
	// key through before an operator meeting such a registry could reach it.
	DisableBlobResume bool

	// DisableDefaultKeychain stops the OCI registry provider from falling back to
	// authn.DefaultKeychain when neither Credentials nor Keychain yields an authenticator for the
	// registry, and has it connect anonymously instead. The default keychain reads the docker and
	// podman config files of the current user (found through $HOME, $DOCKER_CONFIG, $XDG_CONFIG_HOME,
	// $XDG_RUNTIME_DIR and $REGISTRY_AUTH_FILE) and runs any credential helper they name, which a
	// caller that must only ever present the credentials it was handed cannot allow.
	//
	// It does not make credentials mandatory. A Credentials entry that yields no authenticator (a
	// username without a password, say) is skipped rather than rejected, as it is without this
	// option, so the call may still be anonymous. An explicit Keychain is always consulted.
	DisableDefaultKeychain bool

	// RetryAttempts is how many times in total the OCI registry provider sends a registry request
	// that fails. 1 means a request is never retried. Zero or less means 3 when RetryBackoff is set.
	//
	// With both RetryAttempts and RetryBackoff at zero or less, retrying is left to
	// go-containerregistry, as it was before either existed: 3 attempts, one second and then three
	// apart, of a request that fails on a dropped connection or a TLS handshake timeout, or is
	// answered 408, 429, 499, 500, 502, 503, 504 or 522. It does not retry a request that timed out
	// connecting or waiting for response headers, a wait cannot be interrupted, and nothing is logged.
	//
	// Setting either one hands the retry to the provider instead, with go-containerregistry's
	// switched off so that attempts are not multiplied. It retries the same failures, and also a
	// request that ran into DialTimeout or ResponseHeaderTimeout (any network timeout that is not the
	// context's own deadline). Cancelling the context, or reaching its deadline, ends a wait at once
	// and no further attempt is made. Each retry is logged at debug level.
	//
	// The retry covers every request up to the point its response headers arrive: the registry
	// ping, the token exchange, manifests, and the start of each blob. A blob that drops mid-stream
	// is not retried but resumed, on a budget of its own that DisableBlobResume turns off, and the
	// requests a resume makes are not retried here. A request with a body that cannot be sent again
	// is never retried, which no request of a pull has.
	//
	// oci.RegistryTransport always retries this second way, having no go-containerregistry retry to
	// fall back on, so there both fields unset means 3 attempts, one second and then three apart.
	RetryAttempts int

	// RetryBackoff is the wait before the first retry of a registry request. Each later wait is three
	// times the one before it, up to a tenth is added to each at random, and no single wait is longer
	// than one minute. Zero or less means one second when RetryAttempts is set. See RetryAttempts for
	// what is retried, and for what leaving both unset means.
	//
	// At the default backoff, 5 attempts wait about 40 seconds in total, and each attempt after that
	// adds a minute.
	RetryBackoff time.Duration

	// DialTimeout bounds establishing a connection to the registry. It is applied on top of the
	// dialer inherited from http.DefaultTransport, which has a timeout of its own (30 seconds unless
	// the process changed it), so it can shorten that but not extend it. Zero or less leaves the
	// inherited behavior alone.
	//
	// It wraps the transport's DialContext, and its DialTLSContext when the process set one (which
	// then covers the TLS handshake as well, since that function performs it). A process that set
	// only the deprecated Dial or DialTLS on http.DefaultTransport keeps that dialer and gets no
	// bound from this, as neither takes a context.
	//
	// A request that runs into it is retried when RetryAttempts or RetryBackoff is set, and not
	// otherwise.
	DialTimeout time.Duration

	// TLSHandshakeTimeout bounds the TLS handshake with the registry. Zero or less keeps the value
	// inherited from http.DefaultTransport (10 seconds unless the process changed it). It does not
	// apply to a connection made by a DialTLSContext or DialTLS the process set on
	// http.DefaultTransport, which perform the handshake themselves.
	//
	// A request that runs into it is retried, whether or not RetryAttempts or RetryBackoff is set.
	TLSHandshakeTimeout time.Duration

	// ResponseHeaderTimeout bounds the wait for a registry to start answering once a request has been
	// sent. It does not limit how long a response body takes to read, so it is safe for large blobs.
	// Zero or less keeps the value inherited from http.DefaultTransport, which by default is no limit,
	// leaving only the context to end a request the registry never answers.
	//
	// A request that runs into it is retried when RetryAttempts or RetryBackoff is set, and not
	// otherwise.
	//
	// The requests that resume a dropped blob share the transport, so each of them is held to the
	// shorter of this and the two minutes a resume allows for a response. They are not retried here:
	// one that goes unanswered counts against the resume's own budget.
	ResponseHeaderTimeout time.Duration
}

type credentialSelection struct {
	credentials RegistryCredentials
	index       int
}

func (r RegistryOptions) selectMostSpecificCredentials(registry string) []credentialSelection {
	var selection []credentialSelection
	for idx, credentials := range r.Credentials {
		if !credentials.canBeUsedWithRegistry(registry) {
			continue
		}

		selection = append(selection, credentialSelection{
			credentials: credentials,
			index:       idx,
		})
	}

	sort.Slice(selection, func(i, j int) bool {
		iHasAuthority := selection[i].credentials.hasAuthoritySpecified()
		jHasAuthority := selection[j].credentials.hasAuthoritySpecified()
		if iHasAuthority && jHasAuthority {
			return selection[i].index < selection[j].index
		}
		if iHasAuthority && !jHasAuthority {
			return true
		}

		if jHasAuthority && !iHasAuthority {
			return false
		}

		return false
	})

	return selection
}

// Authenticator selects the credentials used to authenticate with a registry. Returns an authn.Authenticator
// object capable for handling high level credentials for the registry.
func (r RegistryOptions) Authenticator(registry string) authn.Authenticator {
	var authenticator authn.Authenticator
	for _, selection := range r.selectMostSpecificCredentials(registry) {
		authenticator = selection.credentials.authenticator()

		if authenticator != nil {
			log.Tracef("using registry credentials from config index %d", selection.index+1)
			break
		}
	}

	return authenticator
}

// TLSConfig selects the tls.Config object for handling TLS authentication with a registry.
func (r RegistryOptions) TLSConfig(registry string) (*tls.Config, error) {
	if r.InsecureSkipTLSVerify {
		log.Debugf("TLS verification is disabled for registry %q", registry)
	}

	tlsOptions := r.tlsOptions(registry)

	if tlsOptions == nil {
		tlsOptions = &tlsconfig.Options{
			InsecureSkipVerify: r.InsecureSkipTLSVerify,
		}
	}

	// note: tlsOptions allows for CAFile, however, this doesn't allow us to provide possibly multiple CA certs
	// to the underlying root pool. In order to support this we need to do the work to load the certs ourselves.
	tlsConfig, err := tlsconfig.Client(*tlsOptions)
	if err != nil {
		return nil, fmt.Errorf("unable to configure TLS client config: %w", err)
	}

	if !r.InsecureSkipTLSVerify && r.CAFileOrDir != "" {
		fi, err := os.Stat(r.CAFileOrDir)
		if err != nil {
			return nil, fmt.Errorf("unable to stat %q: %w", r.CAFileOrDir, err)
		}
		// load all the files in the directory as CA certs
		rootCAs := tlsConfig.RootCAs
		if rootCAs == nil {
			rootCAs, err = x509.SystemCertPool()
			if err != nil {
				log.Warnf("unable to load system cert pool: %w", err)
				rootCAs = x509.NewCertPool()
			}
		}

		var files []string
		if fi.IsDir() {
			// glob all *.crt, *.pem, and *.cert files within the dir itself. io/fs patterns are
			// slash-separated and relative, so a host path (absolute, or with windows separators)
			// never matches against os.DirFS(".")
			matches, err := doublestar.Glob(os.DirFS(r.CAFileOrDir), "*.{crt,pem,cert}")
			if err != nil {
				return nil, fmt.Errorf("unable to find certs in %q: %w", r.CAFileOrDir, err)
			}
			for _, m := range matches {
				files = append(files, filepath.Join(r.CAFileOrDir, m))
			}
		} else {
			files = []string{r.CAFileOrDir}
		}

		for _, certFile := range files {
			log.Tracef("loading CA certificate from %q", certFile)
			pem, err := os.ReadFile(certFile)
			if err != nil {
				return nil, fmt.Errorf("could not read CA certificate %q: %w", certFile, err)
			}
			if !rootCAs.AppendCertsFromPEM(pem) {
				return nil, fmt.Errorf("failed to append certificates from PEM file: %q", certFile)
			}
		}

		tlsConfig.RootCAs = rootCAs
	}

	return tlsConfig, nil
}

// tlsOptions selects the tlsconfig.Options object for handling TLS authentication with a registry. Note: this will
// not consider the CAFileOrDir option, as that is handled by TLSConfig.
func (r RegistryOptions) tlsOptions(registry string) *tlsconfig.Options {
	var options *tlsconfig.Options
	for _, selection := range r.selectMostSpecificCredentials(registry) {
		c := selection.credentials
		if c.ClientCert != "" || c.ClientKey != "" {
			options = &tlsconfig.Options{
				InsecureSkipVerify: r.InsecureSkipTLSVerify,
				CertFile:           c.ClientCert,
				KeyFile:            c.ClientKey,
			}
		}

		if options != nil {
			log.Tracef("using custom TLS credentials from config index %d", selection.index+1)
			break
		}
	}

	if r.InsecureSkipTLSVerify && options == nil {
		options = &tlsconfig.Options{
			InsecureSkipVerify: r.InsecureSkipTLSVerify,
		}
	}

	return options
}
