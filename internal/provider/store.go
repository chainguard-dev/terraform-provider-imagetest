package provider

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/chainguard-dev/terraform-provider-imagetest/internal/entrypoint"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/google"
	"github.com/google/go-containerregistry/pkg/v1/remote"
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
	loadOpts             []remote.Option // ropts without the shared pusher and puller, see newRegistryOptions
	entrypointLayers     map[string][]v1.Layer
	logsDirectory        string // Base directory for test logs
}

func NewProviderStore(repo name.Repository) (*ProviderStore, error) {
	loadOpts := newRegistryOptions(providerKeychain(google.Keychain))
	ropts := slices.Clone(loadOpts)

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

	el, err := getEntrypointLayers(ropts...)
	if err != nil {
		return nil, fmt.Errorf("failed to get entrypoint layers: %w", err)
	}

	return &ProviderStore{
		excludeTests:     make(map[string]string),
		includeTests:     make(map[string]string),
		repo:             repo,
		ropts:            ropts,
		loadOpts:         loadOpts,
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

// newRegistryOptions are the provider's registry options before the shared
// pusher and puller are added: its keychain and user agent. The ssh
// driver's load_images_over_ssh reads with these. A load holds a pull slot
// for each layer's whole transfer, at the SSH tunnel's speed, and the
// shared puller has one small set of slots for the whole provider, so
// loads through it would stall every other registry read. Without
// remote.Reuse, each load's read gets slots of its own.
func newRegistryOptions(kc authn.Keychain) []remote.Option {
	return []remote.Option{
		remote.WithAuthFromKeychain(kc),
		remote.WithUserAgent("terraform-provider-imagetest"),
	}
}

// providerKeychain tries googleKC first, then Docker's config. googleKC is
// google.Keychain outside tests. It builds its credential source once per
// process, with the context of the first read it serves, and refreshes
// tokens with that context for the rest of the process. That context can be
// one Terraform request's, or one ssh load's, which ends long before the
// process does: the first token refresh after it ends would then fail every
// Google registry read and push. So googleKC gets the context without its
// cancellation or deadline.
func providerKeychain(googleKC authn.Keychain) authn.Keychain {
	return authn.NewMultiKeychain(detachedKeychain{googleKC}, authn.DefaultKeychain)
}

// detachedKeychain resolves with kc under the caller's context minus its
// cancellation and deadline (see providerKeychain).
type detachedKeychain struct{ kc authn.Keychain }

func (d detachedKeychain) Resolve(r authn.Resource) (authn.Authenticator, error) {
	return d.kc.Resolve(r)
}

func (d detachedKeychain) ResolveContext(ctx context.Context, r authn.Resource) (authn.Authenticator, error) {
	return authn.Resolve(context.WithoutCancel(ctx), d.kc, r)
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

		players[m.Platform.Architecture] = fl
	}

	if len(players) == 0 {
		return nil, fmt.Errorf("no entrypoint layers found")
	}

	return players, nil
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
