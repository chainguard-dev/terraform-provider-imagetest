package provider

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/chainguard-dev/terraform-provider-imagetest/internal/dockerauth"
	"github.com/chainguard-dev/terraform-provider-imagetest/internal/entrypoint"
	"github.com/chainguard-dev/terraform-provider-imagetest/internal/registrytransport"
	"github.com/chainguard-dev/terraform-provider-imagetest/internal/sshhost"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/partial"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/types"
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
	// A reference pinned by digest stays as written: Digest computes
	// SHA-256, and an index pinned by its SHA-512 digest may be served
	// under no other reference.
	index, pinned := eref.(name.Digest)
	if !pinned {
		idigest, err := eidx.Digest()
		if err != nil {
			return nil, fmt.Errorf("failed to get entrypoint index digest: %w", err)
		}
		index = eref.Context().Digest(idigest.String())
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
		// verified, and the child and index it came from by digest, so a
		// later read opens the same bytes (see contextLayer).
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
			fl[i] = &entrypointLayer{MountableLayer: ml, desc: mf.Layers[j], index: index, child: m.Digest}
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
func entrypointLayersUnder(ctx context.Context, layers []v1.Layer, ropts []remote.Option) []v1.Layer {
	opts := append(slices.Clip(ropts), remote.WithContext(ctx))
	out := make([]v1.Layer, 0, len(layers))
	for _, l := range layers {
		el, ok := l.(*entrypointLayer)
		if !ok {
			out = append(out, l)
			continue
		}
		out = append(out, &remote.MountableLayer{
			Layer:     &contextLayer{Layer: el.Layer, repo: el.Reference.Context(), desc: el.desc, index: el.index, child: el.child, opts: opts},
			Reference: el.Reference,
		})
	}
	return out
}

// entrypointLayer is a stored entrypoint layer with its descriptor from the
// child manifest Configure verified, and that child and its index by
// digest. go-containerregistry mounts only a *remote.MountableLayer, which
// this embeds but is not, so a push takes the layers from
// entrypointLayersUnder, which wraps each in one.
type entrypointLayer struct {
	*remote.MountableLayer
	desc  v1.Descriptor
	index name.Digest
	child v1.Hash
}

// contextLayer is a stored entrypoint layer that opens its blob with opts,
// which carry the reading resource's context, from desc, its descriptor in
// the manifest Configure verified, as Configure would have:
//   - bytes the descriptor carries inline (data), checked against its
//     digest and size, with no request;
//   - otherwise, with no urls, the blob from repo by its digest, which
//     go-containerregistry verifies; the index and child manifest aren't
//     read again, so a tag that moved on and an index the registry pruned
//     since don't matter;
//   - with urls, the layer from the child manifest by digest, so its urls
//     serve it when the registry doesn't host the blob, falling back to the
//     child inside index (by the digest Configure read or was pinned to)
//     for a registry that serves the child only there.
//
// The layer is opened once and kept: go-containerregistry reads it again
// for a retry or a redirected upload (GetBody), and the reads run under the
// same resource's context.
type contextLayer struct {
	v1.Layer
	repo  name.Repository
	desc  v1.Descriptor
	index name.Digest
	child v1.Hash
	opts  []remote.Option

	once   sync.Once
	opened v1.Layer
	err    error
}

func (l *contextLayer) open() (v1.Layer, error) {
	l.once.Do(func() {
		switch {
		case l.desc.Data != nil:
			l.opened, l.err = inlineLayer(l.desc)
		case len(l.desc.URLs) == 0:
			l.opened, l.err = remote.Layer(l.repo.Digest(l.desc.Digest.String()), l.opts...)
		default:
			img, err := remote.Image(l.repo.Digest(l.child.String()), l.opts...)
			if err != nil {
				idx, ierr := remote.Index(l.index, l.opts...)
				if ierr != nil {
					l.err = errors.Join(err, ierr)
					return
				}
				if img, ierr = idx.Image(l.child); ierr != nil {
					l.err = errors.Join(err, ierr)
					return
				}
			}
			l.opened, l.err = img.LayerByDigest(l.desc.Digest)
		}
	})
	return l.opened, l.err
}

// inlineLayer is the layer whose bytes d carries inline (data), once they
// match d's digest and size.
func inlineLayer(d v1.Descriptor) (v1.Layer, error) {
	if int64(len(d.Data)) != d.Size {
		return nil, fmt.Errorf("entrypoint layer %s: its inline data is %d bytes, not %d", d.Digest, len(d.Data), d.Size)
	}
	h, err := v1.Hasher(d.Digest.Algorithm)
	if err != nil {
		return nil, fmt.Errorf("entrypoint layer %s: %w", d.Digest, err)
	}
	h.Write(d.Data)
	if got := hex.EncodeToString(h.Sum(nil)); got != d.Digest.Hex {
		return nil, fmt.Errorf("entrypoint layer %s: its inline data has digest %s:%s", d.Digest, d.Digest.Algorithm, got)
	}
	return partial.CompressedToLayer(inlineCompressed{d})
}

// inlineCompressed serves a descriptor's inline data as a compressed layer.
type inlineCompressed struct{ d v1.Descriptor }

func (c inlineCompressed) Compressed() (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(c.d.Data)), nil
}
func (c inlineCompressed) Digest() (v1.Hash, error)            { return c.d.Digest, nil }
func (c inlineCompressed) Size() (int64, error)                { return c.d.Size, nil }
func (c inlineCompressed) MediaType() (types.MediaType, error) { return c.d.MediaType, nil }

func (l *contextLayer) Compressed() (io.ReadCloser, error) {
	rl, err := l.open()
	if err != nil {
		return nil, err
	}
	return rl.Compressed()
}

func (l *contextLayer) Uncompressed() (io.ReadCloser, error) {
	rl, err := l.open()
	if err != nil {
		return nil, err
	}
	return rl.Uncompressed()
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
