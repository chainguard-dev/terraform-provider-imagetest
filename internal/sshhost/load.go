package sshhost

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/chainguard-dev/clog"
	"github.com/chainguard-dev/terraform-provider-imagetest/internal/dockerauth"
	"github.com/chainguard-dev/terraform-provider-imagetest/internal/registrytransport"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/containerd/platforms"
	"github.com/distribution/reference"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	ggcrv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/moby/moby/api/types/jsonstream"
	"github.com/moby/moby/client"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/net/http/httpguts"
	"golang.org/x/net/idna"
)

// loadedTagPrefix starts the tag a by-digest image is loaded under. A
// loaded image has no RepoDigests, so the daemon can't find it by digest;
// the tag carries the digest instead, e.g.
// registry.example/repo:imagetest-sha256-<hex>.
const loadedTagPrefix = "imagetest-"

// maxTagLen is the longest tag Docker accepts (distribution/reference).
const maxTagLen = 128

// LoadedName returns the name ref has in the host's daemon once
// LoadImagesOverSSH loads it: a tag as given, and a digest as a tag that
// carries the digest. Neither image store can find a loaded image by the
// digest it was read by: the classic store records a repo digest only on a
// pull, and the containerd store names the loaded image by its tag. So the
// test container runs from this name (containerImage), and the provider
// gives it to the tests as each image's IMAGES ref.
//
// A digest longer than sha256's, such as sha512's, would make a tag over
// Docker's 128 characters, so its hex is cut to fit. What is left still
// names one image (444 bits of a sha512), and a name clash couldn't stand
// in for the image anyway: a load is skipped only when the daemon's ID
// under the name is the image's own digest (hasImage).
func LoadedName(ref name.Reference) name.Tag {
	switch r := ref.(type) {
	case name.Tag:
		return r
	case name.Digest:
		tag := loadedTagPrefix + strings.ReplaceAll(r.DigestStr(), ":", "-")
		return r.Context().Tag(tag[:min(len(tag), maxTagLen)])
	default:
		return ref.Context().Tag(loadedTagPrefix + ref.Identifier())
	}
}

// containerImage returns the name a test container is created from.
func (h *Host) containerImage(ref name.Reference) string {
	if h.LoadImagesOverSSH {
		return LoadedName(ref).String()
	}
	return ref.String()
}

// loadImage copies ref into the host's daemon over the Docker tunnel. It
// reads the image from its registry with reg (see remoteImage), selecting
// from a multi-arch index for the daemon's platform (see daemonPlatform and
// selectManifest), so no registry credential reaches the host. When the
// daemon already has the image under its loaded name, with an ID that is
// the image's config or manifest digest, nothing is sent. Otherwise the
// image goes over as a docker save archive (see writeArchive), streamed as
// it is read, and the bytes sent and the time taken are logged.
//
// Its error, as logged and as returned, names each request URL without its
// query (see redactURLQueries).
func loadImage(ctx context.Context, cli *client.Client, ref name.Reference, reg Registry) error {
	return redactURLQueries(loadImageOnce(ctx, cli, ref, reg))
}

func loadImageOnce(ctx context.Context, cli *client.Client, ref name.Reference, reg Registry) error {
	log := clog.FromContext(ctx)

	platform, err := daemonPlatform(ctx, cli)
	if err != nil {
		return err
	}

	// Every registry read of this attempt, the layer reads that feed the
	// archive among them, runs under readCtx. streamLoad cancels it when
	// the Docker connection carrying the load fails or the request ends,
	// so a read blocked on a stalled registry can't outlive the tunnel.
	readCtx, cancelReads := context.WithCancel(ctx)
	defer cancelReads()
	img, err := remoteImage(readCtx, ref, platform, reg)
	if err != nil {
		return err
	}
	if err := checkManifest(img); err != nil {
		return fmt.Errorf("%s can't be loaded over ssh: %w", ref, err)
	}
	if err := checkConfig(img); err != nil {
		return fmt.Errorf("%s can't be loaded over ssh: %w", ref, err)
	}
	if err := checkDigests(img); err != nil {
		return fmt.Errorf("%s can't be loaded over ssh: %w", ref, err)
	}
	// The classic store's ID for the image: the SHA-256 of its config,
	// which checkDigests has made the config's digest in the manifest too.
	configDigest, err := img.ConfigName()
	if err != nil {
		return fmt.Errorf("reading %s config digest: %w", ref, err)
	}
	manifestDigest, err := img.Digest()
	if err != nil {
		return fmt.Errorf("reading %s manifest digest: %w", ref, err)
	}

	tag := LoadedName(ref)
	present, err := hasImage(ctx, cli, tag, configDigest, manifestDigest)
	if err != nil {
		return err
	}
	if present {
		log.Info("image already on the host, not loading", "image", ref.String(), "loaded_as", tag.String(), "digest", manifestDigest.String())
		return nil
	}

	start := time.Now()
	sent, err := streamLoad(ctx, cli, tag, img, cancelReads)
	elapsed := time.Since(start)
	if err != nil {
		log.Warn("image load failed", "image", ref.String(), "bytes", sent, "duration", elapsed.String(), "error", redactURLQueries(err))
		return err
	}

	// Check the result rather than trust the stream: an image under the
	// loaded name with another ID means the load did not take. The archive
	// carries the registry's manifest, so the containerd store's ID is the
	// manifest digest, as the classic store's is the config digest.
	present, err = hasImage(ctx, cli, tag, configDigest, manifestDigest)
	if err != nil {
		return err
	}
	if !present {
		return fmt.Errorf("loaded %s as %s, but the daemon has no image with digest %s or %s under that name", ref, tag, configDigest, manifestDigest)
	}

	log.Info("loaded image over ssh",
		"image", ref.String(),
		"loaded_as", tag.String(),
		"digest", manifestDigest.String(),
		"platform", platforms.FormatAll(platform),
		"bytes", sent,
		"duration", elapsed.String(),
		"mib_per_second", fmt.Sprintf("%.1f", float64(sent)/(1<<20)/max(elapsed.Seconds(), 0.001)),
	)
	return nil
}

// daemonPlatform returns the platform an image is selected for: the
// daemon's OS and architecture, at the CPU variant every CPU of that
// architecture runs. The Docker API reports no CPU variant, so an amd64
// daemon is taken as amd64 (v1) and an arm64 one as arm64/v8. That is the
// platform the containerd image store pulls for: containerd's DefaultSpec
// has no variant on amd64, and arm64 Linux reports CPU architecture 8 on
// every core. The classic store's pull also prefers a higher amd64 variant
// the CPU supports (distribution.maximumSpec); this picks the baseline
// image there instead, which the CPU also runs. A 32-bit arm daemon is
// refused: its variant (v5, v6 or v7) decides which images run on it.
func daemonPlatform(ctx context.Context, cli *client.Client) (ocispec.Platform, error) {
	v, err := cli.ServerVersion(ctx, client.ServerVersionOptions{})
	if err != nil {
		return ocispec.Platform{}, fmt.Errorf("reading the daemon's platform: %w", err)
	}
	if v.Os == "" || v.Arch == "" {
		return ocispec.Platform{}, fmt.Errorf("the daemon reports no platform (os %q, arch %q)", v.Os, v.Arch)
	}
	p := platforms.Normalize(ocispec.Platform{OS: v.Os, Architecture: v.Arch})
	if p.Architecture == "arm" {
		return ocispec.Platform{}, fmt.Errorf("the daemon runs on %s, and the Docker API does not report its CPU variant, which decides the images it can run", platforms.Format(p))
	}
	return p, nil
}

// registryTransport carries a load's registry reads, under registryGuard.
// Like the provider's shared transport, it dials plain HTTP only to an
// address that is loopback once resolved (registrytransport.New), so the
// "localhost" that registryGuard lets through cannot be dialed off the host.
// Tests replace it to reach their registries at other addresses.
var registryTransport = registrytransport.New()

// maxRedirects is net/http's default redirect limit: it refuses the 10th
// redirect, so it follows at most 9.
const maxRedirects = 10

// registryGuard sends a registry request through inner, and refuses it
// instead in three cases. Every request of a read, token requests and each
// redirect included, passes through here.
//   - Plain HTTP to a host that is not loopback. go-containerregistry falls
//     back to HTTP when HTTPS fails for a registry on a private (RFC 1918)
//     address, a localhost:<port> or *.localhost name, or one marked name.Insecure,
//     and its basic and token transports then send the caller's credentials
//     in the clear. Docker pulls over HTTP only from a loopback
//     registry or one configured as insecure (moby
//     daemon/pkg/registry/config.go), and a load stands in for the host's own
//     pull, so it reads only what that pull could by default.
//   - The maxRedirects-th redirect, as net/http refuses it. go-containerregistry's redirect check
//     (checkRedirectSSRF) replaces net/http's limit and allows any number of
//     redirects to the registry's own host, so a registry that redirects to
//     itself would hold the load, and every request of the chain, in memory
//     for as long as its context lasts. The response offering that redirect
//     is refused, so no client's redirect check quotes its Location.
//   - A redirect that would resend a token exchange's body, an OAuth
//     refresh token say, to another origin. A blob upload's body may follow a
//     307 or 308 to an object store, as the distribution spec allows.
//
// It also sends no request's Referer, and withholds the body of a non-200
// response to a request whose query the registry client didn't set alone,
// as RoundTrip describes: either could carry a presigned or signed URL's
// signature. A token exchange's response keeps its body only when it is
// 200 OK with a token (tokenResponse); an error keeps only its codes, since
// a token service's body can repeat the refresh token it was sent.
//
// crossHost follows the bearer tokens go-containerregistry gets for a
// registry a read was redirected to (see crossHostTokens); nil follows none.
//
// anyManifestSize leaves manifest reads uncapped by maxManifestBytes, which
// only a load needs (see GuardTransport).
type registryGuard struct {
	inner           http.RoundTripper
	crossHost       *crossHostTokens
	anyManifestSize bool
}

// GuardTransport returns inner, normally registrytransport.New's, behind
// the checks a load's registry reads get (see registryGuard). The
// provider's shared pusher and puller send through it too, so bundling,
// publishing and test image reads get the same redirect, body and token
// response handling as a load. Its manifest reads are not capped at
// maxManifestBytes, a load's limit: the provider reads a base index of
// any size go-containerregistry accepts, as it did before.
func GuardTransport(inner http.RoundTripper) http.RoundTripper {
	return registryGuard{inner: inner, crossHost: &crossHostTokens{}, anyManifestSize: true}
}

// crossHostTokens lets a redirected read carry the token its destination's
// own challenge asked for, and no other. go-containerregistry answers a
// Bearer challenge from a registry a read was redirected to
// (handleCrossHostChallenge) with an exchange at that challenge's realm
// that carries no credential, then resends that one request with the token
// the exchange returned, through its retry transport, which can send it
// again after a 5xx or 429. The guard sees these in turn: the redirected
// request's 401 (challenged records the exchange URL the client builds from
// it, with the request's authority), the exchange (issued grants the token
// to every authority that named that exchange URL, if the exchange carried
// no credential), and the retries (granted lets the token through to an
// authority it was granted to).
//
// A token is granted only to an authority other than the registry's whose
// own challenge named the exact exchange that issued it, so a token the
// registry's own realm issued, a signed realm's say, is never let past the
// redirect check; and an exchange can't tell which of several challenges
// naming its realm it answers, so it answers all of them, each of which
// asked for a token from that realm with no credential. Records are kept
// until maxCrossHostTokens newer ones push them out, so a load may make any
// number of such exchanges, and only one whose retry trails by more than
// that many others is refused.
//
// It also records the realm and service of the challenge each registry's
// /v2/ discovery answered with, the one go-containerregistry picks
// (discovered), so a token GET is told from another GET with scope or
// service in its query (see isTokenRequest).
type crossHostTokens struct {
	mu         sync.Mutex
	challenges []crossHostGrant
	grants     []crossHostGrant
	realms     [][sha256.Size]byte
}

// crossHostGrant is a challenge's exchange URL (challenges) or the token
// its exchange returned (grants), as a SHA-256 fingerprint, with the
// scheme and host of the URL and Host authority the challenged request
// was sent to. A record is a fixed size apart from those hosts: a realm,
// or a redirected request's URL, can run to megabytes (net/http allows
// 10 MiB of response headers), and none of that is kept.
type crossHostGrant struct {
	key       [sha256.Size]byte
	origin    *url.URL
	authority *url.URL
}

// The scheme and hosts are copied: net/url slices them out of the string
// it parsed, a redirect's whole Location header for a redirected request,
// fragment and all, which a record would otherwise keep alive.
func newCrossHostGrant(key string, origin, authority *url.URL) crossHostGrant {
	return crossHostGrant{
		key:       sha256.Sum256([]byte(key)),
		origin:    &url.URL{Scheme: strings.Clone(origin.Scheme), Host: strings.Clone(origin.Host)},
		authority: &url.URL{Scheme: strings.Clone(authority.Scheme), Host: strings.Clone(authority.Host)},
	}
}

// maxCrossHostHost bounds the host a crossHostTokens record keeps: a DNS
// name is at most 253 bytes, and an IPv6 literal with a zone and a port
// far less than this. A longer one is not recorded, so its read gets no
// token.
const maxCrossHostHost = 1024

func (g crossHostGrant) matches(key string, req *http.Request) bool {
	return g.key == sha256.Sum256([]byte(key)) && sameOrigin(g.origin, req.URL) && sameAuthority(g.authority, sentAuthority(req))
}

// maxCrossHostTokens bounds the challenges and grants crossHostTokens keeps;
// past it, the oldest is dropped.
const maxCrossHostTokens = 64

// appendBounded adds g to list, moving an equal record to the end in place
// of a second copy, and drops the oldest past maxCrossHostTokens.
func appendBounded(list []crossHostGrant, g crossHostGrant) []crossHostGrant {
	for i, o := range list {
		if o.key == g.key && sameOrigin(o.origin, g.origin) && sameAuthority(o.authority, g.authority) {
			list = append(list[:i], list[i+1:]...)
			break
		}
	}
	if len(list) >= maxCrossHostTokens {
		list = list[1:]
	}
	return append(list, g)
}

// challenged records the exchange go-containerregistry makes for each
// Bearer challenge resp carries, when req is a redirected request with no
// Authorization header to a host other than the registry's, as
// handleCrossHostChallenge answers.
func (c *crossHostTokens) challenged(req *http.Request, resp *http.Response) {
	if c == nil || resp.StatusCode != http.StatusUnauthorized || req.Header.Get("Authorization") != "" {
		return
	}
	// A /v2/ discovery chain is never followed off its authority (see
	// RoundTrip), and its challenge is answered with the registry's own
	// credential, so it grants nothing either way.
	first := firstRequest(req)
	if len(req.URL.Host) > maxCrossHostHost || len(req.Host) > maxCrossHostHost {
		return
	}
	if first == req || isPingRequest(first) || sameAuthority(first.URL, req.URL) || sameAuthority(first.URL, sentAuthority(req)) {
		return
	}
	for _, h := range resp.Header.Values("WWW-Authenticate") {
		scheme, params := parseChallenge(h)
		realm, ok := params["realm"]
		if scheme != "bearer" || !ok {
			continue
		}
		key, ok := exchangeURL(realm, params["scope"], params["service"])
		if !ok {
			continue
		}
		c.mu.Lock()
		c.challenges = appendBounded(c.challenges, newCrossHostGrant(key, req.URL, sentAuthority(req)))
		c.mu.Unlock()
	}
}

// discovered records the realm and service of the challenge that resp, a
// registry's answer to its /v2/ discovery, carries, when it is the Bearer
// challenge go-containerregistry picks (pickFromMultipleChallenges: the
// first Basic or Bearer one). Every token GET a registry client sends after
// a discovery goes to that realm with that service (refreshBasic, from
// fromChallenge), however long the client lives, while a challenge on any
// other response changes neither (bearerTransport.RoundTrip keeps its realm;
// a redirected read's exchange is matched exactly, see challenged). So a
// realm another registry names, or one a redirected read's challenge names,
// is never taken for a discovered one.
func (c *crossHostTokens) discovered(req *http.Request, resp *http.Response) {
	if c == nil || resp.StatusCode != http.StatusUnauthorized || !isPingRequest(firstRequest(req)) {
		return
	}
	for _, h := range resp.Header.Values("WWW-Authenticate") {
		scheme, params := parseChallenge(h)
		if scheme != "basic" && scheme != "bearer" {
			continue
		}
		realm, ok := params["realm"]
		if scheme != "bearer" || !ok {
			return
		}
		u, ok := exchangeRequestURL(realm)
		if !ok {
			return
		}
		key := realmKey(u, params["service"])
		c.mu.Lock()
		defer c.mu.Unlock()
		if i := slices.Index(c.realms, key); i >= 0 {
			c.realms = slices.Delete(c.realms, i, i+1)
		}
		if len(c.realms) >= maxDiscoveredRealms {
			c.realms = c.realms[1:]
		}
		c.realms = append(c.realms, key)
		return
	}
}

// maxDiscoveredRealms bounds the discovered realms crossHostTokens keeps,
// past which the oldest is dropped. A discovery records one realm, and a
// registry's next discovery moves its realm to the end rather than adding
// one, so only a provider that discovers this many distinct realms forgets
// one.
const maxDiscoveredRealms = 4096

// discoveredRealm reports whether u, a GET's URL, is a token GET at a
// discovered realm: that realm with go-containerregistry's scope and
// service set in its query (refreshBasic), service the one the
// discovery's challenge named. The client always asks for at least one
// scope, its repository's, so a GET with no scope is not one.
func (c *crossHostTokens) discoveredRealm(u *url.URL) bool {
	q := u.Query()
	if !q.Has("scope") || !q.Has("service") {
		return false
	}
	key := realmKey(u, q.Get("service"))
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Contains(c.realms, key)
}

// exchangeChallenged reports whether u is exactly the URL of the token GET
// go-containerregistry sends for a redirected read's challenge (see
// challenged).
func (c *crossHostTokens) exchangeChallenged(u *url.URL) bool {
	key := sha256.Sum256([]byte(u.String()))
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, ch := range c.challenges {
		if ch.key == key {
			return true
		}
	}
	return false
}

// realmKey fingerprints u, a realm or a token GET's URL, without the scope
// and service go-containerregistry sets in a token GET's query, together
// with service, so a realm and every exchange at it for that service share
// one key. A realm can run to megabytes, and only the fingerprint is kept.
func realmKey(u *url.URL, service string) [sha256.Size]byte {
	v := u.Query()
	v.Del("scope")
	v.Del("service")
	k := *u
	k.RawQuery = v.Encode()
	k.Fragment, k.RawFragment = "", ""
	return sha256.Sum256([]byte(k.String() + "\x00" + service))
}

// exchangeRequestURL returns the URL of a token GET at realm, as
// http.NewRequest parses it (see exchangeURL).
func exchangeRequestURL(realm string) (*url.URL, bool) {
	s, ok := exchangeURL(realm, "", "")
	if !ok {
		return nil, false
	}
	u, err := url.Parse(s)
	return u, err == nil
}

// issued grants tok, returned to the token exchange req, to every
// authority whose challenge named req's exchange URL, when req's chain
// carried no credential (anonymousExchange).
func (c *crossHostTokens) issued(req *http.Request, tok string) {
	if c == nil || !anonymousExchange(req) {
		return
	}
	key := sha256.Sum256([]byte(firstRequest(req).URL.String()))
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, ch := range c.challenges {
		if ch.key == key {
			g := ch
			g.key = sha256.Sum256([]byte(tok))
			c.grants = appendBounded(c.grants, g)
		}
	}
}

// granted reports whether req's Authorization header is exactly a Bearer
// header for a token granted to req's origin and Host authority.
func (c *crossHostTokens) granted(req *http.Request) bool {
	if c == nil {
		return false
	}
	vals := req.Header.Values("Authorization")
	tok, ok := strings.CutPrefix(strings.Join(vals, ""), "Bearer ")
	if len(vals) != 1 || !ok || tok == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, g := range c.grants {
		if g.matches(tok, req) {
			return true
		}
	}
	return false
}

// exchangeURL returns the URL of the token GET go-containerregistry sends
// for a Bearer challenge (fromChallenge, then refreshBasic): the realm with
// scope and service set in its query.
func exchangeURL(realm, scope, service string) (string, bool) {
	u, err := url.Parse(realm)
	if err != nil {
		return "", false
	}
	v := u.Query()
	v["scope"] = []string{scope}
	v.Set("service", service)
	u.RawQuery = v.Encode()
	// http.NewRequest parses the string again and drops an empty port
	// ("auth.example:"); key on the URL it builds.
	r, err := http.NewRequest(http.MethodGet, u.String(), nil)
	if err != nil {
		return "", false
	}
	return r.URL.String(), true
}

// parseChallenge returns a WWW-Authenticate value's scheme, lower-cased,
// and its parameters, keys lower-cased, as go-containerregistry's
// authchallenge parses them.
func parseChallenge(h string) (string, map[string]string) {
	params := map[string]string{}
	scheme, s := challengeToken(h)
	if scheme == "" {
		return "", params
	}
	s = "," + strings.TrimLeft(s, " \t\r\n")
	for strings.HasPrefix(s, ",") {
		var k, v string
		k, s = challengeToken(strings.TrimLeft(s[1:], " \t\r\n"))
		if k == "" || !strings.HasPrefix(s, "=") {
			break
		}
		v, s = challengeValue(s[1:])
		if v == "" {
			break
		}
		params[strings.ToLower(k)] = v
		s = strings.TrimLeft(s, " \t\r\n")
	}
	return strings.ToLower(scheme), params
}

func challengeToken(s string) (string, string) {
	i := 0
	for ; i < len(s); i++ {
		c := s[i]
		if c <= 31 || c >= 127 || strings.IndexByte(" \t\"(),/:;<=>?@[]\\{}", c) >= 0 {
			break
		}
	}
	return s[:i], s[i:]
}

func challengeValue(s string) (string, string) {
	if !strings.HasPrefix(s, `"`) {
		return challengeToken(s)
	}
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		switch s[i] {
		case '"':
			return b.String(), s[i+1:]
		case '\\':
			i++
			if i == len(s) {
				return "", ""
			}
		}
		b.WriteByte(s[i])
	}
	return "", ""
}

func (g registryGuard) RoundTrip(req *http.Request) (*http.Response, error) {
	refuse := func(err error) (*http.Response, error) {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	// A hostless URL ("https:/token?sig=...", a Bearer realm whose gateway
	// dropped the authority) reaches no registry. net/http's *url.Error
	// still quotes it whole around this refusal, and redactURLQueries cuts
	// its query from that error.
	if req.URL.Hostname() == "" {
		return refuse(errors.New("refusing a registry request whose URL has no host"))
	}
	if req.URL.Scheme != "https" && !isLoopback(req.URL.Hostname()) {
		return refuse(fmt.Errorf("refusing %s over plain HTTP: the provider reads a registry only over HTTPS unless it is on a loopback address, as Docker pulls by default", guardOrigin(req.URL)))
	}
	// net/http sets Response on each redirect's request to the response that
	// redirected it, whose Request is the hop before.
	hops := 0
	for r := req; r.Response != nil && r.Response.Request != nil; r = r.Response.Request {
		hops++
	}
	if hops >= maxRedirects {
		return refuse(fmt.Errorf("refusing %s: stopped after %d redirects", guardOrigin(req.URL), maxRedirects))
	}
	// net/http resends a request's body on a 307 or 308 redirect, to any
	// host. go-containerregistry's OAuth token request is a POST whose body
	// carries the caller's refresh token (an identity token), and its realm
	// redirect check lets a token service send it to another public HTTPS
	// origin, so a token request's body never follows a redirect off its
	// origin. Other bodies do: a registry can answer a blob upload's PATCH
	// with a 307 to a signed object store URL, which the distribution spec
	// allows, and the layer is resent there (the client sets GetBody). Its
	// Authorization header is still held to the registry by the check below.
	if prev := req.Response; prev != nil && prev.Request != nil && req.Body != nil && req.Body != http.NoBody && g.isTokenRequest(req) &&
		(!sameOrigin(prev.Request.URL, req.URL) || !sameAuthority(sentAuthority(prev.Request), sentAuthority(req))) {
		return refuse(fmt.Errorf("refusing the redirect from %s to %s: it would resend the request's body, which can carry a credential, to another origin", guardOrigin(prev.Request.URL), guardOrigin(req.URL)))
	}
	// go-containerregistry's bearer transport sets the registry's token on
	// every request whose host matches the registry's once default ports
	// are filled in (matchesHost), a redirected one included, and net/http
	// keeps an Authorization header across a redirect to the same host and
	// effective port. So a redirect from https://registry.example to
	// https://registry.example:443 carries the token, under a Host header a
	// gateway can route to another backend. A request carrying credentials
	// is sent by a redirect only to the origin and Host authority the
	// chain's first request went to: a hop back to the registry from a CDN
	// keeps working. A realm the registry's challenge names directly (not a
	// redirect) is the registry's choice, and out of this check's scope.
	// The one exception is the token go-containerregistry got for a
	// registry the read was redirected to, from that registry's own
	// challenge, granted to that authority for its retries (see
	// crossHostTokens).
	if first := firstRequest(req); first != req && req.Header.Get("Authorization") != "" &&
		(!sameOrigin(first.URL, req.URL) || !sameAuthority(sentAuthority(first), sentAuthority(req))) &&
		!g.crossHost.granted(req) {
		return refuse(fmt.Errorf("refusing the redirect from %s to %s: it would send the registry's Authorization header to another authority", guardOrigin(first.URL), guardOrigin(req.URL)))
	}
	// go-containerregistry's discovery ping (GET /v2/) follows redirects,
	// and the client answers the last response's challenge with the
	// keychain's credential for the registry it pinged: a Basic credential
	// or an OAuth refresh token, sent to whatever realm that challenge
	// names, in a new request chain the check above can't relate to the
	// redirect. So a ping is followed only within the origin and Host
	// authority it was sent to, and a challenge is taken only from the
	// registry itself.
	if first := firstRequest(req); first != req && isPingRequest(first) &&
		(!sameOrigin(first.URL, req.URL) || !sameAuthority(sentAuthority(first), sentAuthority(req))) {
		return refuse(fmt.Errorf("refusing the redirect from %s to %s: a registry's /v2/ discovery is not followed to another authority, whose challenge would be answered with the registry's credential", guardOrigin(first.URL), guardOrigin(req.URL)))
	}
	// net/http sets Referer on each redirect's request to the URL before
	// it, query and all, unless that one was HTTPS and this one is not. A
	// presigned blob URL that redirects on to another host would hand that
	// host its signature, so no registry request carries a Referer; a
	// registry has no use for one.
	out := req
	if _, ok := req.Header["Referer"]; ok {
		out = req.Clone(req.Context())
		out.Header.Del("Referer")
	}
	resp, err := g.inner.RoundTrip(out)
	if err != nil {
		return resp, err
	}
	g.crossHost.challenged(req, resp)
	g.crossHost.discovered(req, resp)
	// net/http follows a redirect by parsing its Location against the
	// request's URL, and quotes the raw Location in the error when that
	// fails. A malformed Location can carry a presigned query too, in a
	// form redactURLQueries isn't sure to recognize (one percent-encoded
	// or with a stray quote, say), so the response is refused here with an
	// error that doesn't repeat it.
	if isFollowedRedirect(resp.StatusCode) {
		if loc := resp.Header.Get("Location"); loc != "" {
			next, perr := req.URL.Parse(loc)
			if perr != nil {
				_ = resp.Body.Close()
				return nil, fmt.Errorf("refusing the redirect from %s: its Location header is not a valid URL", guardOrigin(req.URL))
			}
			// go-containerregistry's realm redirect check refuses a
			// redirect off HTTPS before this guard sees the next request,
			// and its error quotes the raw Location, query and all
			// ("http:/token?sig=..."). redactURLQueries strips the query
			// of the forms it knows, but a redirect this guard would
			// refuse anyway, to plain HTTP off loopback or to another
			// scheme, is refused at the response offering it, with an
			// error that names no target URL to redact.
			if next.Scheme != "https" && (next.Scheme != "http" || !isLoopback(next.Hostname())) {
				_ = resp.Body.Close()
				return nil, fmt.Errorf("refusing the redirect from %s to %s: the provider reads a registry only over HTTPS unless it is on a loopback address", guardOrigin(req.URL), redirectTarget(next))
			}
			// A hostless target ("https:/bucket/key?sig=...") fails in
			// net/http with an error that quotes it; refused here, the
			// error doesn't repeat it, so nothing depends on redaction.
			if next.Hostname() == "" {
				_ = resp.Body.Close()
				return nil, fmt.Errorf("refusing the redirect from %s: its Location has no host", guardOrigin(req.URL))
			}
			// The redirect check of the client that sent req (net/http's
			// default, or go-containerregistry's realm check) refuses the
			// maxRedirects-th redirect before that request reaches here,
			// and its error quotes the raw Location ("/token?credential=..."
			// for a relative one). So the response offering that redirect
			// is refused here instead, with an error that doesn't repeat it.
			if hops+1 >= maxRedirects {
				_ = resp.Body.Close()
				return nil, fmt.Errorf("refusing %s: stopped after %d redirects", guardOrigin(req.URL), maxRedirects)
			}
		}
	}
	// A request that a redirect sent to a URL with a query, a presigned
	// blob URL's say, has its response body withheld unless it is 200 OK,
	// the only status go-containerregistry's blob and manifest reads accept
	// (remote.fetcher): any other 2xx, 202 Accepted from a gateway queueing
	// a cold read say, and a redirect net/http doesn't follow (a 3xx without
	// a Location, say) reach it as a failure too.
	// go-containerregistry puts an error response's body in its error
	// (transport.CheckError), and an object store's error body can repeat
	// the request target, signature and all, in a form redactURLQueries
	// isn't sure to recognize (escaped inside XML or JSON, say). The
	// status and headers stay, so
	// the status still reaches the error. A request sent directly to the
	// registry or its token realm keeps its body, the registry's own
	// diagnostics, unless its query carries something go-containerregistry
	// didn't put there (see realmQuery): a Bearer challenge's realm can
	// bring a query of its own, a signed one say, which the token
	// service's error body can repeat in the same path-only form.
	// Every token exchange response, a redirect's included: net/http hands
	// a 3xx it doesn't follow (no Location) to the registry client, which
	// quotes its body, and a followed one's body is discarded anyway.
	// replaceBody keeps the status and headers, Location included.
	if g.isTokenRequest(req) {
		return tokenResponse(req, resp, g.crossHost)
	}
	// A write is classified by the request that began its chain: a 302 or
	// 303 turns a commit PUT into a GET, whose 200 go-containerregistry
	// still fails against the PUT's 201, body and all.
	if first := firstRequest(req); first.Method != http.MethodGet && first.Method != http.MethodHead && (req.URL.RawQuery != "" || first.URL.RawQuery != "") && !writeAccepted(first, resp.StatusCode) {
		// A push's upload goes to the Location the registry's upload
		// initiation answered with (go-containerregistry's PATCH and
		// commit PUT, each a fresh request), which can be a signed object
		// store URL whose error body repeats it. Any status the client
		// doesn't accept reaches its error with the body, a 200 from a
		// storage gateway to the commit PUT or a 3xx without a Location
		// say, so each keeps only its registry error codes, DENIED say
		// (see withheldErrorCodes). This comes before the read rule below,
		// a redirected write included: go-containerregistry restarts an
		// upload on a temporary code, BLOB_UPLOAD_INVALID say, and fails a
		// bare status for good.
		return writeErrorResponse(req, resp)
	}
	if resp.StatusCode != http.StatusOK && req.URL.RawQuery != "" && (req.Response != nil || g.realmQuery(req)) {
		replaceBody(resp, withheldBody, "text/plain; charset=utf-8")
	}
	if !g.anyManifestSize && resp.StatusCode == http.StatusOK && req.Method == http.MethodGet && isManifestRequest(req) {
		return limitManifest(req, resp)
	}
	return resp, nil
}

// writeAccepted reports whether code is one go-containerregistry accepts
// for req, a write that carries a query: 201 Created or 202 Accepted for an
// upload's initiation or mount (POST), those or 204 No Content for its
// PATCH, 200 OK, 201 or 202 for a manifest PUT a redirect sent there (its
// chain began at /v2/<name>/manifests/<ref> with the manifest as its body),
// and only 201 for an upload's commit PUT (remote.writer), which has no
// body: the registry picks its Location, a manifest-shaped path included.
// It reads none of their bodies.
func writeAccepted(req *http.Request, code int) bool {
	switch req.Method {
	case http.MethodPost:
		return code == http.StatusCreated || code == http.StatusAccepted
	case http.MethodPatch:
		return code == http.StatusCreated || code == http.StatusAccepted || code == http.StatusNoContent
	case http.MethodPut:
		if isManifestRequest(req) && hasBody(firstRequest(req)) {
			return code == http.StatusOK || code == http.StatusCreated || code == http.StatusAccepted
		}
		return code == http.StatusCreated
	default:
		return code == http.StatusCreated
	}
}

// hasBody reports whether req was sent with a body: a manifest PUT carries
// the manifest, a blob upload's commit PUT nothing.
func hasBody(req *http.Request) bool {
	return req.ContentLength != 0 || (req.Body != nil && req.Body != http.NoBody)
}

// maxManifestBytes caps a manifest or index response a load reads: the
// OCI distribution spec has registries accept manifests of at least 4 MiB,
// and an image's is a few kilobytes. go-containerregistry reads up to
// 100 MiB of one and decodes it whole, a config descriptor's data member
// included, before anything can check it; capped here, before it decodes,
// a config embedded that way stays under maxConfigBytes. Tests lower it.
var maxManifestBytes int64 = 4 << 20

// isManifestRequest reports whether req, or the request a redirect sent it
// on from, reads a manifest: its path is /v2/<name>/manifests/<reference>,
// where a reference, a tag or digest, has no slash. A repository name can
// hold a "manifests" component (acme/manifests/app), so its blob paths
// (/v2/acme/manifests/app/blobs/...) are not manifest reads.
func isManifestRequest(req *http.Request) bool {
	p := firstRequest(req).URL.Path
	i := strings.LastIndex(p, "/manifests/")
	return strings.HasPrefix(p, "/v2/") && i > len("/v2") && !strings.Contains(p[i+len("/manifests/"):], "/")
}

// firstRequest returns the request that began req's redirect chain, req
// itself when no redirect sent it.
func firstRequest(req *http.Request) *http.Request {
	r := req
	for r.Response != nil && r.Response.Request != nil {
		r = r.Response.Request
	}
	return r
}

// limitManifest refuses resp, a manifest read's 200 response, if it
// declares more than maxManifestBytes, and otherwise gives it a body that
// fails once it passes that many bytes, so one streamed without a
// Content-Length is cut off too.
func limitManifest(req *http.Request, resp *http.Response) (*http.Response, error) {
	limit := manifestLimit(req.Context())
	if resp.ContentLength > limit {
		_ = resp.Body.Close()
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, fmt.Errorf("refusing the manifest from %s: it is %d bytes, over the %d the provider reads: %w", guardOrigin(req.URL), resp.ContentLength, limit, errManifestTooLarge)
	}
	resp.Body = &cappedBody{rc: resp.Body, left: limit, limit: limit, origin: guardOrigin(req.URL)}
	return resp, nil
}

// errManifestTooLarge is wrapped by the error of a manifest read refused
// for its size, so indexWalk can tell its own budget ran out.
var errManifestTooLarge = errors.New("manifest over the read limit")

type manifestLimitKey struct{}

// withManifestLimit returns ctx with the manifest reads sent under it
// capped at n bytes, when n is under maxManifestBytes: indexWalk caps each
// child it reads at what is left of its byte budget.
func withManifestLimit(ctx context.Context, n int64) context.Context {
	return context.WithValue(ctx, manifestLimitKey{}, n)
}

// manifestLimit returns the cap on a manifest read sent under ctx:
// maxManifestBytes, or less if withManifestLimit set less.
func manifestLimit(ctx context.Context) int64 {
	if n, ok := ctx.Value(manifestLimitKey{}).(int64); ok && n < maxManifestBytes {
		return n
	}
	return maxManifestBytes
}

// cappedBody reads rc until more than left bytes have come, then fails.
type cappedBody struct {
	rc     io.ReadCloser
	left   int64
	limit  int64 // the cap left started at, for the error
	origin string
}

func (b *cappedBody) Read(p []byte) (int, error) {
	if b.left < 0 {
		return 0, fmt.Errorf("refusing the manifest from %s: it is over the %d bytes the provider reads: %w", b.origin, b.limit, errManifestTooLarge)
	}
	if int64(len(p)) > b.left+1 {
		p = p[:b.left+1]
	}
	n, err := b.rc.Read(p)
	b.left -= int64(n)
	if b.left < 0 {
		return 0, fmt.Errorf("refusing the manifest from %s: it is over the %d bytes the provider reads: %w", b.origin, b.limit, errManifestTooLarge)
	}
	return n, err
}

func (b *cappedBody) Close() error { return b.rc.Close() }

// replaceBody closes resp's body and gives it body in its place, with a
// copy of its headers that describes it.
func replaceBody(resp *http.Response, body, contentType string) {
	_ = resp.Body.Close()
	resp.Body = io.NopCloser(strings.NewReader(body))
	resp.ContentLength = int64(len(body))
	h := resp.Header.Clone()
	if h == nil {
		h = http.Header{}
	}
	resp.Header = h
	resp.Header.Del("Content-Length")
	resp.Header.Del("Content-Encoding")
	resp.Header.Set("Content-Type", contentType)
}

// isPingRequest reports whether req is go-containerregistry's registry
// discovery (transport.Ping): a GET of /v2/ with no query.
func isPingRequest(req *http.Request) bool {
	return req.Method == http.MethodGet && req.URL.Path == "/v2/" && req.URL.RawQuery == ""
}

// isTokenRequest reports whether req, or the request a redirect chain
// began with, is one of go-containerregistry's token exchanges: its OAuth
// POST (refreshOauth), a form carrying the refresh token, or its GET
// (refreshBasic), sent to the realm and service a registry's discovery
// named (crossHostTokens.discovered) or exactly the exchange a redirected
// read's challenge asks for (crossHostTokens.challenged). A GET with scope
// or service in its query is not enough: a foreign layer's descriptor URL,
// which go-containerregistry fetches directly, can carry either, and a
// realm another registry's challenge names can be any URL. A guard with no
// crossHost (a test's) records no realm, and takes any GET with scope or
// service in its query as a token GET.
func (g registryGuard) isTokenRequest(req *http.Request) bool {
	first := req
	for first.Response != nil && first.Response.Request != nil {
		first = first.Response.Request
	}
	switch first.Method {
	case http.MethodPost:
		ct, _, _ := mime.ParseMediaType(first.Header.Get("Content-Type"))
		return ct == "application/x-www-form-urlencoded"
	case http.MethodGet:
		if g.crossHost != nil {
			return g.crossHost.discoveredRealm(first.URL) || g.crossHost.exchangeChallenged(first.URL)
		}
		q := first.URL.Query()
		return q.Has("scope") || q.Has("service")
	}
	return false
}

// maxTokenResponseBytes caps the token response tokenResponse reads.
const maxTokenResponseBytes = 1 << 20

// tokenResponse returns resp, the answer to a token exchange, with its body
// only when it is 200 OK and carries a token. go-containerregistry puts the
// whole body in its error otherwise (transport.CheckError for an error
// status, "no token in bearer response" for a 200 without one), and a token
// service's body can echo the refresh token the OAuth form sent or carry a
// refresh token of its own, which redactURLQueries can't see in a JSON field.
// The status stays, so it still reaches the error.
//
// A token is offered to crossHost, which grants it to a redirected
// request's retry when it answers that request's challenge (issued).
//
// A 200 whose body isn't a JSON object passes unchanged, unread past its
// first bytes, whatever its size, and so does one that starts like an
// object but isn't valid JSON within the bytes read: it carries no token,
// and go-containerregistry's decoding error for it quotes at most one
// character. isTokenRequest tells a token GET by its URL alone (the
// client marks its token requests only with a context key internal to
// it, and sends them and a foreign layer's GET through the same
// transport), and a registry can name a URL as its realm that also serves
// a blob, a foreign layer's say, with scope and service in its query; that
// blob's bytes reach the client whole. A layer is gzip, zstd or tar, none
// of which is JSON.
func tokenResponse(req *http.Request, resp *http.Response, crossHost *crossHostTokens) (*http.Response, error) {
	// A redirect net/http follows, its Location already checked: the body
	// is discarded unread, so it is replaced unread, whatever its size.
	if isFollowedRedirect(resp.StatusCode) && resp.Header.Get("Location") != "" {
		replaceBody(resp, withheldTokenBody, "text/plain; charset=utf-8")
		return resp, nil
	}
	if resp.StatusCode == http.StatusOK {
		br := bufio.NewReaderSize(resp.Body, tokenSniffBytes)
		resp.Body = struct {
			io.Reader
			io.Closer
		}{br, resp.Body}
		if !startsJSONObject(br) {
			return resp, nil
		}
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenResponseBytes+1))
	if err != nil {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("reading the token response from %s (status %d): %w", guardOrigin(req.URL), resp.StatusCode, redactURLQueries(err))
	}
	// A 200 whose body isn't JSON (a tar whose first entry's name starts
	// with '{' has a NUL within its first 100 bytes) passes whole.
	if resp.StatusCode == http.StatusOK && notJSON(raw) {
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(raw), resp.Body), resp.Body}
		return resp, nil
	}
	_ = resp.Body.Close()
	if len(raw) > maxTokenResponseBytes {
		return nil, fmt.Errorf("refusing the token response from %s (status %d): it is over %d bytes", guardOrigin(req.URL), resp.StatusCode, maxTokenResponseBytes)
	}
	if resp.StatusCode != http.StatusOK {
		body, contentType := withheldTokenError(raw)
		replaceBody(resp, body, contentType)
		return resp, nil
	}
	tok, ok := bearerToken(raw)
	if !ok {
		// An empty object, so go-containerregistry's error says no token
		// came back and quotes nothing the service sent.
		replaceBody(resp, "{}", "application/json")
		return resp, nil
	}
	crossHost.issued(req, tok)
	replaceBody(resp, string(raw), resp.Header.Get("Content-Type"))
	return resp, nil
}

// notJSON reports whether raw, a body or its first bytes, isn't one JSON
// value: it has a syntax error, or anything but whitespace follows its first
// value (a tar whose first entry is named {} has NUL padding there). A
// truncated value is not a syntax error, so a token response over
// maxTokenResponseBytes is still refused rather than passed.
func notJSON(raw []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))
	var v json.RawMessage
	if err := dec.Decode(&v); err != nil {
		var se *json.SyntaxError
		return errors.As(err, &se) || (len(raw) <= maxTokenResponseBytes && !json.Valid(raw))
	}
	return len(bytes.TrimLeft(raw[dec.InputOffset():], " \t\r\n")) != 0
}

// tokenSniffBytes bounds the leading whitespace startsJSONObject skips.
const tokenSniffBytes = 4096

// startsJSONObject reports whether br's first byte after JSON whitespace,
// within tokenSniffBytes, is '{', reading nothing from br (it peeks). A body
// that is empty, or all whitespace that far, counts as one, so tokenResponse
// still reads it.
func startsJSONObject(br *bufio.Reader) bool {
	// Peek returns what it could read on a short body, with its error.
	b, _ := br.Peek(tokenSniffBytes)
	for _, c := range b {
		switch c {
		case ' ', '\t', '\r', '\n':
			continue
		default:
			return c == '{'
		}
	}
	return true
}

// anonymousExchange reports whether req, a token request, and every request
// of its redirect chain carried no credential: a GET with no Authorization
// header and no body, as go-containerregistry's exchange with
// authn.Anonymous sends.
func anonymousExchange(req *http.Request) bool {
	for r := req; r != nil; {
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "" || (r.Body != nil && r.Body != http.NoBody) {
			return false
		}
		if r.Response == nil {
			break
		}
		r = r.Response.Request
	}
	return true
}

// bearerToken returns the token go-containerregistry takes from raw, a token
// response's body (access_token, or else token), and whether raw decodes
// as its transport.Token, every field it reads, with one. A body that doesn't decode is replaced too: the
// decoding error go-containerregistry returns quotes a number that doesn't
// fit its field (an expires_in past an int, say), and a token service can
// put a credential there.
func bearerToken(raw []byte) (string, bool) {
	var tok transport.Token
	if json.Unmarshal(raw, &tok) != nil {
		return "", false
	}
	if tok.AccessToken != "" {
		return tok.AccessToken, true
	}
	return tok.Token, tok.Token != ""
}

// withheldTokenBody replaces the body of a token exchange's failure.
const withheldTokenBody = "(token response body withheld: a token service's error can repeat the credential it was sent)"

// registryErrorCodes are the distribution spec's error codes, the only
// ones a withheld token error keeps: any other text a token service puts in
// a code could be the credential it echoes.
var registryErrorCodes = map[string]bool{
	"BLOB_UNKNOWN": true, "BLOB_UPLOAD_INVALID": true, "BLOB_UPLOAD_UNKNOWN": true,
	"DIGEST_INVALID": true, "MANIFEST_BLOB_UNKNOWN": true, "MANIFEST_INVALID": true,
	"MANIFEST_UNKNOWN": true, "NAME_INVALID": true, "NAME_UNKNOWN": true,
	"SIZE_INVALID": true, "UNAUTHORIZED": true, "DENIED": true, "UNSUPPORTED": true,
	"TOOMANYREQUESTS": true, "MANIFEST_UNVERIFIED": true, "TAG_INVALID": true,
	// go-containerregistry retries a write that fails with only these
	// (transport.Error.Temporary), with BLOB_UPLOAD_INVALID and
	// TOOMANYREQUESTS above.
	"UNKNOWN": true, "UNAVAILABLE": true,
}

// withheldTokenError returns the body and content type that replace a
// token exchange's error body raw (see withheldErrorCodes).
func withheldTokenError(raw []byte) (string, string) {
	return withheldErrorCodes(raw, withheldTokenBody)
}

// withheldUploadBody replaces the error body of a write to a URL with a
// query that has no registry error codes.
const withheldUploadBody = "(response body withheld: the upload URL has a query, a signed one say, which the body may repeat)"

// writeErrorResponse returns resp, an error answering req, a write to a URL
// with a query, with its body reduced to its registry error codes.
func writeErrorResponse(req *http.Request, resp *http.Response) (*http.Response, error) {
	// A redirect net/http follows, its Location already checked: the body
	// is discarded unread, so it is replaced unread, and a short or slow
	// one doesn't stop the client following it.
	if isFollowedRedirect(resp.StatusCode) && resp.Header.Get("Location") != "" {
		replaceBody(resp, withheldUploadBody, "text/plain; charset=utf-8")
		return resp, nil
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenResponseBytes+1))
	_ = resp.Body.Close()
	if err != nil {
		return nil, fmt.Errorf("reading the error response from %s (status %d): %w", guardOrigin(req.URL), resp.StatusCode, redactURLQueries(err))
	}
	if len(raw) > maxTokenResponseBytes {
		raw = nil
	}
	body, contentType := withheldErrorCodes(raw, withheldUploadBody)
	replaceBody(resp, body, contentType)
	return resp, nil
}

// withheldErrorCodes returns the body and content type that replace an
// error body raw whose text can repeat a credential. A registry error
// document keeps each error's code, the diagnostic go-containerregistry
// prints first, and drops its message and detail, which can repeat what
// the request sent; anything else is replaced by withheld.
func withheldErrorCodes(raw []byte, withheld string) (string, string) {
	var doc struct {
		Errors []struct {
			Code string `json:"code"`
		} `json:"errors"`
	}
	if json.Unmarshal(raw, &doc) != nil || len(doc.Errors) == 0 {
		return withheld, "text/plain; charset=utf-8"
	}
	type safeError struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	out := struct {
		Errors []safeError `json:"errors"`
	}{}
	for _, e := range doc.Errors {
		if !registryErrorCodes[e.Code] {
			return withheld, "text/plain; charset=utf-8"
		}
		out.Errors = append(out.Errors, safeError{Code: e.Code, Message: "(message withheld)"})
	}
	b, err := json.Marshal(out)
	if err != nil {
		return withheld, "text/plain; charset=utf-8"
	}
	return string(b), "application/json"
}

// withheldBody replaces the body of a non-200 response that registryGuard
// withholds.
const withheldBody = "(response body withheld: the request's URL has a query the registry client didn't set, which the body may repeat)"

// realmQuery reports whether req, sent directly rather than by a redirect,
// has a query that go-containerregistry didn't build: its registry reads
// send none, and its token GET (refreshBasic) sets only scope and service
// over the realm's own query. Its OAuth token POST (refreshOauth) sends the
// realm URL as the challenge gave it, so the query of a token request
// other than a GET is the realm's. The client's other writes carry only
// queries it set (a blob mount's mount and from, an upload commit's
// digest) or the registry's own upload Location (_state, say, or a signed
// object store URL); RoundTrip keeps only the registry error codes of
// their error bodies (writeErrorResponse).
func (g registryGuard) realmQuery(req *http.Request) bool {
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		return req.URL.RawQuery != "" && g.isTokenRequest(req)
	}
	for k := range req.URL.Query() {
		if k != "scope" && k != "service" {
			return true
		}
	}
	return false
}

// sameOrigin reports whether the transport dials a and b at the same
// origin: scheme, the host in the ASCII form net/http looks up (IDNA's
// lookup profile), and the effective port, a default one explicit or not.
// A host with no lookup form is never the same origin, so a body never
// follows a redirect whose destination can't be told apart.
func sameOrigin(a, b *url.URL) bool {
	ka, oka := hostOrigin(a)
	kb, okb := hostOrigin(b)
	return oka && okb && ka == kb
}

// sameAuthority reports whether a and b carry the same scheme and the
// same Host header, exactly as net/http writes it
// (httpguts.PunycodeHostPort): an IP literal as spelled, a default port
// only when the URL names it, letters in their case. A gateway can route
// on that header as sent (an nginx map of $http_host, an Envoy virtual
// host with its port), so [2001:db8::1] and [2001:db8:0::1], or
// token.example and token.example:443, are other authorities though they
// dial the same; a fullwidth letter, which looks up as its ASCII one, is
// sent as raw Punycode, another authority too. It is compared apart from
// sameOrigin, which checks the dial target.
func sameAuthority(a, b *url.URL) bool {
	ha, oka := hostHeader(a)
	hb, okb := hostHeader(b)
	return oka && okb && strings.EqualFold(a.Scheme, b.Scheme) && ha == hb
}

// hostHeader returns the Host header net/http writes for u, and false if
// u has no host or net/http can't write one.
func hostHeader(u *url.URL) (string, bool) {
	if u.Host == "" {
		return "", false
	}
	h, err := httpguts.PunycodeHostPort(u.Host)
	return h, err == nil
}

// sentAuthority returns r's URL with the authority net/http sends in its
// Host header: r.Host when set (net/http keeps it across a relative
// redirect), else the URL's.
func sentAuthority(r *http.Request) *url.URL {
	if r.Host == "" {
		return r.URL
	}
	u := *r.URL
	u.Host = r.Host
	return &u
}

// hostOrigin returns the target the transport dials for u: its scheme,
// its host in IDNA's lookup form and its effective port, and false if
// its host has no lookup form.
// strings.EqualFold is no substitute: it matches the final and medial
// sigma (ς, σ), which IDNA keeps apart as two DNS names.
func hostOrigin(u *url.URL) (string, bool) {
	scheme := strings.ToLower(u.Scheme)
	// An IP literal is dialed in its canonical form; IDNA would refuse an
	// IPv6 literal's colons. netip keeps an IPv4-mapped IPv6 address in
	// its own form, apart from the IPv4 address: a proxy can route the two
	// elsewhere.
	var host string
	if addr, err := netip.ParseAddr(u.Hostname()); err == nil {
		host = addr.String()
	} else {
		h, err := idna.Lookup.ToASCII(u.Hostname())
		if err != nil || h == "" {
			return "", false
		}
		host = h
	}
	port := u.Port()
	if port == "" {
		switch scheme {
		case "https":
			port = "443"
		case "http":
			port = "80"
		default:
			return "", false
		}
	}
	return scheme + "://" + net.JoinHostPort(strings.ToLower(host), port), true
}

// isFollowedRedirect reports whether net/http's client follows a response
// with status code, and so parses its Location (http.redirectBehavior).
func isFollowedRedirect(code int) bool {
	switch code {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	}
	return false
}

// redactURLQueries is registrytransport.RedactURLQueries.
func redactURLQueries(err error) error { return registrytransport.RedactURLQueries(err) }

// redirectTarget names a redirect's destination for an error: its scheme,
// and plain HTTP's origin, but never its path or query.
func redirectTarget(u *url.URL) string {
	if strings.EqualFold(u.Scheme, "http") && u.Host != "" {
		return "plain HTTP at " + guardOrigin(u)
	}
	return fmt.Sprintf("a %q URL", strings.ToLower(u.Scheme))
}

// guardOrigin names u in registryGuard's errors by its scheme and host
// only. A refused request can be a redirect to a presigned blob URL, whose
// query carries a signature that URL.Redacted keeps, and net/http and
// go-containerregistry put the guard's error, unredacted, into the error
// the load returns and Terraform shows.
func guardOrigin(u *url.URL) string {
	return (&url.URL{Scheme: u.Scheme, Host: u.Host}).String()
}

// isLoopback reports whether host is localhost, a *.localhost name (RFC
// 6761 reserves both for loopback), either with a trailing root dot, or a
// loopback address. The transport
// under the guard (registrytransport.New) dials plain HTTP only to an
// address that is loopback once resolved, whatever the name.
func isLoopback(host string) bool {
	// A fully qualified name's one root dot ("localhost.") names the same
	// host.
	if h := strings.TrimSuffix(strings.ToLower(host), "."); h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Registry is the keychain and user agent a load reads its image with
// (Host.Registry). They are all a caller supplies: remoteImage builds the
// rest of the read's options itself, so no caller can give a load a
// transport or a puller (remote.Reuse, which would read with its own
// transport) that skips registryGuard.
type Registry struct {
	// Keychain resolves the registry's credentials. Nil means
	// dockerauth.Keychain: Docker's config, as authn.DefaultKeychain reads
	// it, with any credential helper run under the read's context.
	Keychain authn.Keychain
	// UserAgent is sent with each registry request. Empty means
	// go-containerregistry's own.
	UserAgent string
}

// options returns the read options for reg: its keychain and user agent,
// the transport (registryGuard over registryTransport) and ctx.
func (reg Registry) options(ctx context.Context) []remote.Option {
	kc := reg.Keychain
	if kc == nil {
		kc = dockerauth.Keychain
	}
	opts := []remote.Option{
		remote.WithAuthFromKeychain(kc),
		remote.WithTransport(registryGuard{inner: registryTransport, crossHost: &crossHostTokens{}}),
		remote.WithContext(ctx),
	}
	if reg.UserAgent != "" {
		opts = append(opts, remote.WithUserAgent(reg.UserAgent))
	}
	return opts
}

// remoteImage reads ref from its registry with reg (see Registry.options).
// For an index it selects the image for platform (see
// imageFromIndex), not with remote.WithPlatform: that takes the first
// child whose OS and architecture match, whatever its variant. A single
// image is checked the same way, by its config (see configMatches), so an
// image for another platform, or an artifact that is not an image (see
// isRunnable), fails here, before anything is sent.
func remoteImage(ctx context.Context, ref name.Reference, platform ocispec.Platform, reg Registry) (ggcrv1.Image, error) {
	// One puller reads the image and any index children, so the registry
	// is pinged and its token exchanged once per repository, not per read.
	puller, err := remote.NewPuller(reg.options(ctx)...)
	if err != nil {
		return nil, fmt.Errorf("reading %s from its registry: %w", ref, err)
	}
	desc, err := puller.Get(ctx, ref)
	if err != nil {
		return nil, fmt.Errorf("reading %s from its registry: %w", ref, err)
	}
	// The media type is the registry's Content-Type as it came, and the
	// image read from desc keeps it as its own (ggcr's remoteImage), so it
	// goes into the archive's index.json. The containerd store matches
	// that descriptor's mediaType whole, so it can't walk an image whose
	// type carries a parameter, such as "; charset=utf-8", or is generic,
	// such as "application/json" (see manifestMediaType).
	desc.MediaType, err = manifestMediaType(desc.MediaType, desc.Manifest)
	if err != nil {
		return nil, fmt.Errorf("reading %s from its registry: %w", ref, err)
	}
	if !desc.MediaType.IsIndex() {
		img, err := desc.Image()
		if err != nil {
			return nil, fmt.Errorf("reading %s from its registry: %w", ref, err)
		}
		if err := isRunnable(img); err != nil {
			return nil, fmt.Errorf("%s can't be run: %w", ref, err)
		}
		if err := checkConfigSize(img); err != nil {
			return nil, fmt.Errorf("%s can't be loaded over ssh: %w", ref, err)
		}
		if err := configMatches(img, platform); err != nil {
			return nil, fmt.Errorf("%s can't run on the daemon's platform %s: %w", ref, platforms.FormatAll(platform), err)
		}
		return img, nil
	}
	idx, err := desc.ImageIndex()
	if err != nil {
		return nil, fmt.Errorf("reading %s from its registry: %w", ref, err)
	}
	walk := &indexWalk{ctx: ctx, repo: ref.Context(), puller: puller}
	if err := walk.count(desc.Manifest); err != nil {
		return nil, fmt.Errorf("selecting %s for the daemon's platform %s: %w", ref, platforms.FormatAll(platform), err)
	}
	img, err := imageFromIndex(idx, platform, walk)
	if err != nil {
		return nil, fmt.Errorf("selecting %s for the daemon's platform %s: %w", ref, platforms.FormatAll(platform), err)
	}
	return img, nil
}

// canonicalMediaType returns mt without parameters, in lower case, as
// mime.ParseMediaType gives it: a registry may serve a manifest as
// "application/vnd.oci.image.manifest.v1+json; charset=utf-8", which the
// distribution spec lets a client read as the type alone. A malformed
// parameter is dropped too ("; charset" with no value). A type that
// doesn't parse, an empty one included, is returned as it is.
func canonicalMediaType(mt types.MediaType) types.MediaType {
	base, _, err := mime.ParseMediaType(string(mt))
	if err != nil && (base == "" || !errors.Is(err, mime.ErrInvalidMediaParameter)) {
		return mt
	}
	return types.MediaType(base)
}

// manifestMediaType returns the media type to read a manifest the
// registry served as served, with raw as its body: served without its
// parameters (see canonicalMediaType) if that is a manifest or index type,
// and otherwise the manifest's own mediaType member if that is one. A
// static registry or a proxy may serve a manifest as a generic type, such
// as "application/json", which go-containerregistry reads as an image
// whatever it is (Descriptor.Image), and which the containerd store can't
// walk once it is in the archive's index.json. When neither names a
// manifest or index type, it returns an error, before anything is sent.
func manifestMediaType(served types.MediaType, raw []byte) (types.MediaType, error) {
	if mt := canonicalMediaType(served); isManifestType(mt) {
		return mt, nil
	}
	var doc struct {
		MediaType types.MediaType `json:"mediaType"`
	}
	if err := json.Unmarshal(raw, &doc); err == nil && isManifestType(doc.MediaType) {
		return doc.MediaType, nil
	}
	return "", fmt.Errorf("the registry served the manifest as %q, and the manifest names no image or index media type of its own", served)
}

// isManifestType reports whether mt is an image manifest or index type,
// schema 1's included, which desc.Image then refuses with its own error.
func isManifestType(mt types.MediaType) bool {
	switch mt {
	case types.OCIManifestSchema1, types.DockerManifestSchema2,
		types.OCIImageIndex, types.DockerManifestList,
		types.DockerManifestSchema1, types.DockerManifestSchema1Signed:
		return true
	}
	return false
}

// errNoMatch is returned when an index has no image for the platform.
var errNoMatch = errors.New("no image for the platform")

// errNotRunnable is returned for a manifest whose config is not an image
// config: an artifact, such as an attestation or an SBOM, that an index
// may list beside its images, with or without a platform.
var errNotRunnable = errors.New("not a runnable image")

// imageFromIndex returns the image idx has for platform, as Docker's pull
// (distribution.pullManifestList) finds it: the first of the candidates
// selectManifest gives whose config is for the platform too (see
// configMatches), skipping a nested index without a match, any manifest
// type that is not an image or an index, and any image manifest whose
// config is not an image config (see isRunnable), without parsing that
// config. A child the index lists with no platform is chosen only by its
// config. walk reads each child, and bounds the selection as a whole (see
// indexWalk); idx's own manifest is already counted.
func imageFromIndex(idx ggcrv1.ImageIndex, platform ocispec.Platform, walk *indexWalk) (ggcrv1.Image, error) {
	m, err := idx.IndexManifest()
	if err != nil {
		return nil, err
	}
	var skipped []string
	for _, desc := range selectManifest(m.Manifests, platform) {
		switch {
		case desc.MediaType.IsImage():
			child, err := walk.fetch(idx, m.Manifests, desc)
			if err != nil {
				return nil, err
			}
			img, err := child.Image()
			if err != nil {
				return nil, err
			}
			if err := isRunnable(img); errors.Is(err, errNotRunnable) {
				skipped = append(skipped, fmt.Sprintf("%s (%v)", desc.Digest, err))
				continue
			} else if err != nil {
				return nil, err
			}
			if err := checkConfigSize(img); err != nil {
				return nil, fmt.Errorf("%s: %w", desc.Digest, err)
			}
			if err := configMatches(img, platform); errors.Is(err, errNoMatch) {
				skipped = append(skipped, fmt.Sprintf("%s (%v)", desc.Digest, err))
				continue
			} else if err != nil {
				return nil, err
			}
			return img, nil
		case desc.MediaType.IsIndex():
			if walk.depth+1 > maxIndexDepth {
				return nil, fmt.Errorf("refusing %s: it nests indexes more than %d deep", desc.Digest, maxIndexDepth)
			}
			d, err := walk.fetch(idx, m.Manifests, desc)
			if err != nil {
				return nil, err
			}
			child, err := d.ImageIndex()
			if err != nil {
				return nil, err
			}
			walk.depth++
			img, err := imageFromIndex(child, platform, walk)
			walk.depth--
			if errors.Is(err, errNoMatch) {
				continue
			}
			return img, err
		}
	}
	err = fmt.Errorf("%w: the index has %s", errNoMatch, indexPlatforms(m.Manifests))
	if len(skipped) > 0 {
		err = fmt.Errorf("%w; skipped %s", err, strings.Join(skipped, ", "))
	}
	return nil, err
}

// maxIndexDepth is how deep a load follows indexes nested in the one it
// reads, and maxIndexManifests and maxIndexBytes are how many manifests,
// indexes and images, and how many bytes of them, it reads to select one
// image from an index. maxManifestBytes caps each manifest, but not the
// walk: each index stays parsed while its children are read, and a
// registry can nest one index in another, or list many, without end.
// Docker's pull follows no nested index; multi-platform images list a few
// dozen manifests at most. Tests lower these.
var (
	maxIndexDepth           = 4
	maxIndexManifests       = 256
	maxIndexBytes     int64 = 16 << 20
)

// indexWalk reads the children imageFromIndex selects, from repo with
// puller under ctx, and counts what it reads for one selection.
type indexWalk struct {
	ctx       context.Context
	repo      name.Repository
	puller    *remote.Puller
	depth     int // indexes below the first
	manifests int
	bytes     int64
}

// errIndexLimit returns the error for a walk past its limits.
func errIndexLimit() error {
	return fmt.Errorf("refusing the index: selecting an image from it read more than %d manifests or %d bytes of them", maxIndexManifests, maxIndexBytes)
}

// count counts raw, a manifest the walk has read whole, and returns an
// error once the walk is past its limits.
func (w *indexWalk) count(raw []byte) error {
	w.manifests++
	w.bytes += int64(len(raw))
	if w.manifests > maxIndexManifests || w.bytes > maxIndexBytes {
		return errIndexLimit()
	}
	return nil
}

// indexChild is a child manifest the walk has read and checked, as
// remote.Descriptor gives it.
type indexChild interface {
	Image() (ggcrv1.Image, error)
	ImageIndex() (ggcrv1.ImageIndex, error)
}

// embeddedChild is a child whose manifest its index carries in the
// descriptor's data member: the index's own lookup by digest reads it from
// there, with the registry reading only its config and layers.
type embeddedChild struct {
	idx    ggcrv1.ImageIndex
	digest ggcrv1.Hash
}

func (e embeddedChild) Image() (ggcrv1.Image, error)           { return e.idx.Image(e.digest) }
func (e embeddedChild) ImageIndex() (ggcrv1.ImageIndex, error) { return e.idx.ImageIndex(e.digest) }

// fetch returns the manifest want, a descriptor of idx, whose manifests
// are listed, checked against the walk's limits and want's type (see
// childType). A manifest want carries in its data member, as OCI lets a
// descriptor embed its content, is checked against want's digest and size
// and read from there, as go-containerregistry's own lookup does; any
// other is read from the registry by its digest. The read is refused once
// the walk has read maxIndexManifests, and capped at the bytes left of
// maxIndexBytes.
//
// It refuses a manifest served as an index for an image descriptor, or the
// other way round: go-containerregistry's idx.Image and idx.ImageIndex
// look a digest up again by its first descriptor, and Descriptor.Image
// selects from an index it was served with its own recursion, past the
// walk's limits. Reading the selected descriptor here, an index that lists
// one digest under two types, or a registry that serves another, gets no
// further than this read. An embedded manifest is read through idx's
// lookup by digest, which takes the first descriptor listing it, so it is
// used only when that descriptor is want's type and embeds it too.
func (w *indexWalk) fetch(idx ggcrv1.ImageIndex, listed []ggcrv1.Descriptor, want ggcrv1.Descriptor) (indexChild, error) {
	left := maxIndexBytes - w.bytes
	if w.manifests >= maxIndexManifests || left <= 0 {
		return nil, errIndexLimit()
	}
	if want.Data != nil {
		if err := verifyEmbedded(want); err != nil {
			return nil, err
		}
		if err := w.count(want.Data); err != nil {
			return nil, err
		}
		if _, err := childType(want, want.MediaType, want.Data); err != nil {
			return nil, err
		}
		for _, d := range listed {
			if d.Digest != want.Digest {
				continue
			}
			if d.MediaType != want.MediaType || d.Data == nil {
				return nil, fmt.Errorf("refusing %s: the index embeds it as %s, and lists it first as %s without its content", want.Digest, want.MediaType, d.MediaType)
			}
			break
		}
		return embeddedChild{idx: idx, digest: want.Digest}, nil
	}
	d, err := w.puller.Get(withManifestLimit(w.ctx, left), w.repo.Digest(want.Digest.String()))
	if err != nil {
		if errors.Is(err, errManifestTooLarge) && left < maxManifestBytes {
			return nil, errIndexLimit()
		}
		return nil, err
	}
	if err := w.count(d.Manifest); err != nil {
		return nil, err
	}
	mt, err := childType(want, d.MediaType, d.Manifest)
	if err != nil {
		return nil, err
	}
	d.MediaType = mt
	return d, nil
}

// verifyEmbedded checks want's data member against its digest and size.
func verifyEmbedded(want ggcrv1.Descriptor) error {
	hasher, err := ggcrv1.Hasher(want.Digest.Algorithm)
	if err != nil {
		return fmt.Errorf("refusing %s: %w", want.Digest, err)
	}
	hasher.Write(want.Data)
	h := ggcrv1.Hash{Algorithm: want.Digest.Algorithm, Hex: hex.EncodeToString(hasher.Sum(nil))}
	if h != want.Digest || int64(len(want.Data)) != want.Size {
		return fmt.Errorf("refusing %s: the content the index embeds for it is %s, %d bytes, and the descriptor says %d bytes", want.Digest, h, len(want.Data), want.Size)
	}
	return nil
}

// childType returns the media type of raw, the manifest of want served as
// served (see manifestMediaType), or want's own type when served is no
// manifest type and raw names none, as go-containerregistry's lookup takes
// a child's type from its index. It refuses an index for an image
// descriptor or the other way round.
func childType(want ggcrv1.Descriptor, served types.MediaType, raw []byte) (types.MediaType, error) {
	var doc struct {
		MediaType types.MediaType `json:"mediaType"`
	}
	_ = json.Unmarshal(raw, &doc)
	mt, err := manifestMediaType(served, raw)
	if err != nil {
		if doc.MediaType != "" || !isManifestType(want.MediaType) {
			return "", fmt.Errorf("%s: %w", want.Digest, err)
		}
		mt = want.MediaType
	}
	if mt.IsIndex() != want.MediaType.IsIndex() || (isManifestType(doc.MediaType) && doc.MediaType.IsIndex() != want.MediaType.IsIndex()) {
		got := mt
		if mt.IsIndex() == want.MediaType.IsIndex() {
			got = doc.MediaType
		}
		return "", fmt.Errorf("refusing %s: the index lists it as %s, and the registry served it as %s", want.Digest, want.MediaType, got)
	}
	return mt, nil
}

// selectManifest returns the descriptors of an index that may run on
// platform, in index order: those platforms.OnlyStrict(platform) matches,
// then any with no platform, which configMatches then decides on.
// OnlyStrict takes the same architecture at the same variant: amd64 (v1)
// for an amd64 daemon, arm64 (v8) for an arm64 one. platforms.Only, which
// Docker's pull uses, also takes 386 for amd64, and arm/v8 down to arm/v5
// for arm64. Neither is safe to assume: an amd64 kernel can be built
// without 32-bit support, and Neoverse V2 cores, the GH200's, run no
// 32-bit code at EL0. A variant above the platform's, such as amd64/v3,
// never matches.
func selectManifest(manifests []ggcrv1.Descriptor, platform ocispec.Platform) []ggcrv1.Descriptor {
	m := platforms.OnlyStrict(platform)
	var matches, unknown []ggcrv1.Descriptor
	for _, desc := range manifests {
		switch p := ociPlatform(desc.Platform); {
		case p == nil:
			unknown = append(unknown, desc)
		case m.Match(*p):
			matches = append(matches, desc)
		}
	}
	return append(matches, unknown...)
}

// isRunnable returns nil if img's manifest names an image config, which
// carries the platform and the rootfs a container runs from, and an error
// wrapping errNotRunnable if it names any other config, as an artifact
// manifest does: that config, which may be binary or empty, is not read.
// An error reading the manifest is returned as it is.
func isRunnable(img ggcrv1.Image) error {
	m, err := img.Manifest()
	if err != nil {
		return fmt.Errorf("reading the image manifest: %w", err)
	}
	switch mt := m.Config.MediaType; mt {
	case types.OCIConfigJSON, types.DockerConfigJSON:
		return nil
	default:
		return fmt.Errorf("%w: its config's media type is %q, not an image config", errNotRunnable, mt)
	}
}

// checkManifest returns nil if img's manifest is one JSON document, with
// nothing after it, that has no member naming another manifest format,
// and otherwise an error. The archive carries the registry's manifest as
// it is, and the containerd store checks it as validateMediaType does
// (containerd core/images/image.go), but only once the daemon has read the
// archive:
//   - It parses the manifest whole (json.Unmarshal). go-containerregistry's
//     Manifest decodes only the first JSON value, so a manifest followed by
//     another value passes every other check here.
//   - It refuses an image manifest with a manifests member, an index's, or
//     whose mediaType member names an index type, and any manifest with an
//     fsLayers member, schema 1's, whatever their value, null or empty
//     included. Registries accept these and go-containerregistry ignores
//     them: the read goes by the registry's Content-Type. Like containerd,
//     this decodes the members as json.RawMessage and string, so a key
//     matches whatever its case, and a null value counts as present.
//
// It also refuses a manifest whose config, layer or subject descriptor
// lists download URLs (an OCI descriptor's urls member), null or empty
// excepted. Such a URL can carry a signed storage token, such as a
// container-scoped SAS token, and the archive sends the manifest whole,
// which the containerd store keeps on the host, where code running there
// could read it and use the token while it is valid. The error names the
// descriptor, never the URL. Such an image must be republished without
// the URLs, or pulled by the daemon.
func checkManifest(img ggcrv1.Image) error {
	raw, err := img.RawManifest()
	if err != nil {
		return fmt.Errorf("reading the image manifest: %w", err)
	}
	var doc struct {
		MediaType string          `json:"mediaType,omitempty"`
		Manifests json.RawMessage `json:"manifests,omitempty"`
		FSLayers  json.RawMessage `json:"fsLayers,omitempty"`
		Config    *urlsMember     `json:"config,omitempty"`
		Layers    []*urlsMember   `json:"layers,omitempty"`
		Subject   *urlsMember     `json:"subject,omitempty"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("its manifest is not a single JSON document, which Docker's image load requires: %w", err)
	}
	if len(doc.FSLayers) != 0 {
		return errors.New("its manifest has an fsLayers member, schema 1's, which the containerd image store refuses")
	}
	if len(doc.Manifests) != 0 {
		return errors.New("its manifest has a manifests member, an index's, which the containerd image store refuses as an index")
	}
	switch mt := types.MediaType(doc.MediaType); mt {
	case types.OCIImageIndex, types.DockerManifestList:
		return fmt.Errorf("its manifest's mediaType member is %q, an index type, which the containerd image store refuses", mt)
	}
	if err := checkRepeatedMembers(raw); err != nil {
		return err
	}
	const republish = "lists download URLs (urls), which may carry signed storage tokens and would be copied to the host with the manifest; republish the image without them, or have the daemon pull it"
	if doc.Config.hasURLs() {
		return errors.New("its manifest's config descriptor " + republish)
	}
	for i, l := range doc.Layers {
		if l.hasURLs() {
			return fmt.Errorf("its manifest's layer %d descriptor %s", i, republish)
		}
	}
	if doc.Subject.hasURLs() {
		return errors.New("its manifest's subject descriptor " + republish)
	}
	return nil
}

// checkRepeatedMembers returns an error if any object in raw, a JSON
// document, names a member twice, names compared as Go's encoding/json
// matches them to fields: whatever their case. Go keeps a repeated
// member's last value, so a descriptor with "urls":[...] and then
// "urls":null, or a manifest with a second, empty layers member, would
// pass checkManifest while the archive still sends the manifest as the
// registry served it, the first value and all. The error names neither
// the member nor its value, either of which may carry a signed URL.
func checkRepeatedMembers(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	// exact is true for an object that decodes into a Go map, annotations,
	// whose keys encoding/json compares exactly: two keys differing only
	// in case are two entries, as Docker's import keeps them. A struct's
	// members match its fields case-insensitively, so they are folded.
	var walk func(exact bool) error
	walk = func(exact bool) error {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		switch tok {
		case json.Delim('{'):
			seen := map[string]bool{}
			for dec.More() {
				k, err := dec.Token()
				if err != nil {
					return err
				}
				key, _ := k.(string)
				f := key
				if !exact {
					f = foldName(key)
				}
				if seen[f] {
					return errRepeatedMember
				}
				seen[f] = true
				if err := walk(!exact && f == foldName("annotations")); err != nil {
					return err
				}
			}
			_, err = dec.Token() // }
			return err
		case json.Delim('['):
			for dec.More() {
				if err := walk(false); err != nil {
					return err
				}
			}
			_, err = dec.Token() // ]
			return err
		}
		return nil
	}
	if err := walk(false); err != nil {
		if errors.Is(err, errRepeatedMember) {
			return errors.New("its manifest has an object that names a member twice, whose first value the archive would send while this check reads the last; republish the image without repeated members")
		}
		return fmt.Errorf("reading the image manifest: %w", err)
	}
	return nil
}

var errRepeatedMember = errors.New("repeated member")

// foldName returns s with each rune replaced by the least rune of its
// Unicode simple case-folding orbit, so two names that strings.EqualFold
// matches, as Go's encoding/json matches a member to a field, give the
// same result.
func foldName(s string) string {
	var b strings.Builder
	for _, r := range s {
		least := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			least = min(least, f)
		}
		b.WriteRune(least)
	}
	return b.String()
}

// urlsMember is the urls member of an OCI descriptor, decoded raw so that
// any value but null or an empty array counts, whatever its type.
type urlsMember struct {
	URLs json.RawMessage `json:"urls,omitempty"`
}

func (d *urlsMember) hasURLs() bool {
	if d == nil || len(d.URLs) == 0 {
		return false
	}
	var v []json.RawMessage
	if err := json.Unmarshal(d.URLs, &v); err == nil && len(v) == 0 {
		return false // null or []
	}
	return true
}

// checkConfig returns nil if img's config is one JSON document, with
// nothing after it, that lists one diff ID for each layer img's manifest
// names, and otherwise an error saying which it is not. Both image stores
// refuse an archive that fails either, but only once the daemon has read
// it, and loadImage's caller can send it again under the host lock:
//   - The classic store parses the config whole (image.NewFromJSON, with
//     json.Unmarshal) and refuses a manifest.json entry whose layer count
//     differs from the config's diff IDs (moby image/tarexport/load.go).
//   - The containerd store parses the config whole (json.Unmarshal) and
//     refuses an image whose layer and diff ID counts differ (containerd
//     core/unpack/unpacker.go).
//
// go-containerregistry's ConfigFile decodes only the config's first JSON
// value, so a config followed by another value passes configMatches and
// checkDigests; this reads the raw config instead. The config must have a
// rootfs, null or missing refused, whatever its layers: the classic store
// decodes rootfs into a pointer and refuses a nil one (moby image.NewFromJSON),
// and Go leaves a value field as it was on null, so a later "rootfs": null
// would otherwise keep an earlier rootfs's diff IDs here. A layerless image,
// with a rootfs that lists no diff IDs, is loadable.
func checkConfig(img ggcrv1.Image) error {
	raw, err := img.RawConfigFile()
	if err != nil {
		return fmt.Errorf("reading the image config: %w", err)
	}
	var cfg ggcrv1.ConfigFile
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return fmt.Errorf("its config is not a single JSON document, which Docker's image load requires: %w", err)
	}
	var root struct {
		RootFS *ggcrv1.RootFS `json:"rootfs"`
	}
	if err := json.Unmarshal(raw, &root); err != nil {
		return fmt.Errorf("reading the image config's rootfs: %w", err)
	}
	if root.RootFS == nil {
		return errors.New("its config has no rootfs, or a null one, which Docker's classic image store refuses")
	}
	m, err := img.Manifest()
	if err != nil {
		return fmt.Errorf("reading the image manifest: %w", err)
	}
	if layers, diffIDs := len(m.Layers), len(root.RootFS.DiffIDs); layers != diffIDs {
		return fmt.Errorf("its manifest names %d layers but its config lists %d diff IDs, and Docker's image load requires one diff ID for each layer", layers, diffIDs)
	}
	return nil
}

// checkDigests returns nil if every blob img's manifest names, its config
// and its layers, is named by a SHA-256 digest, as is every layer diff ID
// its config lists, and otherwise an error naming the first that is not.
// Docker's image load can't resolve any other digest, whatever the
// archive's layout says:
//   - The containerd store's importer (containerd v2
//     core/images/archive/importer.go, onUntarBlob) stores each file of the
//     archive under the SHA-256 of its content and ignores its path, so a
//     manifest that names its config or a layer by a SHA-512 digest points
//     at content the store does not have.
//   - Both stores check each layer they unpack against the config's diff
//     IDs with a SHA-256 digester (moby layer/layer_store.go, containerd
//     core/unpack/unpacker.go).
//
// The manifest itself may have any digest: the archive names it by its
// SHA-256 (writeArchive). Rewriting the manifest to SHA-256 digests would
// make an image the registry does not have, with another manifest digest
// for the containerd store's ID, so an image named otherwise is refused
// before anything is sent.
func checkDigests(img ggcrv1.Image) error {
	m, err := img.Manifest()
	if err != nil {
		return fmt.Errorf("reading the image manifest: %w", err)
	}
	var bad []string
	if m.Config.Digest.Algorithm != "sha256" {
		bad = append(bad, "its config "+m.Config.Digest.String())
	}
	for i, l := range m.Layers {
		if l.Digest.Algorithm != "sha256" {
			bad = append(bad, fmt.Sprintf("layer %d %s", i, l.Digest))
		}
	}
	cfg, err := img.ConfigFile()
	if err != nil {
		return fmt.Errorf("reading the image config: %w", err)
	}
	for i, d := range cfg.RootFS.DiffIDs {
		if d.Algorithm != "sha256" {
			bad = append(bad, fmt.Sprintf("layer %d's diff ID %s", i, d))
		}
	}
	if len(bad) == 0 {
		return nil
	}
	first := bad[0]
	if len(bad) > 1 {
		first = fmt.Sprintf("%s and %d more", first, len(bad)-1)
	}
	return fmt.Errorf("it names %s by a digest other than sha256, and Docker's image load resolves an archive's blobs and layers only by their SHA-256 digests; have the daemon pull it, without load_images_over_ssh, or publish it with SHA-256 digests", first)
}

// configMatches returns nil if img's config is for platform, under the
// same rule as selectManifest, and an error wrapping errNoMatch if not.
// The index's descriptor platform is the index's claim; the config is the
// image's own. A config with no OS or architecture does not match.
func configMatches(img ggcrv1.Image, platform ocispec.Platform) error {
	cfg, err := img.ConfigFile()
	if err != nil {
		return fmt.Errorf("reading the image config: %w", err)
	}
	p := ocispec.Platform{OS: cfg.OS, Architecture: cfg.Architecture, Variant: cfg.Variant}
	if p.OS == "" || p.Architecture == "" {
		return fmt.Errorf("%w: its config names no platform (os %q, architecture %q)", errNoMatch, p.OS, p.Architecture)
	}
	if !platforms.OnlyStrict(platform).Match(p) {
		return fmt.Errorf("%w: its config is for %s", errNoMatch, platforms.FormatAll(p))
	}
	return nil
}

// maxConfigBytes is the largest image config blob a load reads. An image's
// config is a few kilobytes, its history and labels included; tests lower
// this. It bounds the config read from the registry. A config embedded in
// the manifest's config descriptor (its data member) is decoded with the
// manifest, which maxManifestBytes caps before it is decoded, and
// checkConfigSize still refuses a manifest that gives its config a size
// over this one before anything is sent.
var maxConfigBytes int64 = 8 << 20

// checkConfigSize returns an error if img's manifest gives its config a
// size above maxConfigBytes, or a negative one, before anything reads the
// config. go-containerregistry reads a config whole into memory, up to the
// size the manifest gives it (verify.ReadCloser), and a size of -1 means
// unknown: it then reads to the end of the response, which a registry can
// stream without end. remoteImage and imageFromIndex run it before
// configMatches, the first read of an image's config, so no registry can
// make the provider hold more than maxConfigBytes of config.
func checkConfigSize(img ggcrv1.Image) error {
	m, err := img.Manifest()
	if err != nil {
		return fmt.Errorf("reading the image manifest: %w", err)
	}
	if size := m.Config.Size; size < 0 || size > maxConfigBytes {
		return fmt.Errorf("its manifest gives its config a size of %d bytes, and a load reads a config of 0 to %d bytes", size, maxConfigBytes)
	}
	return nil
}

func ociPlatform(p *ggcrv1.Platform) *ocispec.Platform {
	if p == nil {
		return nil
	}
	return &ocispec.Platform{
		OS:           p.OS,
		Architecture: p.Architecture,
		Variant:      p.Variant,
		OSVersion:    p.OSVersion,
		OSFeatures:   p.OSFeatures,
	}
}

// indexPlatforms lists the platforms in an index, for an error.
func indexPlatforms(manifests []ggcrv1.Descriptor) string {
	var ps []string
	for _, desc := range manifests {
		if p := ociPlatform(desc.Platform); p != nil {
			ps = append(ps, platforms.FormatAll(*p))
		} else {
			ps = append(ps, "no platform")
		}
	}
	if len(ps) == 0 {
		return "no images"
	}
	return strings.Join(ps, ", ")
}

// hasImage reports whether the daemon has an image named tag whose ID is
// one of digests. The classic image store's ID is the config digest; the
// containerd image store's is the manifest digest. A different ID under the
// name is not the image, and it is loaded again.
func hasImage(ctx context.Context, cli *client.Client, tag name.Tag, digests ...ggcrv1.Hash) (bool, error) {
	res, err := cli.ImageInspect(ctx, tag.String())
	if cerrdefs.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspecting %s on the host: %w", tag, err)
	}
	for _, d := range digests {
		if res.ID == d.String() {
			return true, nil
		}
	}
	clog.FromContext(ctx).Info("image on the host has another ID, loading it again", "image", tag.String(), "id", res.ID)
	return false, nil
}

// streamLoad writes img as an archive tagged tag (see writeArchive) into
// the daemon's ImageLoad, without staging it on disk, and returns the bytes
// sent. Layers are read from the registry as the archive is written.
//
// cancelReads cancels the context img reads the registry under. It is
// called as soon as the Docker connection carrying the load fails or
// closes (see watchedConn), and when the request ends. Closing the pipe
// alone can't stop a writer blocked in a registry read, and the request
// doesn't end while it is blocked: net/http waits for the body read to
// return before RoundTrip does, even once the connection is gone. Without
// the cancel, a dropped tunnel would hold the load until ctx's deadline.
func streamLoad(ctx context.Context, cli *client.Client, tag name.Tag, img ggcrv1.Image, cancelReads context.CancelFunc) (int64, error) {
	pr, pw := io.Pipe()
	body := &countingReader{r: pr}

	written := make(chan error, 1)
	go func() {
		err := writeArchive(pw, tag, img)
		_ = pw.CloseWithError(err)
		written <- err
	}()

	loadDone := make(chan struct{})
	traced := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			c, ok := info.Conn.(*watchedConn)
			if !ok {
				return
			}
			go func() {
				select {
				case <-c.done:
					cancelReads()
				case <-loadDone:
				}
			}()
		},
	})
	loadErr := func() error {
		res, err := cli.ImageLoad(traced, body, client.ImageLoadWithQuiet(true))
		if err != nil {
			return fmt.Errorf("loading %s on the host: %w", tag, err)
		}
		defer res.Close()
		return loadStreamError(res)
	}()
	close(loadDone)

	// Stop the registry reads and unblock the writer if the daemon stopped
	// reading, then wait for it.
	cancelReads()
	_ = pr.CloseWithError(errors.Join(loadErr, errors.New("image load ended")))
	writeErr := <-written

	sent := body.n.Load()
	if loadErr != nil {
		return sent, loadErr
	}
	if writeErr != nil {
		return sent, fmt.Errorf("writing %s for the load: %w", tag, writeErr)
	}
	return sent, nil
}

// watchedConn is a Docker API connection that reports when it fails or
// closes: done is closed on the first read or write error, or on Close.
// Over the SSH tunnel, a dropped tunnel shows up as a read error, which
// the HTTP transport's background read sees at once, even while it is
// still waiting for a request body. streamLoad stops its registry reads
// on it. The client's dialer wraps every connection in one (watchDial).
type watchedConn struct {
	net.Conn
	once sync.Once
	done chan struct{}
}

func (c *watchedConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if err != nil {
		c.fail()
	}
	return n, err
}

func (c *watchedConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if err != nil {
		c.fail()
	}
	return n, err
}

func (c *watchedConn) Close() error {
	c.fail()
	return c.Conn.Close()
}

func (c *watchedConn) fail() { c.once.Do(func() { close(c.done) }) }

// watchDial wraps each connection dial makes in a watchedConn.
func watchDial(dial func(ctx context.Context, network, addr string) (net.Conn, error)) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &watchedConn{Conn: c, done: make(chan struct{})}, nil
	}
}

// writeArchive writes img to w, named tag, in the format docker save has
// written since Docker 25 (moby image/tarexport/save.go): an OCI image
// layout, with index.json naming the image, and a manifest.json beside it.
// Each image store reads its own half:
//   - The classic store reads manifest.json (image/tarexport/load.go), so
//     the image's ID is its config digest.
//   - The containerd store reads the layout (containerd
//     core/images/archive/importer.go). The registry's manifest goes over
//     byte for byte, so the image's ID is its manifest digest. Given only
//     manifest.json, the importer would write a manifest of its own, whose
//     digest is neither.
//
// The blobs are the registry's: the manifest, the config and the layers as
// stored, compressed. The manifest is named by its SHA-256 (ggcr's
// Digest), whatever digest it was read by; the config and the layers by
// the digests the manifest names them by (see checkDigests).
func writeArchive(w io.Writer, tag name.Tag, img ggcrv1.Image) error {
	named, err := reference.ParseNormalizedNamed(tag.String())
	if err != nil {
		return fmt.Errorf("naming %s for the archive: %w", tag, err)
	}
	mediaType, err := img.MediaType()
	if err != nil {
		return err
	}
	rawManifest, err := img.RawManifest()
	if err != nil {
		return err
	}
	manifestDigest, err := img.Digest()
	if err != nil {
		return err
	}
	rawConfig, err := img.RawConfigFile()
	if err != nil {
		return err
	}
	// The config goes under the digest the manifest names it by, as each
	// layer does under its descriptor's (ggcr's remote layer Digest), so
	// the layout is consistent whatever the algorithm. checkDigests has
	// made it SHA-256, the only one an importer resolves.
	m, err := img.Manifest()
	if err != nil {
		return err
	}
	configDigest := m.Config.Digest
	layers, err := img.Layers()
	if err != nil {
		return err
	}

	blobPath := func(h ggcrv1.Hash) string { return "blobs/" + h.Algorithm + "/" + h.Hex }

	index, err := json.Marshal(ocispec.Index{
		SchemaVersion: 2,
		MediaType:     ocispec.MediaTypeImageIndex,
		Manifests: []ocispec.Descriptor{{
			MediaType: string(mediaType),
			Digest:    digestOf(manifestDigest),
			Size:      int64(len(rawManifest)),
			Annotations: map[string]string{
				// containerd names the image after this (client/import.go).
				"io.containerd.image.name": named.String(),
				ocispec.AnnotationRefName:  tag.TagStr(),
			},
		}},
	})
	if err != nil {
		return err
	}
	layerPaths := make([]string, 0, len(layers))
	for _, l := range layers {
		d, err := l.Digest()
		if err != nil {
			return err
		}
		layerPaths = append(layerPaths, blobPath(d))
	}
	manifest, err := json.Marshal([]struct {
		Config   string
		RepoTags []string
		Layers   []string
	}{{
		Config:   blobPath(configDigest),
		RepoTags: []string{named.String()},
		Layers:   layerPaths,
	}})
	if err != nil {
		return err
	}

	tw := tar.NewWriter(w)
	dir := func(name string) error {
		return tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeDir, Mode: 0o755})
	}
	file := func(name string, data []byte) error {
		if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(data))}); err != nil {
			return err
		}
		_, err := tw.Write(data)
		return err
	}
	if err := dir("blobs/"); err != nil {
		return err
	}
	if err := dir("blobs/" + manifestDigest.Algorithm + "/"); err != nil {
		return err
	}
	if err := file(ocispec.ImageLayoutFile, []byte(`{"imageLayoutVersion":"`+ocispec.ImageLayoutVersion+`"}`)); err != nil {
		return err
	}
	if err := file(ocispec.ImageIndexFile, index); err != nil {
		return err
	}
	if err := file("manifest.json", manifest); err != nil {
		return err
	}
	if err := file(blobPath(manifestDigest), rawManifest); err != nil {
		return err
	}
	if err := file(blobPath(configDigest), rawConfig); err != nil {
		return err
	}
	written := []string{blobPath(manifestDigest), blobPath(configDigest)}
	for i, l := range layers {
		if slices.Contains(written, layerPaths[i]) {
			continue
		}
		if err := writeLayer(tw, layerPaths[i], l); err != nil {
			return err
		}
		written = append(written, layerPaths[i])
	}
	return tw.Close()
}

// writeLayer writes a layer's compressed blob into the archive as name.
func writeLayer(tw *tar.Writer, name string, l ggcrv1.Layer) error {
	size, err := l.Size()
	if err != nil {
		return err
	}
	rc, err := l.Compressed()
	if err != nil {
		return err
	}
	defer rc.Close()
	if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: size}); err != nil {
		return err
	}
	if _, err := io.Copy(tw, rc); err != nil {
		return fmt.Errorf("writing layer %s: %w", name, err)
	}
	return nil
}

func digestOf(h ggcrv1.Hash) digest.Digest { return digest.Digest(h.String()) }

// loadStreamError reads the ImageLoad response stream to its end and
// returns the first error it reports. The API answers a load with 200 and
// reports failures, such as a truncated tarball, as messages in the stream.
func loadStreamError(r io.Reader) error {
	dec := json.NewDecoder(bufio.NewReader(r))
	for {
		var m jsonstream.Message
		if err := dec.Decode(&m); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return fmt.Errorf("reading the image load response: %w", err)
		}
		if m.Error != nil {
			return fmt.Errorf("image load: %w", m.Error)
		}
	}
}

// countingReader counts the bytes read through it.
type countingReader struct {
	r io.Reader
	n atomic.Int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n.Add(int64(n))
	return n, err
}
