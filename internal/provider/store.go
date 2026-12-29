package provider

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/chainguard-dev/terraform-provider-imagetest/internal/dockerauth"
	"github.com/chainguard-dev/terraform-provider-imagetest/internal/entrypoint"
	"github.com/chainguard-dev/terraform-provider-imagetest/internal/registrytransport"
	"github.com/chainguard-dev/terraform-provider-imagetest/internal/sshhost"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/partial"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"golang.org/x/net/idna"
	"golang.org/x/oauth2"
)

// ProviderStore manages the global runtime state of the provider. The provider
// uses this to look up the defined relationships between resources, and manage
// shared external state.
type ProviderStore struct {
	// test execution configuration
	skipAll      bool
	includeTests map[string]string
	excludeTests map[string]string
	// providerResourceData stores the data for the provider resource.
	// TODO: there's probably a way to do this without passing around the whole
	// model
	providerResourceData ImageTestProviderModel
	repo                 name.Repository
	extraRepos           []name.Repository
	ropts                []remote.Option
	keychain             authn.Keychain // ropts's keychain, which load_images_over_ssh reads with too, see newRegistryOptions
	entrypointLayers     map[string][]v1.Layer
	logsDirectory        string // Base directory for test logs
}

// sharedGoogleKeychain is every provider store's Google keychain. Like
// google.Keychain, it resolves once per process, so provider aliases share
// one credential and its refreshes instead of each running gcloud.
var sharedGoogleKeychain = &googleKeychain{}

// newStoreKeychain is the keychain a provider store reads registries with.
func newStoreKeychain() authn.Keychain { return providerKeychain(sharedGoogleKeychain) }

// NewProviderStore makes a provider store. ctx bounds only the entrypoint
// read it makes: the store's registry options carry no context, since each
// resource adds its own request's.
func NewProviderStore(ctx context.Context, repo name.Repository) (*ProviderStore, error) {
	return newProviderStore(ctx, repo, newStoreKeychain())
}

// newProviderStore is NewProviderStore reading registries with kc.
func newProviderStore(ctx context.Context, repo name.Repository, kc authn.Keychain) (*ProviderStore, error) {
	ropts := newRegistryOptions(kc)

	pusher, err := remote.NewPusher(ropts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create pusher: %w", err)
	}
	ropts = append(ropts, remote.Reuse(pusher))

	puller, err := remote.NewPuller(ropts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create puller: %w", err)
	}
	ropts = append(ropts, remote.Reuse(puller))

	// A copy with ctx: the store keeps ropts without it.
	el, err := getEntrypointLayers(append(slices.Clip(ropts), remote.WithContext(ctx))...)
	if err != nil {
		// net/http's *url.Error quotes a refused redirect's destination
		// whole, a signed URL's signature included.
		return nil, registrytransport.RedactURLQueries(fmt.Errorf("failed to get entrypoint layers: %w", err))
	}

	// ropts is clipped, so a resource appending its own option gets a copy
	// instead of writing into the array every resource shares.
	return &ProviderStore{
		excludeTests:     make(map[string]string),
		includeTests:     make(map[string]string),
		repo:             repo,
		ropts:            slices.Clip(ropts),
		keychain:         kc,
		entrypointLayers: el,
	}, nil
}

func (s *ProviderStore) Encode(components ...string) (string, error) {
	hasher := sha256.New()
	for _, component := range components {
		_, err := hasher.Write([]byte(component))
		if err != nil {
			return "", err
		}
	}
	hashed := hasher.Sum(nil)

	hashint := new(big.Int).SetBytes(hashed)
	// truncate it to some reasonable length, knowing these will mostly be used
	// as suffixes and prefixes and conflict is unlikely
	return hashint.Text(36)[:5], nil
}

// userAgent is the user agent of every registry request the provider sends.
const userAgent = "terraform-provider-imagetest"

// registryTransport carries every request of the shared pusher and puller.
// It sends plain HTTP only to a loopback address (see registrytransport.New),
// so bundling, publishing and test image reads never send a registry
// credential in the clear, and it has the checks a load's reads have
// (sshhost.GuardTransport): a token exchange's body, an OAuth token
// request's refresh token say, never follows a redirect to another origin
// (a blob upload's body may follow a 307 or 308 to an object store), and
// an error response that can repeat a signed URL's query or a credential
// has its body withheld.
var registryTransport = sshhost.GuardTransport(registrytransport.New())

// newRegistryOptions are the provider's registry options before the shared
// pusher and puller are added: its keychain, user agent and transport. The ssh
// driver's load_images_over_ssh reads with the same keychain and user agent
// (sshhost.Registry), but not through the shared puller: a load holds a
// pull slot for each layer's whole transfer, at the SSH tunnel's speed, and
// the shared puller has one small set of slots for the whole provider, so
// loads through it would stall every other registry read.
func newRegistryOptions(kc authn.Keychain) []remote.Option {
	return []remote.Option{
		remote.WithAuthFromKeychain(kc),
		remote.WithUserAgent(userAgent),
		remote.WithTransport(registryTransport),
	}
}

// googleTokenTimeout bounds each OAuth token request googleKC sends, the
// first and every refresh (see providerKeychain).
const googleTokenTimeout = time.Minute

// providerKeychain tries googleKC first, then Docker's config
// (dockerauth.Keychain, which runs a credential helper, such as ECR's,
// under the caller's context and kills it when that ends). googleKC is
// a googleKeychain outside tests. It builds its credential source once per
// process, with the context of the first read it serves, and refreshes
// tokens with that context for the rest of the process. That context can be
// one Terraform request's, or one ssh load's, which ends long before the
// process does: the first token refresh after it ends would then fail every
// Google registry read and push. So googleKC gets the context without its
// cancellation or deadline (see detachedKeychain), which no token request
// then has either, so each is bounded another way:
//   - The context carries an HTTP client with googleTokenTimeout as
//     oauth2.HTTPClient, which the OAuth token sources send with, so a
//     stalled token endpoint fails the token request. googleKeychain
//     gives each gcloud run a timeout of its own.
//   - A caller waits for a resolve, and for a token (detachedAuth), only
//     until its own context ends, whatever googleKC does meanwhile, so a
//     stall can't outlast the apply or the ssh setup step waiting on it.
func providerKeychain(googleKC authn.Keychain) authn.Keychain {
	return authn.NewMultiKeychain(detachedKeychain{googleKC}, dockerauth.Keychain)
}

// detachedKeychain resolves with kc under the caller's context minus its
// cancellation and deadline, with a bounded token client, and returns
// once the caller's context ends (see providerKeychain).
type detachedKeychain struct{ kc authn.Keychain }

func (d detachedKeychain) Resolve(r authn.Resource) (authn.Authenticator, error) {
	return d.ResolveContext(context.Background(), r)
}

func (d detachedKeychain) ResolveContext(ctx context.Context, r authn.Resource) (authn.Authenticator, error) {
	dctx := context.WithoutCancel(ctx)
	if _, ok := ctx.Value(oauth2.HTTPClient).(*http.Client); !ok {
		dctx = context.WithValue(dctx, oauth2.HTTPClient, &http.Client{Timeout: googleTokenTimeout})
	}
	auth, err := untilDone(ctx, func() (authn.Authenticator, error) { return authn.Resolve(dctx, d.kc, r) })
	if err != nil || auth == authn.Anonymous {
		// Anonymous as it is: go-containerregistry compares with it.
		return auth, err
	}
	return detachedAuth{auth}, nil
}

// detachedAuth is an authenticator from googleKC. Its token refreshes run
// under the context googleKC kept, so a caller waits for one only until
// its own context ends (see providerKeychain).
type detachedAuth struct{ auth authn.Authenticator }

func (d detachedAuth) Authorization() (*authn.AuthConfig, error) {
	return d.AuthorizationContext(context.Background())
}

func (d detachedAuth) AuthorizationContext(ctx context.Context) (*authn.AuthConfig, error) {
	return untilDone(ctx, func() (*authn.AuthConfig, error) { return authn.Authorization(ctx, d.auth) })
}

// untilDone returns f's results, or ctx's error once ctx ends, whichever
// comes first. f keeps running after that, and its results are dropped.
func untilDone[T any](ctx context.Context, f func() (T, error)) (T, error) {
	type result struct {
		v   T
		err error
	}
	done := make(chan result, 1)
	go func() {
		v, err := f()
		done <- result{v, err}
	}()
	select {
	case r := <-done:
		return r.v, r.err
	case <-ctx.Done():
		var zero T
		return zero, context.Cause(ctx)
	}
}

func getEntrypointLayers(opts ...remote.Option) (map[string][]v1.Layer, error) {
	rawRef := entrypoint.ImageRef
	// Allow for runtimes to override
	if o := os.Getenv("IMAGETEST_ENTRYPOINT_REF"); o != "" {
		rawRef = o
	}

	eref, err := name.ParseReference(rawRef)
	if err != nil {
		return nil, fmt.Errorf("failed to parse entrypoint reference: %w", err)
	}

	eidx, err := remote.Index(eref, opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to get entrypoint index: %w", err)
	}

	emfst, err := eidx.IndexManifest()
	if err != nil {
		return nil, fmt.Errorf("failed to get entrypoint index manifest: %w", err)
	}
	players := make(map[string][]v1.Layer)
	for _, m := range emfst.Manifests {
		img, err := eidx.Image(m.Digest)
		if err != nil {
			return nil, fmt.Errorf("failed to load entrypoint image: %w", err)
		}

		l, err := img.Layers()
		if err != nil {
			return nil, fmt.Errorf("failed to get entrypoint layers: %w", err)
		}

		fl, err := filterEntrypointLayers(l)
		if err != nil {
			return nil, fmt.Errorf("failed to filter entrypoint layers for %s: %w", m.Platform, err)
		}

		// Read each layer's diff ID now: it comes from the image's config,
		// which the image keeps, so appending the layers later reads
		// nothing under Configure's context (see entrypointLayersUnder).
		for _, l := range fl {
			if _, err := l.DiffID(); err != nil {
				return nil, fmt.Errorf("failed to get entrypoint layer diff ID for %s: %w", m.Platform, err)
			}
		}

		// Each layer keeps its descriptor from the child manifest Configure
		// verified, so a later read opens the same bytes without reading
		// the index or the child again (see contextLayer).
		mf, err := img.Manifest()
		if err != nil {
			return nil, fmt.Errorf("failed to get entrypoint manifest for %s: %w", m.Platform, err)
		}
		for i, l := range fl {
			ml, ok := l.(*remote.MountableLayer)
			if !ok {
				continue
			}
			d, err := l.Digest()
			if err != nil {
				return nil, fmt.Errorf("failed to get entrypoint layer digest for %s: %w", m.Platform, err)
			}
			j := slices.IndexFunc(mf.Layers, func(ld v1.Descriptor) bool { return ld.Digest == d })
			if j < 0 {
				return nil, fmt.Errorf("entrypoint layer %s is not in its manifest for %s", d, m.Platform)
			}
			fl[i] = &entrypointLayer{MountableLayer: ml, desc: mf.Layers[j]}
		}

		players[m.Platform.Architecture] = fl
	}

	if len(players) == 0 {
		return nil, fmt.Errorf("no entrypoint layers found")
	}

	return players, nil
}

// entrypointLayersUnder returns the stored entrypoint layers with their blob
// reads under ctx. A remote layer reads its blob with the context it was
// made with, Configure's, which has ended by the time a test pushes an image
// with the layers to a registry that has no copy of them. Each layer keeps
// its digest, diff ID, size and media type, read during Configure, and stays
// a remote.MountableLayer, so a push to the entrypoint's registry still
// mounts it instead of uploading it. A read opens the bytes from the layer's
// descriptor in the manifest Configure verified (see contextLayer).
func entrypointLayersUnder(ctx context.Context, layers []v1.Layer, kc authn.Keychain) []v1.Layer {
	out := make([]v1.Layer, 0, len(layers))
	for _, l := range layers {
		el, ok := l.(*entrypointLayer)
		if !ok {
			out = append(out, l)
			continue
		}
		out = append(out, &remote.MountableLayer{
			Layer:     &contextLayer{Layer: el.Layer, repo: el.Reference.Context(), desc: el.desc, ctx: ctx, kc: kc},
			Reference: el.Reference,
		})
	}
	return out
}

// entrypointLayer is a stored entrypoint layer with its descriptor from the
// child manifest Configure verified. go-containerregistry mounts only a
// *remote.MountableLayer, which this embeds but is not, so a push takes the
// layers from entrypointLayersUnder, which wraps each in one.
type entrypointLayer struct {
	*remote.MountableLayer
	desc v1.Descriptor
}

// contextLayer is a stored entrypoint layer that opens its blob under ctx,
// the reading resource's context, from desc, its
// descriptor in the manifest Configure verified, as go-containerregistry
// opened it then:
//   - bytes the descriptor carries inline (data), checked against its
//     digest and size, with no request;
//   - otherwise the blob from repo by its digest, held to the descriptor's
//     size and digest, and if that fails, each of the descriptor's urls in
//     turn, with go-containerregistry's checks (see openForeignLayer). As
//     go-containerregistry reads them, with repo's credentials (from kc)
//     on a request to repo's registry and none on any other origin.
//
// Neither the index nor the child manifest is read again, so a tag that
// moved on, an index the registry pruned since, or a child it served only
// inside that index don't matter. Each read opens the blob afresh, so a
// failed read (a cancelled context, a registry error) isn't kept for the
// retry go-containerregistry makes, or for a redirected upload's GetBody.
type contextLayer struct {
	v1.Layer
	repo name.Repository
	desc v1.Descriptor
	ctx  context.Context
	kc   authn.Keychain
}

// openBlob opens the layer's compressed bytes, verified against desc.
//
// The registry's blob and each descriptor URL are read as
// go-containerregistry reads them during Configure: through repo's
// registry transport with its pull credentials (registryAuthTransport),
// which sends them only on a request to repo's registry, at every
// redirect too. If that transport can't be had, because the registry is
// down or refuses the handshake, the URLs are still tried, with no
// credentials (registryReadTransport), so an object store that can serve
// the bytes isn't skipped; a URL that needs the registry's credentials
// fails then as it would anyway.
func (l *contextLayer) openBlob() (io.ReadCloser, error) {
	d := l.desc
	if d.Data != nil {
		if err := checkInline(d); err != nil {
			return nil, err
		}
		return io.NopCloser(bytes.NewReader(d.Data)), nil
	}
	var errs []error
	rt, err := l.registryAuthTransport()
	if err != nil {
		errs = append(errs, err)
		rt = registryReadTransport
	} else {
		rc, err := l.openRegistryBlob(rt)
		if err == nil {
			return rc, nil
		}
		errs = append(errs, err)
	}
	insecure := l.repo.Scheme() == "http"
	for _, u := range d.URLs {
		rc, err := openForeignLayer(l.ctx, rt, u, d, insecure)
		if err == nil {
			return rc, nil
		}
		errs = append(errs, err)
	}
	return nil, errors.Join(errs...)
}

// registryReadTransport is the transport go-containerregistry reads a
// layer through with the provider's registry options (remote.makeOptions):
// registryTransport, retried with remote's default backoff on its default
// retryable statuses and errors (retryableRead), with the provider's user agent.
// An entrypoint layer's reads go through it, with the registry's
// credentials added for the registry (registryAuthTransport).
var registryReadTransport = transport.NewUserAgent(
	transport.NewRetry(registryTransport,
		transport.WithRetryPredicate(retryableRead),
		transport.WithRetryBackoff(remote.Backoff{Duration: time.Second, Factor: 3, Jitter: 0.1, Steps: 3}),
		transport.WithRetryStatusCodes(http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusInternalServerError,
			http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout, 499, 522)),
	userAgent)

// openRegistryBlob opens the layer's blob from repo by its digest through
// rt, as go-containerregistry's fetcher does, and holds the response to the
// descriptor: a 200 whose Content-Length, when the registry sends one, is
// the descriptor's size, so a short error document served with a 200 fails
// here and the descriptor's urls are tried; and bytes, chunked ones too,
// that match its size and digest (verifiedBlob).
func (l *contextLayer) openRegistryBlob(rt http.RoundTripper) (io.ReadCloser, error) {
	d := l.desc
	u := url.URL{
		Scheme: l.repo.Scheme(),
		Host:   l.repo.RegistryStr(),
		Path:   fmt.Sprintf("/v2/%s/blobs/%s", l.repo.RepositoryStr(), d.Digest),
	}
	req, err := http.NewRequestWithContext(l.ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("entrypoint layer %s from %s: %w", d.Digest, l.repo.RegistryStr(), err)
	}
	resp, err := (&http.Client{Transport: rt, CheckRedirect: checkBlobRedirect}).Do(req)
	if err != nil {
		return nil, registrytransport.RedactURLQueries(fmt.Errorf("entrypoint layer %s from %s: %w", d.Digest, l.repo.RegistryStr(), err))
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("entrypoint layer %s from %s: unexpected status %s", d.Digest, l.repo.RegistryStr(), statusText(resp.StatusCode))
	}
	if resp.ContentLength >= 0 && resp.ContentLength != d.Size {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("entrypoint layer %s from %s: Content-Length %d, not %d", d.Digest, l.repo.RegistryStr(), resp.ContentLength, d.Size)
	}
	return newVerifiedBlob(resp.Body, resp.Body, d, "the registry")
}

// retryableRead is remote's default retry predicate (go-containerregistry's
// internal retry.IsTemporary, then its network checks): a temporary error
// that isn't a deadline, or a connection the registry or the network
// closed, reset or cut short.
func retryableRead(err error) bool {
	te, ok := err.(interface{ Temporary() bool })
	temporary := ok && te.Temporary() && !errors.Is(err, context.DeadlineExceeded)
	return temporary || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) ||
		errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, net.ErrClosed)
}

// registryAuthTransport is registryReadTransport with repo's pull credentials
// from kc, which go-containerregistry's transport sends only on a request
// to repo's registry, the one a descriptor URL on that origin is read with
// during Configure (remote.fetcher.fetchForeignBlobURL).
func (l *contextLayer) registryAuthTransport() (http.RoundTripper, error) {
	auth, err := authn.Resolve(l.ctx, l.kc, l.repo)
	if err != nil {
		return nil, fmt.Errorf("entrypoint layer %s: resolving credentials for %s: %w", l.desc.Digest, l.repo.RegistryStr(), err)
	}
	rt, err := transport.NewWithContext(l.ctx, l.repo.Registry, auth, registryReadTransport, []string{l.repo.Scope(transport.PullScope)})
	if err != nil {
		return nil, registrytransport.RedactURLQueries(fmt.Errorf("entrypoint layer %s: authenticating to %s: %w", l.desc.Digest, l.repo.RegistryStr(), err))
	}
	return rt, nil
}

// checkBlobRedirect is go-containerregistry's redirect check for a blob
// read (remote.checkRedirectSSRF): a redirect to the host the read started
// on is followed; one to another host is refused when that host is a
// private, loopback, link-local or unspecified address, or a name that
// some resolvers read as one (see checkHost). As net/http does by default,
// it stops after 10 redirects.
func checkBlobRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	if len(via) == 0 || req.URL.Hostname() == via[0].URL.Hostname() {
		return nil
	}
	return checkHost(req.URL)
}

// statusText is an HTTP status as its code and standard text, for an
// error: the server's own reason phrase is left out, since a signed
// storage URL's server may put anything in it.
func statusText(code int) string {
	return fmt.Sprintf("%d %s", code, http.StatusText(code))
}

// checkInline reports whether d's inline data (its data member) matches its
// size and digest.
func checkInline(d v1.Descriptor) error {
	if int64(len(d.Data)) != d.Size {
		return fmt.Errorf("entrypoint layer %s: its inline data is %d bytes, not %d", d.Digest, len(d.Data), d.Size)
	}
	h, err := v1.Hasher(d.Digest.Algorithm)
	if err != nil {
		return fmt.Errorf("entrypoint layer %s: %w", d.Digest, err)
	}
	h.Write(d.Data)
	if got := hex.EncodeToString(h.Sum(nil)); got != d.Digest.Hex {
		return fmt.Errorf("entrypoint layer %s: its inline data has digest %s:%s", d.Digest, d.Digest.Algorithm, got)
	}
	return nil
}

// openForeignLayer opens d's blob from rawURL, one of its urls, with the
// checks go-containerregistry applies to a foreign layer URL when it reads
// one (remote.fetcher.fetchForeignBlobURL): https only, or http for a
// registry served over it; no private, loopback, link-local or unspecified
// address, at every redirect too; a 200; and bytes that match d's size and
// digest. Errors name the URL without its query, which may carry a signed
// storage token.
func openForeignLayer(ctx context.Context, rt http.RoundTripper, rawURL string, d v1.Descriptor, insecure bool) (io.ReadCloser, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("entrypoint layer %s: parsing one of its urls: %w", d.Digest, registrytransport.RedactURLQueries(err))
	}
	if err := checkForeignURL(u, insecure); err != nil {
		return nil, err
	}
	client := &http.Client{
		Transport: rt,
		CheckRedirect: func(req *http.Request, _ []*http.Request) error {
			return checkForeignURL(req.URL, insecure)
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("entrypoint layer %s from %s: %w", d.Digest, urlWithoutQuery(u), registrytransport.RedactURLQueries(err))
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("entrypoint layer %s from %s: %w", d.Digest, urlWithoutQuery(u), registrytransport.RedactURLQueries(err))
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("entrypoint layer %s from %s: unexpected status %s", d.Digest, urlWithoutQuery(u), statusText(resp.StatusCode))
	}
	return newVerifiedBlob(resp.Body, resp.Body, d, "its foreign URL")
}

// newVerifiedBlob is a verifiedBlob over r, closed by c, which from names.
// It closes c if d's digest algorithm is unknown.
func newVerifiedBlob(r io.Reader, c io.Closer, d v1.Descriptor, from string) (io.ReadCloser, error) {
	h, err := v1.Hasher(d.Digest.Algorithm)
	if err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("entrypoint layer %s: %w", d.Digest, err)
	}
	return &verifiedBlob{r: io.LimitReader(r, d.Size+1), c: c, h: h, d: d, from: from}, nil
}

// isASCII reports whether s is all ASCII, as net/http checks a host before
// its IDNA lookup.
func isASCII(s string) bool {
	for i := range len(s) {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// checkForeignURL is go-containerregistry's foreign layer URL check
// (remote.validateForeignURL): an https URL, or http where the registry is
// served over it, whose host is not a private, loopback, link-local or
// unspecified IP address. A host whose last label starts with a digit but
// that doesn't parse as an IP address (0x7f.1, 2130706433 say) is refused
// too: no top-level domain starts with one, and some resolvers read such a
// name as an IPv4 address in a legacy form.
func checkForeignURL(u *url.URL, insecure bool) error {
	switch u.Scheme {
	case "https":
	case "http":
		if !insecure {
			return fmt.Errorf("foreign layer URL %s: plain http is allowed only for a registry served over it; use https", urlWithoutQuery(u))
		}
	default:
		return fmt.Errorf("foreign layer URL %s: scheme %q is not allowed; use https", urlWithoutQuery(u), u.Scheme)
	}
	return checkHost(u)
}

// checkHost refuses a URL whose host is a private, loopback, link-local or
// unspecified IP address, or a host whose last label starts with a digit
// but that doesn't parse as an IP address (0x7f.1, 2130706433 say): no
// top-level domain starts with one, and some resolvers read such a name as
// an IPv4 address in a legacy form.
func checkHost(u *url.URL) error {
	host, _, _ := strings.Cut(u.Hostname(), "%")
	// net/http dials a non-ASCII host by its IDNA lookup form, in which
	// fullwidth digits ("１２７.０.０.１") are an IP address; it is checked
	// in that form.
	if !isASCII(host) {
		h, err := idna.Lookup.ToASCII(host)
		if err != nil {
			return fmt.Errorf("URL %s: its host is not a valid name: %w", urlWithoutQuery(u), err)
		}
		host = h
	}
	if a, err := netip.ParseAddr(host); err == nil {
		a = a.Unmap()
		if a.IsLoopback() || a.IsPrivate() || a.IsLinkLocalUnicast() || a.IsLinkLocalMulticast() || a.IsUnspecified() {
			return fmt.Errorf("URL %s: its host is a private, loopback, link-local or unspecified address", urlWithoutQuery(u))
		}
		return nil
	}
	last := strings.TrimSuffix(host, ".")
	last = last[strings.LastIndex(last, ".")+1:]
	if last == "" || (last[0] >= '0' && last[0] <= '9') {
		return fmt.Errorf("URL %s: its host is not a valid name or IP address", urlWithoutQuery(u))
	}
	return nil
}

// urlWithoutQuery is u's scheme, host and path, without its query or
// fragment, for an error message.
func urlWithoutQuery(u *url.URL) string {
	v := *u
	v.User, v.RawQuery, v.ForceQuery, v.Fragment, v.RawFragment = nil, "", false, "", ""
	return v.String()
}

// verifiedBlob reads an entrypoint layer's blob and fails the read that ends it
// unless the bytes match d's size and digest, as go-containerregistry's
// verify.ReadCloser does. r is limited to one byte over d's size.
type verifiedBlob struct {
	r    io.Reader
	c    io.Closer
	h    hash.Hash
	n    int64
	d    v1.Descriptor
	from string // what served the bytes, for errors
}

func (v *verifiedBlob) Read(p []byte) (int, error) {
	n, err := v.r.Read(p)
	v.h.Write(p[:n])
	v.n += int64(n)
	if v.n > v.d.Size {
		return n, fmt.Errorf("entrypoint layer %s: %s served over %d bytes", v.d.Digest, v.from, v.d.Size)
	}
	if err == io.EOF {
		if v.n != v.d.Size {
			return n, fmt.Errorf("entrypoint layer %s: %s served %d bytes, not %d", v.d.Digest, v.from, v.n, v.d.Size)
		}
		if got := hex.EncodeToString(v.h.Sum(nil)); got != v.d.Digest.Hex {
			return n, fmt.Errorf("entrypoint layer %s: %s served digest %s:%s", v.d.Digest, v.from, v.d.Digest.Algorithm, got)
		}
	}
	return n, err
}

func (v *verifiedBlob) Close() error { return v.c.Close() }

// descBlob serves openBlob's bytes as a compressed layer with desc's digest,
// size and media type, so Uncompressed decompresses what Compressed reads.
type descBlob struct{ l *contextLayer }

func (b descBlob) Compressed() (io.ReadCloser, error)  { return b.l.openBlob() }
func (b descBlob) Digest() (v1.Hash, error)            { return b.l.desc.Digest, nil }
func (b descBlob) Size() (int64, error)                { return b.l.desc.Size, nil }
func (b descBlob) MediaType() (types.MediaType, error) { return b.l.desc.MediaType, nil }

// Descriptor is the layer's descriptor in the manifest Configure verified,
// which partial.Descriptor gives a writer (through remote.MountableLayer).
// A non-distributable layer keeps its urls, since a writer doesn't upload
// it and a reader of the pushed manifest gets its bytes from them. A
// distributable layer's bytes are pushed, so its urls are dropped: they
// are where the entrypoint's registry keeps it, and may be signed with
// that registry's storage credentials. Inline data is kept either way.
func (l *contextLayer) Descriptor() (*v1.Descriptor, error) {
	d := l.desc
	d.URLs = slices.Clone(d.URLs)
	if d.MediaType.IsDistributable() {
		d.URLs = nil
	}
	return &d, nil
}

func (l *contextLayer) Compressed() (io.ReadCloser, error) {
	return l.openBlob()
}

func (l *contextLayer) Uncompressed() (io.ReadCloser, error) {
	cl, err := partial.CompressedToLayer(descBlob{l})
	if err != nil {
		return nil, err
	}
	return cl.Uncompressed()
}

// entrypointLayerRoots are the only paths the entrypoint is allowed to
// contribute to the test image: the ko app binary and its kodata (the
// wrapper script).
var entrypointLayerRoots = []string{"ko-app", "var/run/ko"}

// filterEntrypointLayers returns only the layers that exclusively contain the
// entrypoint's own files. The entrypoint image is never run as-is, it acts
// purely as a layer donor for the per-test images, where its layers are
// appended on top of the user's test image. Its base image layers therefore
// must never be included: they would shadow the test image's files, most
// notably its apk database.
func filterEntrypointLayers(layers []v1.Layer) ([]v1.Layer, error) {
	filtered := make([]v1.Layer, 0, len(layers))
	for _, l := range layers {
		ok, err := isEntrypointLayer(l)
		if err != nil {
			return nil, err
		}
		if ok {
			filtered = append(filtered, l)
		}
	}

	if len(filtered) == 0 {
		return nil, fmt.Errorf("no layers containing only entrypoint files (%s) found", strings.Join(entrypointLayerRoots, ", "))
	}

	return filtered, nil
}

// isEntrypointLayer reports whether every entry in the layer is within the
// allowed entrypoint roots (or one of their parent directories).
func isEntrypointLayer(l v1.Layer) (bool, error) {
	rc, err := l.Uncompressed()
	if err != nil {
		return false, fmt.Errorf("failed to read layer: %w", err)
	}
	defer rc.Close()

	tr := tar.NewReader(rc)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return false, fmt.Errorf("failed to read layer tar: %w", err)
		}

		if !entrypointPathAllowed(hdr.Name) {
			return false, nil
		}
	}

	return true, nil
}

func entrypointPathAllowed(p string) bool {
	// Normalize away leading "/" or "./" and any trailing "/".
	p = strings.TrimPrefix(path.Clean("/"+p), "/")
	if p == "" {
		// The root directory entry itself.
		return true
	}

	for _, root := range entrypointLayerRoots {
		// The root or anything below it.
		if p == root || strings.HasPrefix(p, root+"/") {
			return true
		}
		// A parent directory of the root, e.g. "var" and "var/run" for
		// "var/run/ko".
		if strings.HasPrefix(root, p+"/") {
			return true
		}
	}

	return false
}
