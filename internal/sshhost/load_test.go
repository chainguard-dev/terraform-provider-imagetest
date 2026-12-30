package sshhost

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/chainguard-dev/clog"
	"github.com/chainguard-dev/terraform-provider-imagetest/internal/dockerauth/dockerauthtest"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/containerd/platforms"
	"github.com/distribution/reference"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	ggcrv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/system"
	"github.com/moby/moby/client"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/net/idna"
)

// imageStore is the Docker image store a fakeDaemon models.
type imageStore string

const (
	// classicStore reads a load's manifest.json, and an image's ID is its
	// config digest (moby image/tarexport/load.go). Only a pull records a
	// repo digest, so a loaded image is found only by tag.
	classicStore imageStore = "classic"
	// containerdStore reads a load as containerd's importer does
	// (containerd core/images/archive/importer.go): an OCI layout as given,
	// and otherwise a manifest it writes itself from manifest.json. An
	// image's ID is its target manifest's digest, and a name@digest
	// reference finds an image of that repository whose target has the
	// digest (moby daemon/containerd/image.go, resolveImage).
	containerdStore imageStore = "containerd"
)

var stores = []imageStore{classicStore, containerdStore}

// fakeImage is an image a fakeDaemon holds.
type fakeImage struct {
	ID       string
	Platform ocispec.Platform
}

// fakeDaemon is the part of the Docker API loadImage uses: version, image
// inspect and image load. A load really reads the archive and records it
// as its store does. It never pulls: like the presubmit host, it has no
// registry credentials and no way to the registry.
type fakeDaemon struct {
	arch  string
	store imageStore

	mu     sync.Mutex
	images map[string]fakeImage // normalized name -> image
	// loadRequests counts the load requests the daemon received, counted
	// as each arrives, whether or not its archive is then read whole.
	// A test that nothing is sent checks this, not loads.
	loadRequests int
	// loads counts the loads whose archive was read to its end.
	loads     int
	loadBytes int64
	loadedTar map[string]bool // tar entry names of the last load
	// loadedArchive is the last load's archive, byte for byte.
	loadedArchive []byte

	// pullAuth holds the X-Registry-Auth header of each pull
	// (/images/create) the daemon received, which it answers with success.
	pullAuth []string
	// credHeaders holds each X-Registry-Auth or Authorization header any
	// request to the daemon carried.
	credHeaders []string

	// failLoad answers a load with an error in the stream.
	failLoad string
	// dropLoad answers a load with success but records nothing.
	dropLoad bool
	// dropConnOn, when set, makes a load read the archive until the
	// channel closes, then close the connection without an answer, as a
	// tunnel that drops does.
	dropConnOn <-chan struct{}
	// failEarlyOn, when set, makes a load read the archive until the
	// channel closes, then answer with failLoad's error without reading
	// on, as a daemon that runs out of space does.
	failEarlyOn <-chan struct{}
}

// connKey keys the fake daemon's connection in a request's context.
type connKey struct{}

var apiVersionPrefix = regexp.MustCompile(`^/v[0-9.]+`)

func (d *fakeDaemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := apiVersionPrefix.ReplaceAllString(r.URL.Path, "")
	for _, k := range []string{"X-Registry-Auth", "Authorization"} {
		if v := r.Header.Values(k); len(v) > 0 {
			d.mu.Lock()
			d.credHeaders = append(d.credHeaders, k)
			d.mu.Unlock()
		}
	}
	switch {
	case path == "/version":
		_ = json.NewEncoder(w).Encode(map[string]string{"Os": "linux", "Arch": d.arch, "ApiVersion": "1.51"})
	case path == "/images/create" && r.Method == http.MethodPost:
		d.mu.Lock()
		d.pullAuth = append(d.pullAuth, r.Header.Get("X-Registry-Auth"))
		d.mu.Unlock()
		_, _ = io.WriteString(w, `{"status":"Downloaded"}`+"\n")
	case strings.HasPrefix(path, "/images/") && strings.HasSuffix(path, "/json"):
		ref, err := url.PathUnescape(strings.TrimSuffix(strings.TrimPrefix(path, "/images/"), "/json"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		img, ok := d.lookup(ref)
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = fmt.Fprintf(w, `{"message":"No such image: %s"}`, ref)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Id":           img.ID,
			"Os":           img.Platform.OS,
			"Architecture": img.Platform.Architecture,
			"Variant":      img.Platform.Variant,
		})
	case path == "/images/load" && r.Method == http.MethodPost:
		d.load(w, r)
	default:
		http.Error(w, "unexpected "+r.Method+" "+path, http.StatusNotImplemented)
	}
}

// normalized returns ref as both stores key a name: fully qualified, and
// with the latest tag when it has neither a tag nor a digest.
func normalized(ref string) (reference.Named, error) {
	named, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return nil, err
	}
	return reference.TagNameOnly(named), nil
}

// lookup finds ref the way the daemon's store does.
func (d *fakeDaemon) lookup(ref string) (fakeImage, bool) {
	named, err := normalized(ref)
	if err != nil {
		return fakeImage{}, false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if digested, ok := named.(reference.Digested); ok {
		if d.store == classicStore {
			return fakeImage{}, false
		}
		for n, img := range d.images {
			other, err := reference.ParseNormalizedNamed(n)
			if err == nil && other.Name() == named.Name() && img.ID == digested.Digest().String() {
				return img, true
			}
		}
		return fakeImage{}, false
	}
	img, ok := d.images[named.String()]
	return img, ok
}

func (d *fakeDaemon) load(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	d.loadRequests++
	d.mu.Unlock()
	if d.dropConnOn != nil {
		body := &countingReader{r: r.Body}
		go func() { _, _ = io.Copy(io.Discard, body) }()
		<-d.dropConnOn
		waitIdle(body)
		if conn, ok := r.Context().Value(connKey{}).(net.Conn); ok {
			_ = conn.Close()
		}
		return
	}
	if d.failEarlyOn != nil {
		// Without full duplex, net/http would read the rest of the body
		// before sending the answer.
		rc := http.NewResponseController(w)
		_ = rc.EnableFullDuplex()
		body := &countingReader{r: r.Body}
		go func() { _, _ = io.Copy(io.Discard, body) }()
		<-d.failEarlyOn
		waitIdle(body)
		_, _ = fmt.Fprintf(w, `{"errorDetail":{"message":%q},"error":%q}`+"\n", d.failLoad, d.failLoad)
		_ = rc.Flush()
		return
	}
	var archive bytes.Buffer
	counted := &countingReader{r: io.TeeReader(r.Body, &archive)}
	tr := tar.NewReader(counted)
	files := map[string][]byte{}
	entries := map[string]bool{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		entries[hdr.Name] = true
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		files[hdr.Name] = b
	}
	_, _ = io.Copy(io.Discard, counted)

	d.mu.Lock()
	defer d.mu.Unlock()
	d.loads++
	d.loadBytes = counted.n.Load()
	d.loadedTar = entries
	d.loadedArchive = archive.Bytes()

	if d.failLoad != "" {
		_, _ = fmt.Fprintf(w, `{"errorDetail":{"message":%q},"error":%q}`+"\n", d.failLoad, d.failLoad)
		return
	}
	if d.dropLoad {
		_, _ = fmt.Fprintln(w, `{"stream":"Loaded image\n"}`)
		return
	}

	var loaded map[string]fakeImage
	var err error
	if _, ok := files[ocispec.ImageLayoutFile]; ok && d.store == containerdStore {
		loaded, err = importLayout(files)
	} else {
		loaded, err = importManifestJSON(files, d.store)
	}
	if err != nil {
		_, _ = fmt.Fprintf(w, `{"errorDetail":{"message":%q},"error":%q}`+"\n", err.Error(), err.Error())
		return
	}
	for n, img := range loaded {
		d.images[n] = img
		_, _ = fmt.Fprintf(w, `{"stream":"Loaded image: %s\n"}`+"\n", n)
	}
}

// waitIdle returns once nothing has been read through r for 200ms: the
// client has sent everything it had, and its body read is blocked.
func waitIdle(r *countingReader) {
	for last := int64(-1); ; time.Sleep(200 * time.Millisecond) {
		n := r.n.Load()
		if n == last {
			return
		}
		last = n
	}
}

func sha256Digest(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// checkLayout checks that an archive is a consistent OCI layout: each
// file under blobs/<algorithm>/<hex> has that digest, and every blob
// index.json and its manifests name is there, under its own digest.
func checkLayout(files map[string][]byte) error {
	for n, b := range files {
		rest, ok := strings.CutPrefix(n, "blobs/")
		if !ok {
			continue
		}
		algo, h, _ := strings.Cut(rest, "/")
		hasher, err := ggcrv1.Hasher(algo)
		if err != nil {
			return fmt.Errorf("%s: %w", n, err)
		}
		hasher.Write(b)
		if got := hex.EncodeToString(hasher.Sum(nil)); got != h {
			return fmt.Errorf("%s has digest %s:%s", n, algo, got)
		}
	}
	blob := func(d digest.Digest) ([]byte, error) {
		b, ok := files["blobs/"+d.Algorithm().String()+"/"+d.Encoded()]
		if !ok {
			return nil, fmt.Errorf("blob %s missing from the archive", d)
		}
		return b, nil
	}
	var idx ocispec.Index
	if err := json.Unmarshal(files[ocispec.ImageIndexFile], &idx); err != nil {
		return fmt.Errorf("index.json: %w", err)
	}
	for _, desc := range idx.Manifests {
		raw, err := blob(desc.Digest)
		if err != nil {
			return err
		}
		var m ocispec.Manifest
		if err := json.Unmarshal(raw, &m); err != nil {
			return err
		}
		for _, d := range append([]ocispec.Descriptor{m.Config}, m.Layers...) {
			if _, err := blob(d.Digest); err != nil {
				return err
			}
		}
	}
	return nil
}

// configPlatform parses an image config whole, as both stores do, and
// returns its platform. Like both stores (moby image/tarexport/load.go,
// containerd core/unpack/unpacker.go), it refuses a config whose diff IDs
// are not one for each of the image's layers. For the classic store it
// also refuses a config with no rootfs, or a null one: moby's
// image.NewFromJSON decodes rootfs into a pointer and refuses nil, where
// containerd's value field keeps an earlier rootfs, or none.
func configPlatform(config []byte, layers int, store imageStore) (ocispec.Platform, error) {
	var cfg ggcrv1.ConfigFile
	if err := json.Unmarshal(config, &cfg); err != nil {
		return ocispec.Platform{}, err
	}
	if store == classicStore {
		var root struct {
			RootFS *ggcrv1.RootFS `json:"rootfs"`
		}
		if err := json.Unmarshal(config, &root); err != nil {
			return ocispec.Platform{}, err
		}
		if root.RootFS == nil {
			return ocispec.Platform{}, errors.New("invalid image JSON, no RootFS key")
		}
		cfg.RootFS = *root.RootFS
	}
	if n := len(cfg.RootFS.DiffIDs); n != layers {
		return ocispec.Platform{}, fmt.Errorf("number of layers and diffIDs don't match: %d != %d", layers, n)
	}
	return ocispec.Platform{OS: cfg.OS, Architecture: cfg.Architecture, Variant: cfg.Variant}, nil
}

// importLayout reads an OCI layout as containerd's importer does
// (ImportIndex, onUntarBlob): it stores every file but oci-layout and
// manifest.json under the SHA-256 of its content, whatever its path, and
// resolves each image index.json names, by its manifest, config and
// layers, from that store. A blob the manifest names by another digest is
// not found, wherever the archive puts it.
func importLayout(files map[string][]byte) (map[string]fakeImage, error) {
	content := map[string][]byte{}
	for n, b := range files {
		if n != ocispec.ImageLayoutFile && n != "manifest.json" {
			content[sha256Digest(b)] = b
		}
	}
	get := func(d string) ([]byte, error) {
		b, ok := content[d]
		if !ok {
			return nil, fmt.Errorf("content %s: not found", d)
		}
		return b, nil
	}
	var idx ocispec.Index
	if err := json.Unmarshal(files[ocispec.ImageIndexFile], &idx); err != nil {
		return nil, fmt.Errorf("index.json: %w", err)
	}
	out := map[string]fakeImage{}
	for _, desc := range idx.Manifests {
		// containerd walks an image by its descriptor's mediaType, matched
		// whole (images.Manifest in containerd core/images/image.go), so
		// the real store imports an image of any other type but can't use
		// it. This refuses it at once.
		switch desc.MediaType {
		case ocispec.MediaTypeImageManifest, string(types.DockerManifestSchema2):
		default:
			return nil, fmt.Errorf("manifest %s has media type %q, which containerd can't walk", desc.Digest, desc.MediaType)
		}
		raw, err := get(desc.Digest.String())
		if err != nil {
			return nil, err
		}
		var m ocispec.Manifest
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, err
		}
		config, err := get(m.Config.Digest.String())
		if err != nil {
			return nil, err
		}
		for _, l := range m.Layers {
			if _, err := get(l.Digest.String()); err != nil {
				return nil, err
			}
		}
		p, err := configPlatform(config, len(m.Layers), containerdStore)
		if err != nil {
			return nil, err
		}
		if n := desc.Annotations["io.containerd.image.name"]; n != "" {
			out[n] = fakeImage{ID: desc.Digest.String(), Platform: p}
		}
	}
	return out, nil
}

// importManifestJSON reads a load's manifest.json. The classic store's ID
// is the config digest. The containerd importer writes a Docker schema 2
// manifest of its own for each entry, from the config and the layers
// (importer.go), and that manifest's digest is the ID.
func importManifestJSON(files map[string][]byte, store imageStore) (map[string]fakeImage, error) {
	var manifest []struct {
		Config   string
		RepoTags []string
		Layers   []string
	}
	if err := json.Unmarshal(files["manifest.json"], &manifest); err != nil {
		return nil, fmt.Errorf("manifest.json: %w", err)
	}
	out := map[string]fakeImage{}
	for _, m := range manifest {
		config, ok := files[m.Config]
		if !ok {
			return nil, fmt.Errorf("config %s missing from the archive", m.Config)
		}
		p, err := configPlatform(config, len(m.Layers), store)
		if err != nil {
			return nil, err
		}
		layers := make([]ocispec.Descriptor, 0, len(m.Layers))
		for _, l := range m.Layers {
			b, ok := files[l]
			if !ok {
				return nil, fmt.Errorf("layer %s missing from the archive", l)
			}
			layers = append(layers, ocispec.Descriptor{
				MediaType: "application/vnd.docker.image.rootfs.diff.tar.gzip",
				Digest:    digestOf(mustHash(sha256Digest(b))),
				Size:      int64(len(b)),
			})
		}
		id := sha256Digest(config)
		if store == containerdStore {
			rebuilt, err := json.Marshal(struct {
				SchemaVersion int                  `json:"schemaVersion"`
				MediaType     string               `json:"mediaType"`
				Config        ocispec.Descriptor   `json:"config"`
				Layers        []ocispec.Descriptor `json:"layers"`
			}{
				SchemaVersion: 2,
				MediaType:     "application/vnd.docker.distribution.manifest.v2+json",
				Config: ocispec.Descriptor{
					MediaType: "application/vnd.docker.container.image.v1+json",
					Digest:    digestOf(mustHash(sha256Digest(config))),
					Size:      int64(len(config)),
				},
				Layers: layers,
			})
			if err != nil {
				return nil, err
			}
			id = sha256Digest(rebuilt)
		}
		for _, tag := range m.RepoTags {
			named, err := normalized(tag)
			if err != nil {
				return nil, err
			}
			out[named.String()] = fakeImage{ID: id, Platform: p}
		}
	}
	return out, nil
}

func mustHash(s string) ggcrv1.Hash {
	h, err := ggcrv1.NewHash(s)
	if err != nil {
		panic(err)
	}
	return h
}

// ociImage returns an OCI image, as Chainguard's images are, with two
// random layers and a config for platform.
func ociImage(t *testing.T, platform ggcrv1.Platform) ggcrv1.Image {
	t.Helper()
	img := mutate.MediaType(empty.Image, types.OCIManifestSchema1)
	img = mutate.ConfigMediaType(img, types.OCIConfigJSON)
	for range 2 {
		l, err := random.Layer(1024, types.OCILayer)
		if err != nil {
			t.Fatal(err)
		}
		if img, err = mutate.AppendLayers(img, l); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := img.ConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	cfg = cfg.DeepCopy()
	cfg.OS, cfg.Architecture, cfg.Variant = platform.OS, platform.Architecture, platform.Variant
	if img, err = mutate.ConfigFile(img, cfg); err != nil {
		t.Fatal(err)
	}
	return img
}

// testRepo returns a repository in a new in-process registry.
func testRepo(t *testing.T) name.Repository {
	t.Helper()
	srv := httptest.NewServer(registry.New())
	t.Cleanup(srv.Close)
	repo, err := name.NewRepository(strings.TrimPrefix(srv.URL, "http://") + "/imagetest/gpu-image")
	if err != nil {
		t.Fatal(err)
	}
	return repo
}

// indexEntry is an image in a test index: the platform the index lists for
// it, nil for none, and the platform its config names.
type indexEntry struct {
	listed *ggcrv1.Platform
	config ggcrv1.Platform
}

// listed is an index entry whose listed platform is its config's.
func listed(p ggcrv1.Platform) indexEntry { return indexEntry{listed: &p, config: p} }

// testRegistry pushes an OCI index with an image for each platform, in
// order, to an in-process registry. It returns the index's by-digest
// reference and the images in the same order.
func testRegistry(t *testing.T, ps ...ggcrv1.Platform) (name.Digest, []ggcrv1.Image) {
	t.Helper()
	entries := make([]indexEntry, 0, len(ps))
	for _, p := range ps {
		entries = append(entries, listed(p))
	}
	return testIndexRegistry(t, entries...)
}

// testIndexRegistry pushes an OCI index of entries, in order, to an
// in-process registry. It returns the index's by-digest reference and the
// images in the same order.
func testIndexRegistry(t *testing.T, entries ...indexEntry) (name.Digest, []ggcrv1.Image) {
	t.Helper()
	return pushIndex(t, testRepo(t), nil, entries...)
}

// pushIndex pushes an OCI index of entries, in order, to repo with ropts.
// It returns the index's by-digest reference and the images in the same
// order.
func pushIndex(t *testing.T, repo name.Repository, ropts []remote.Option, entries ...indexEntry) (name.Digest, []ggcrv1.Image) {
	t.Helper()
	var images []ggcrv1.Image
	idx := mutate.IndexMediaType(empty.Index, types.OCIImageIndex)
	for _, e := range entries {
		img := ociImage(t, e.config)
		images = append(images, img)
		idx = mutate.AppendManifests(idx, mutate.IndexAddendum{Add: img, Platform: e.listed})
	}
	if err := remote.WriteIndex(repo.Tag("latest"), idx, ropts...); err != nil {
		t.Fatal(err)
	}
	d, err := idx.Digest()
	if err != nil {
		t.Fatal(err)
	}
	return repo.Digest(d.String()), images
}

// basicAuthRepo is a repository on an in-process registry that answers
// only requests with user and password, and a keychain that holds them for
// that registry alone. Docker's config is an empty object, and HOME and
// Podman's auth files point away from the runner's (dockerauthtest.Config),
// so dockerauth.Keychain, a load's default, has nothing for it.
func basicAuthRepo(t *testing.T, user, password string) (name.Repository, authn.Keychain) {
	t.Helper()
	dockerauthtest.Config(t, map[string]any{})
	reg := registry.New()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, ok := r.BasicAuth(); !ok || u != user || p != password {
			w.Header().Set("WWW-Authenticate", `Basic realm="imagetest"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		reg.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	repo, err := name.NewRepository(strings.TrimPrefix(srv.URL, "http://") + "/imagetest/gpu-image")
	if err != nil {
		t.Fatal(err)
	}
	return repo, registryKeychain{registry: repo.RegistryStr(), auth: &authn.Basic{Username: user, Password: password}}
}

// registryKeychain resolves auth for one registry and anonymous for any
// other, like the provider's Google keychain for Artifact Registry.
type registryKeychain struct {
	registry string
	auth     authn.Authenticator
}

func (k registryKeychain) Resolve(r authn.Resource) (authn.Authenticator, error) {
	if r.RegistryStr() == k.registry {
		return k.auth, nil
	}
	return authn.Anonymous, nil
}

// testImageRegistry pushes a single image, not an index, for platform to an
// in-process registry, and returns its by-digest reference.
func testImageRegistry(t *testing.T, platform ggcrv1.Platform) (name.Digest, ggcrv1.Image) {
	t.Helper()
	repo := testRepo(t)
	img := ociImage(t, platform)
	if err := remote.Write(repo.Tag("latest"), img); err != nil {
		t.Fatal(err)
	}
	d, err := img.Digest()
	if err != nil {
		t.Fatal(err)
	}
	return repo.Digest(d.String()), img
}

var (
	linuxAMD64 = ggcrv1.Platform{OS: "linux", Architecture: "amd64"}
	linuxARM64 = ggcrv1.Platform{OS: "linux", Architecture: "arm64"}
)

// gpuRegistry is the GPU images' shape: an amd64 and an arm64 image. It
// returns the arm64 one.
func gpuRegistry(t *testing.T) (name.Digest, ggcrv1.Image) {
	t.Helper()
	ref, images := testRegistry(t, linuxAMD64, linuxARM64)
	return ref, images[1]
}

func fakeDaemonClient(t *testing.T, d *fakeDaemon) *client.Client {
	t.Helper()
	if d.images == nil {
		d.images = map[string]fakeImage{}
	}
	if d.store == "" {
		d.store = classicStore
	}
	srv := httptest.NewUnstartedServer(d)
	srv.Config.ConnContext = func(ctx context.Context, c net.Conn) context.Context {
		return context.WithValue(ctx, connKey{}, c)
	}
	srv.Start()
	t.Cleanup(srv.Close)
	// Built as dockerClient builds its client, over TCP instead of SSH.
	cli, err := newDockerClient("tcp://"+srv.Listener.Addr().String(), (&net.Dialer{}).DialContext)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	return cli
}

// wantID returns the ID store gives img once it is loaded.
func wantID(t *testing.T, store imageStore, img ggcrv1.Image) string {
	t.Helper()
	var h ggcrv1.Hash
	var err error
	if store == classicStore {
		h, err = img.ConfigName()
	} else {
		h, err = img.Digest()
	}
	if err != nil {
		t.Fatal(err)
	}
	return h.String()
}

func TestLoadedName(t *testing.T) {
	hex := strings.Repeat("a", 64)
	hex512 := strings.Repeat("0123456789abcdef", 8)
	for _, tc := range []struct {
		ref, want string
	}{
		{"cgr.dev/chainguard/wolfi-base:latest", "cgr.dev/chainguard/wolfi-base:latest"},
		{"123456789012.dkr.ecr.us-west-2.amazonaws.com/imagetest@sha256:" + hex, "123456789012.dkr.ecr.us-west-2.amazonaws.com/imagetest:imagetest-sha256-" + hex},
		{"example.com/repo:v1@sha256:" + hex, "example.com/repo:imagetest-sha256-" + hex},
		// "imagetest-sha512-" and 128 hex digits would be 145 characters,
		// so the hex is cut to 111.
		{"example.com/repo@sha512:" + hex512, "example.com/repo:imagetest-sha512-" + hex512[:111]},
	} {
		ref, err := name.ParseReference(tc.ref)
		if err != nil {
			t.Fatal(err)
		}
		got := LoadedName(ref)
		if got.String() != tc.want {
			t.Errorf("LoadedName(%s) = %s, want %s", tc.ref, got, tc.want)
		}
		// Docker limits a tag to 128 characters, and the archive is named
		// with Docker's own parser (writeArchive).
		if len(got.TagStr()) > 128 {
			t.Errorf("LoadedName(%s) tag is %d characters, over Docker's 128", tc.ref, len(got.TagStr()))
		}
		if _, err := reference.ParseNormalizedNamed(got.String()); err != nil {
			t.Errorf("Docker can't parse LoadedName(%s) = %s: %v", tc.ref, got, err)
		}
	}

	h := &Host{LoadImagesOverSSH: true}
	ref, err := name.ParseReference("example.com/repo@sha256:" + hex)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := h.containerImage(ref), "example.com/repo:imagetest-sha256-"+hex; got != want {
		t.Errorf("containerImage with LoadImagesOverSSH = %s, want %s", got, want)
	}
	h.LoadImagesOverSSH = false
	if got, want := h.containerImage(ref), ref.String(); got != want {
		t.Errorf("containerImage without LoadImagesOverSSH = %s, want %s", got, want)
	}
}

// TestLoadImage loads a by-digest multi-arch image into an arm64 daemon of
// each image store: the arm64 image goes over, under its loaded tag, with
// the ID that store gives it, and a second load sends nothing.
func TestLoadImage(t *testing.T) {
	for _, store := range stores {
		t.Run(string(store), func(t *testing.T) {
			ref, arm64 := gpuRegistry(t)
			d := &fakeDaemon{arch: "arm64", store: store}
			cli := fakeDaemonClient(t, d)

			if err := loadImage(t.Context(), cli, ref, Registry{}); err != nil {
				t.Fatalf("loadImage() = %v", err)
			}

			if d.loads != 1 {
				t.Fatalf("loads = %d, want 1", d.loads)
			}
			img, ok := d.lookup(LoadedName(ref).String())
			if want := wantID(t, store, arm64); !ok || img.ID != want {
				t.Errorf("daemon has %s as %q, want the arm64 image's ID %s", LoadedName(ref), img.ID, want)
			}
			layers, err := arm64.Layers()
			if err != nil {
				t.Fatal(err)
			}
			if d.loadBytes == 0 || len(d.loadedTar) < len(layers)+2 {
				t.Errorf("load sent %d bytes and %d entries, want the config, manifest and %d layers", d.loadBytes, len(d.loadedTar), len(layers))
			}

			if err := loadImage(t.Context(), cli, ref, Registry{}); err != nil {
				t.Fatalf("second loadImage() = %v", err)
			}
			if d.loadRequests != 1 {
				t.Errorf("load requests after a second loadImage = %d, want 1: an image already on the host is not sent again", d.loadRequests)
			}
		})
	}
}

// TestLoadImageRegistryKeychain loads from a registry that only the
// keychain in Host.Registry can read, as the provider's Google keychain
// alone can read a private Artifact Registry repository. Without it the
// read uses authn.DefaultKeychain, which has no credentials for the
// registry, and fails before any load request; with it, pullImage loads
// the image.
func TestLoadImageRegistryKeychain(t *testing.T) {
	repo, kc := basicAuthRepo(t, "imagetest", "sandbox-secret")
	ref, images := pushIndex(t, repo, []remote.Option{remote.WithAuthFromKeychain(kc)}, listed(linuxAMD64), listed(linuxARM64))

	d := &fakeDaemon{arch: "arm64"}
	cli := fakeDaemonClient(t, d)

	err := loadImage(t.Context(), cli, ref, Registry{})
	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("loadImage() with no keychain = %v, want the registry's 401", err)
	}
	if d.loadRequests != 0 {
		t.Fatalf("load requests after a failed read = %d, want 0", d.loadRequests)
	}

	h := &Host{LoadImagesOverSSH: true, Registry: Registry{Keychain: kc, UserAgent: "terraform-provider-imagetest"}}
	if err := h.pullImage(t.Context(), cli, ref); err != nil {
		t.Fatalf("pullImage() with the keychain in Registry = %v", err)
	}
	img, ok := d.lookup(LoadedName(ref).String())
	if want := wantID(t, classicStore, images[1]); !ok || img.ID != want {
		t.Errorf("daemon has %s as %q, want the arm64 image's ID %s", LoadedName(ref), img.ID, want)
	}
	// The keychain's credential stays on the provider's side: no request
	// to the daemon carries a registry or HTTP credential, and the daemon
	// is never asked to pull.
	if len(d.credHeaders) != 0 || len(d.pullAuth) != 0 {
		t.Errorf("daemon received credential headers %q and %d pulls, want none", d.credHeaders, len(d.pullAuth))
	}
	// Nor does the archive the daemon loads: not the password, nor the
	// Basic credential it is sent as.
	basic := base64.StdEncoding.EncodeToString([]byte("imagetest:sandbox-secret"))
	if len(d.loadedArchive) == 0 {
		t.Fatal("the daemon recorded no load archive")
	}
	for _, secret := range []string{"sandbox-secret", basic} {
		if bytes.Contains(d.loadedArchive, []byte(secret)) {
			t.Errorf("the load archive carries the registry credential %q", secret)
		}
	}
}

// TestLoadImageStalledCredentialHelper loads from a registry whose Docker
// credential helper never answers, as one stalled fetching an ECR token
// does, with the default keychain. The load returns at its context's
// deadline, before any load request, and the helper is no longer running,
// so a stall can't hold the host lock past setup's deadline.
func TestLoadImageStalledCredentialHelper(t *testing.T) {
	ref, _ := testRegistry(t, linuxAMD64)
	pid := dockerauthtest.StallingHelper(t, ref.Context().RegistryStr())
	d := &fakeDaemon{arch: "amd64"}
	cli := fakeDaemonClient(t, d)
	const timeout = time.Second
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()

	start := time.Now()
	h := &Host{LoadImagesOverSSH: true}
	err := h.pullImage(ctx, cli, ref)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("pullImage() = %v, want the context's deadline", err)
	}
	if elapsed := time.Since(start); elapsed > timeout+3*time.Second {
		t.Errorf("pullImage() returned after %s, want soon after its %s deadline", elapsed, timeout)
	}
	if d.loadRequests != 0 {
		t.Errorf("load requests = %d, want 0", d.loadRequests)
	}
	if p, running := dockerauthtest.StillRunning(t, pid); running {
		t.Errorf("the credential helper (pid %d) still runs after the load returned", p)
	}
}

// TestPullImageStalledCredentialHelper pulls, through the daemon, from a
// registry whose Docker credential helper never answers. The pull returns
// at its context's deadline, and the helper is no longer running.
func TestPullImageStalledCredentialHelper(t *testing.T) {
	ref, _ := testRegistry(t, linuxAMD64)
	pid := dockerauthtest.StallingHelper(t, ref.Context().RegistryStr())
	d := &fakeDaemon{arch: "amd64"}
	cli := fakeDaemonClient(t, d)
	const timeout = time.Second
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()

	start := time.Now()
	err := (&Host{}).pullImage(ctx, cli, ref)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("pullImage() = %v, want the context's deadline", err)
	}
	if elapsed := time.Since(start); elapsed > timeout+3*time.Second {
		t.Errorf("pullImage() returned after %s, want soon after its %s deadline", elapsed, timeout)
	}
	if p, running := dockerauthtest.StillRunning(t, pid); running {
		t.Errorf("the credential helper (pid %d) still runs after the pull returned", p)
	}
}

// TestPullImageDaemonPullAuth pulls through the Docker API, the default
// when images are not loaded over SSH, with credentials in Docker's
// config for the registry, and checks that the daemon's pull carries them
// in its X-Registry-Auth header.
func TestPullImageDaemonPullAuth(t *testing.T) {
	const reg = "registry.example"
	dockerauthtest.Config(t, map[string]any{"auths": map[string]any{
		reg: map[string]string{"auth": base64.StdEncoding.EncodeToString([]byte("imagetest:pull-secret"))},
	}})
	ref, err := name.ParseReference(reg + "/imagetest/image:latest")
	if err != nil {
		t.Fatal(err)
	}
	d := &fakeDaemon{arch: "amd64"}
	if err := (&Host{}).pullImage(t.Context(), fakeDaemonClient(t, d), ref); err != nil {
		t.Fatalf("pullImage() = %v", err)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.pullAuth) != 1 {
		t.Fatalf("daemon pulls = %d, want 1", len(d.pullAuth))
	}
	b, err := base64.URLEncoding.DecodeString(d.pullAuth[0])
	if err != nil {
		t.Fatalf("X-Registry-Auth %q doesn't decode: %v", d.pullAuth[0], err)
	}
	var got authn.AuthConfig
	if err := json.Unmarshal(b, &got); err != nil || got.Username != "imagetest" || got.Password != "pull-secret" {
		t.Errorf("X-Registry-Auth = %s (%v), want imagetest's credentials", b, err)
	}
}

// TestCanonicalMediaType drops a media type's parameters, a malformed one
// too, and leaves a type that doesn't parse as it is.
func TestCanonicalMediaType(t *testing.T) {
	for in, want := range map[types.MediaType]types.MediaType{
		types.OCIManifestSchema1:                                 types.OCIManifestSchema1,
		types.OCIManifestSchema1 + "; charset=utf-8":             types.OCIManifestSchema1,
		types.OCIManifestSchema1 + "; charset":                   types.OCIManifestSchema1,
		"Application/VND.OCI.Image.Index.v1+JSON; charset=utf-8": types.OCIImageIndex,
		types.DockerManifestSchema2 + ";charset=utf-8;q=1":       types.DockerManifestSchema2,
		"":                    "",
		"not a media type; x": "not a media type; x",
	} {
		if got := canonicalMediaType(in); got != want {
			t.Errorf("canonicalMediaType(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestLoadedImageResolvesForTests makes the lookup a GPU test makes after
// the driver loads its image into a clean daemon of each store, one that
// never pulled it. The reference the provider gives the test in IMAGES
// (LoadedName) resolves, to the daemon's platform. The by-digest reference
// the image was read by does not, which is why the provider gives the test
// LoadedName.
func TestLoadedImageResolvesForTests(t *testing.T) {
	for _, store := range stores {
		t.Run(string(store), func(t *testing.T) {
			ref, _ := gpuRegistry(t)
			d := &fakeDaemon{arch: "arm64", store: store}
			cli := fakeDaemonClient(t, d)

			h := &Host{LoadImagesOverSSH: true}
			if err := h.pullImage(t.Context(), cli, ref); err != nil {
				t.Fatalf("pullImage() = %v", err)
			}

			res, err := cli.ImageInspect(t.Context(), LoadedName(ref).String())
			if err != nil {
				t.Fatalf("inspecting the IMAGES reference %s: %v", LoadedName(ref), err)
			}
			if got := res.Os + "/" + res.Architecture; got != "linux/arm64" {
				t.Errorf("the IMAGES reference is %s, want linux/arm64", got)
			}
			if _, err := cli.ImageInspect(t.Context(), ref.String()); !cerrdefs.IsNotFound(err) {
				t.Errorf("inspecting the registry reference %s = %v, want not found on a daemon that never pulled it", ref, err)
			}
		})
	}
}

// TestLoadImageAlreadyPresent checks which IDs count as the image being on
// the host: the config digest (classic store) and the manifest digest
// (containerd store), and nothing else.
func TestLoadImageAlreadyPresent(t *testing.T) {
	ref, arm64 := gpuRegistry(t)
	config, err := arm64.ConfigName()
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := arm64.Digest()
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name      string
		id        string
		wantLoads int
	}{
		{"config digest", config.String(), 0},
		{"manifest digest", manifest.String(), 0},
		{"another image under the name", "sha256:" + strings.Repeat("b", 64), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &fakeDaemon{arch: "arm64", images: map[string]fakeImage{LoadedName(ref).String(): {ID: tc.id}}}
			cli := fakeDaemonClient(t, d)
			if err := loadImage(t.Context(), cli, ref, Registry{}); err != nil {
				t.Fatalf("loadImage() = %v", err)
			}
			if d.loadRequests != tc.wantLoads {
				t.Errorf("load requests = %d, want %d", d.loadRequests, tc.wantLoads)
			}
		})
	}
}

// TestLoadImagePlatform checks which image of an index is loaded. The
// Docker API reports no CPU variant, so the daemon's architecture is taken
// at its baseline (amd64 v1, arm64 v8), and only an image for exactly that
// is chosen: never a higher variant, nor another architecture the CPU may
// or may not run (386 on amd64, 32-bit arm on arm64), wherever it is in the
// index. A child the index lists with no platform, or lists wrongly, is
// judged by its config.
func TestLoadImagePlatform(t *testing.T) {
	amd64v3 := ggcrv1.Platform{OS: "linux", Architecture: "amd64", Variant: "v3"}
	arm64v9 := ggcrv1.Platform{OS: "linux", Architecture: "arm64", Variant: "v9"}
	arm64v8 := ggcrv1.Platform{OS: "linux", Architecture: "arm64", Variant: "v8"}
	armv7 := ggcrv1.Platform{OS: "linux", Architecture: "arm", Variant: "v7"}
	i386 := ggcrv1.Platform{OS: "linux", Architecture: "386"}
	unlisted := func(config ggcrv1.Platform) indexEntry { return indexEntry{config: config} }
	mislisted := func(listedAs, config ggcrv1.Platform) indexEntry {
		return indexEntry{listed: &listedAs, config: config}
	}

	for _, tc := range []struct {
		name  string
		arch  string
		index []indexEntry
		want  int // the image loaded, or -1 for an error
	}{
		{"amd64/v3 listed before amd64", "amd64", []indexEntry{listed(amd64v3), listed(linuxAMD64), listed(linuxARM64)}, 1},
		{"only amd64/v3 for amd64", "amd64", []indexEntry{listed(amd64v3), listed(linuxARM64)}, -1},
		{"arm64/v9 listed before arm64/v8", "arm64", []indexEntry{listed(arm64v9), listed(arm64v8), listed(linuxAMD64)}, 1},
		{"arm64 with no variant is v8", "arm64", []indexEntry{listed(arm64v9), listed(linuxARM64)}, 1},
		{"amd64 preferred to 386", "amd64", []indexEntry{listed(i386), listed(linuxAMD64)}, 1},
		{"only 386 for amd64", "amd64", []indexEntry{listed(i386), listed(linuxARM64)}, -1},
		{"arm/v7 listed before arm64", "arm64", []indexEntry{listed(armv7), listed(linuxARM64)}, 1},
		{"only arm/v7 for arm64", "arm64", []indexEntry{listed(armv7), listed(linuxAMD64)}, -1},
		{"unlisted amd64/v3 before unlisted amd64", "amd64", []indexEntry{unlisted(amd64v3), unlisted(linuxAMD64)}, 1},
		{"unlisted amd64/v3 only", "amd64", []indexEntry{unlisted(amd64v3), listed(linuxARM64)}, -1},
		{"unlisted arm/v7 only for arm64", "arm64", []indexEntry{unlisted(armv7)}, -1},
		{"unlisted config with no platform", "amd64", []indexEntry{unlisted(ggcrv1.Platform{})}, -1},
		{"listed amd64 with an amd64/v3 config", "amd64", []indexEntry{mislisted(linuxAMD64, amd64v3), listed(linuxAMD64)}, 1},
		{"no image for the daemon's architecture", "s390x", []indexEntry{listed(linuxAMD64), listed(linuxARM64)}, -1},
		{"32-bit arm daemon", "arm", []indexEntry{listed(armv7)}, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref, images := testIndexRegistry(t, tc.index...)
			d := &fakeDaemon{arch: tc.arch}
			cli := fakeDaemonClient(t, d)

			err := loadImage(t.Context(), cli, ref, Registry{})
			if tc.want < 0 {
				if err == nil {
					t.Fatal("loadImage() = nil, want an error")
				}
				if d.loadRequests != 0 {
					t.Errorf("load requests = %d, want 0: no load starts when no image can be chosen", d.loadRequests)
				}
				return
			}
			if err != nil {
				t.Fatalf("loadImage() = %v", err)
			}
			img, _ := d.lookup(LoadedName(ref).String())
			if want := wantID(t, classicStore, images[tc.want]); img.ID != want {
				t.Errorf("loaded the image for %+v, want the one for %+v", img.Platform, tc.index[tc.want].config)
			}
		})
	}
}

// TestLoadImageSingleManifest checks a reference to an image, not an
// index: its config decides whether it can run on the daemon, and one
// that can't is refused before anything is sent.
func TestLoadImageSingleManifest(t *testing.T) {
	for _, tc := range []struct {
		name     string
		arch     string
		platform ggcrv1.Platform
		wantErr  bool
	}{
		{"amd64 on amd64", "amd64", linuxAMD64, false},
		{"arm64/v8 on arm64", "arm64", ggcrv1.Platform{OS: "linux", Architecture: "arm64", Variant: "v8"}, false},
		{"amd64/v3 on amd64", "amd64", ggcrv1.Platform{OS: "linux", Architecture: "amd64", Variant: "v3"}, true},
		{"arm/v7 on arm64", "arm64", ggcrv1.Platform{OS: "linux", Architecture: "arm", Variant: "v7"}, true},
		{"386 on amd64", "amd64", ggcrv1.Platform{OS: "linux", Architecture: "386"}, true},
		{"arm64 on amd64", "amd64", linuxARM64, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref, img := testImageRegistry(t, tc.platform)
			d := &fakeDaemon{arch: tc.arch}
			cli := fakeDaemonClient(t, d)

			err := loadImage(t.Context(), cli, ref, Registry{})
			if tc.wantErr {
				if err == nil {
					t.Fatal("loadImage() = nil, want an error")
				}
				if d.loadRequests != 0 {
					t.Errorf("load requests = %d, want 0: no load starts for an image that can't run", d.loadRequests)
				}
				return
			}
			if err != nil {
				t.Fatalf("loadImage() = %v", err)
			}
			got, _ := d.lookup(LoadedName(ref).String())
			if want := wantID(t, classicStore, img); got.ID != want {
				t.Errorf("daemon has %s as %q, want %s", LoadedName(ref), got.ID, want)
			}
		})
	}
}

// TestLoadImageFailures checks that a load fails when the daemon reports an
// error in the stream, and when it reports success but has no such image
// afterwards.
func TestLoadImageFailures(t *testing.T) {
	ref, _ := gpuRegistry(t)

	t.Run("error in the stream", func(t *testing.T) {
		d := &fakeDaemon{arch: "arm64", failLoad: "unexpected EOF"}
		err := loadImage(t.Context(), fakeDaemonClient(t, d), ref, Registry{})
		if err == nil || !strings.Contains(err.Error(), "unexpected EOF") {
			t.Fatalf("loadImage() = %v, want an error with the stream's message", err)
		}
	})

	t.Run("load did not take", func(t *testing.T) {
		d := &fakeDaemon{arch: "arm64", dropLoad: true}
		err := loadImage(t.Context(), fakeDaemonClient(t, d), ref, Registry{})
		if err == nil || !strings.Contains(err.Error(), "the daemon has no image") {
			t.Fatalf("loadImage() = %v, want an error that the image is not there", err)
		}
	})
}

// archiveFiles returns the regular files of the archive writeArchive
// writes for img, by name.
func archiveFiles(t *testing.T, tag name.Tag, img ggcrv1.Image) map[string][]byte {
	t.Helper()
	var buf bytes.Buffer
	if err := writeArchive(&buf, tag, img); err != nil {
		t.Fatalf("writeArchive() = %v", err)
	}
	files := map[string][]byte{}
	tr := tar.NewReader(&buf)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		if hdr.Typeflag == tar.TypeReg {
			files[hdr.Name] = b
		}
	}
	return files
}

// rawBlob is a blob pushed as is, named by a digest of any algorithm. It
// is a v1.Layer so that remote.WriteLayer pushes it under that digest.
type rawBlob struct {
	b  []byte
	h  ggcrv1.Hash
	mt types.MediaType
}

func newRawBlob(t *testing.T, algo string, mt types.MediaType, b []byte) rawBlob {
	t.Helper()
	hasher, err := ggcrv1.Hasher(algo)
	if err != nil {
		t.Fatal(err)
	}
	hasher.Write(b)
	return rawBlob{b: b, h: ggcrv1.Hash{Algorithm: algo, Hex: hex.EncodeToString(hasher.Sum(nil))}, mt: mt}
}

func (r rawBlob) Digest() (ggcrv1.Hash, error)         { return r.h, nil }
func (r rawBlob) DiffID() (ggcrv1.Hash, error)         { return r.h, nil }
func (r rawBlob) Compressed() (io.ReadCloser, error)   { return io.NopCloser(bytes.NewReader(r.b)), nil }
func (r rawBlob) Uncompressed() (io.ReadCloser, error) { return r.Compressed() }
func (r rawBlob) Size() (int64, error)                 { return int64(len(r.b)), nil }
func (r rawBlob) MediaType() (types.MediaType, error)  { return r.mt, nil }

func (r rawBlob) descriptor() ocispec.Descriptor {
	return ocispec.Descriptor{MediaType: string(r.mt), Digest: digestOf(r.h), Size: int64(len(r.b))}
}

// rawManifest is a manifest or an index pushed byte for byte.
type rawManifest struct {
	b  []byte
	mt types.MediaType
}

func (m rawManifest) RawManifest() ([]byte, error)        { return m.b, nil }
func (m rawManifest) MediaType() (types.MediaType, error) { return m.mt, nil }

// pushRaw pushes v, marshalled, to repo as a manifest of media type mt,
// by its SHA-256 digest, and returns its descriptor.
func pushRaw(t *testing.T, repo name.Repository, mt types.MediaType, v any) ocispec.Descriptor {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	d := sha256Digest(b)
	if err := remote.Put(repo.Digest(d), rawManifest{b: b, mt: mt}); err != nil {
		t.Fatal(err)
	}
	return ocispec.Descriptor{MediaType: string(mt), Digest: digest.Digest(d), Size: int64(len(b))}
}

// pushRawImage pushes config and layers as given, and an OCI image
// manifest naming them by their digests, to repo. It returns the
// manifest's descriptor.
func pushRawImage(t *testing.T, repo name.Repository, config rawBlob, layers ...rawBlob) ocispec.Descriptor {
	t.Helper()
	m := ocispec.Manifest{SchemaVersion: 2, MediaType: ocispec.MediaTypeImageManifest, Config: config.descriptor()}
	for _, b := range append([]rawBlob{config}, layers...) {
		if err := remote.WriteLayer(repo, b); err != nil {
			t.Fatal(err)
		}
	}
	for _, l := range layers {
		m.Layers = append(m.Layers, l.descriptor())
	}
	return pushRaw(t, repo, types.OCIManifestSchema1, m)
}

// rawManifestRepo returns a repository in a new in-process registry that
// also serves, by digest and as they are, the manifests given to serve,
// which returns each one's descriptor. The registry itself refuses to store
// a manifest it can't parse whole.
func rawManifestRepo(t *testing.T) (name.Repository, func(types.MediaType, []byte) ocispec.Descriptor) {
	t.Helper()
	reg := registry.New()
	var mu sync.Mutex
	raw := map[string]rawManifest{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, d, ok := strings.Cut(r.URL.Path, "/manifests/"); ok && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
			mu.Lock()
			m, ok := raw[d]
			mu.Unlock()
			if ok {
				w.Header().Set("Content-Type", string(m.mt))
				w.Header().Set("Docker-Content-Digest", d)
				w.Header().Set("Content-Length", strconv.Itoa(len(m.b)))
				if r.Method == http.MethodGet {
					_, _ = w.Write(m.b)
				}
				return
			}
		}
		reg.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	repo, err := name.NewRepository(strings.TrimPrefix(srv.URL, "http://") + "/imagetest/raw-image")
	if err != nil {
		t.Fatal(err)
	}
	return repo, func(mt types.MediaType, b []byte) ocispec.Descriptor {
		d := sha256Digest(b)
		mu.Lock()
		raw[d] = rawManifest{b: b, mt: mt}
		mu.Unlock()
		return ocispec.Descriptor{MediaType: string(mt), Digest: digest.Digest(d), Size: int64(len(b))}
	}
}

// pushRawImageEdited pushes config and layers to repo, and serves an OCI
// image manifest naming them, as edit returns its JSON (unchanged when
// edit is nil), through serve (see rawManifestRepo). It returns the
// manifest's descriptor.
func pushRawImageEdited(t *testing.T, repo name.Repository, serve func(types.MediaType, []byte) ocispec.Descriptor, edit func([]byte) []byte, config rawBlob, layers ...rawBlob) ocispec.Descriptor {
	t.Helper()
	m := ocispec.Manifest{SchemaVersion: 2, MediaType: ocispec.MediaTypeImageManifest, Config: config.descriptor()}
	for _, b := range append([]rawBlob{config}, layers...) {
		if err := remote.WriteLayer(repo, b); err != nil {
			t.Fatal(err)
		}
	}
	for _, l := range layers {
		m.Layers = append(m.Layers, l.descriptor())
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if edit != nil {
		b = edit(b)
	}
	return serve(types.OCIManifestSchema1, b)
}

// pushRawIndex pushes an OCI index of manifests, in order, to repo, and
// returns its by-digest reference.
func pushRawIndex(t *testing.T, repo name.Repository, manifests ...ocispec.Descriptor) name.Digest {
	t.Helper()
	idx := ocispec.Index{SchemaVersion: 2, MediaType: ocispec.MediaTypeImageIndex, Manifests: manifests}
	return repo.Digest(pushRaw(t, repo, types.OCIImageIndex, idx).Digest.String())
}

// imageBlobs returns the config and the compressed layers of an image for
// platform as raw blobs: the config named by a configAlgo digest, the
// layers by layerAlgo digests. With diffIDAlgo other than sha256, the
// config lists the layers' diff IDs by that algorithm.
func imageBlobs(t *testing.T, platform ggcrv1.Platform, configAlgo, layerAlgo, diffIDAlgo string) (rawBlob, []rawBlob) {
	t.Helper()
	img := ociImage(t, platform)
	cfg, err := img.ConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	cfg = cfg.DeepCopy()
	ls, err := img.Layers()
	if err != nil {
		t.Fatal(err)
	}
	var layers []rawBlob
	for i, l := range ls {
		read := func(rc io.ReadCloser, err error) []byte {
			if err != nil {
				t.Fatal(err)
			}
			defer rc.Close()
			b, err := io.ReadAll(rc)
			if err != nil {
				t.Fatal(err)
			}
			return b
		}
		layers = append(layers, newRawBlob(t, layerAlgo, types.OCILayer, read(l.Compressed())))
		if diffIDAlgo != "sha256" {
			cfg.RootFS.DiffIDs[i] = newRawBlob(t, diffIDAlgo, "", read(l.Uncompressed())).h
		}
	}
	rawConfig, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return newRawBlob(t, configAlgo, types.OCIConfigJSON, rawConfig), layers
}

// TestLoadImageDigestAlgorithms loads images whose manifests name their
// config or layers, or whose config names its diff IDs, by SHA-512
// digests, into a daemon of each store. Docker's image load resolves an
// archive's blobs only by SHA-256 (see checkDigests), so each is refused
// with an error naming the digest, and no load starts. The archive's
// layout can't fix that: one that names a SHA-512 config consistently,
// under blobs/sha512, still can't be imported by the containerd store.
func TestLoadImageDigestAlgorithms(t *testing.T) {
	for _, tc := range []struct {
		name                            string
		configAlgo, layerAlgo, diffAlgo string
		wantErr                         string // empty for a load
	}{
		{"sha256 throughout", "sha256", "sha256", "sha256", ""},
		{"sha512 config", "sha512", "sha256", "sha256", "its config sha512:"},
		{"sha512 layers", "sha256", "sha512", "sha256", "layer 0 sha512:"},
		{"sha512 diff IDs", "sha256", "sha256", "sha512", "layer 0's diff ID sha512:"},
	} {
		for _, store := range stores {
			t.Run(tc.name+"/"+string(store), func(t *testing.T) {
				repo := testRepo(t)
				config, layers := imageBlobs(t, linuxAMD64, tc.configAlgo, tc.layerAlgo, tc.diffAlgo)
				desc := pushRawImage(t, repo, config, layers...)
				ref := repo.Digest(desc.Digest.String())
				d := &fakeDaemon{arch: "amd64", store: store}
				cli := fakeDaemonClient(t, d)

				err := loadImage(t.Context(), cli, ref, Registry{})
				if tc.wantErr == "" {
					if err != nil {
						t.Fatalf("loadImage() = %v", err)
					}
					want := sha256Digest(config.b)
					if store == containerdStore {
						want = desc.Digest.String()
					}
					if got, _ := d.lookup(LoadedName(ref).String()); got.ID != want {
						t.Errorf("daemon has %s as %q, want %s", LoadedName(ref), got.ID, want)
					}
					return
				}
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || !strings.Contains(err.Error(), "can't be loaded over ssh") {
					t.Fatalf("loadImage() = %v, want an error naming %s", err, tc.wantErr)
				}
				if d.loadRequests != 0 {
					t.Errorf("load requests = %d, want 0: no load starts for an image Docker's load can't resolve", d.loadRequests)
				}

				if tc.configAlgo != "sha256" && store == containerdStore {
					img, err := remote.Image(ref)
					if err != nil {
						t.Fatal(err)
					}
					files := archiveFiles(t, LoadedName(ref), img)
					if err := checkLayout(files); err != nil {
						t.Fatalf("the archive is not a consistent OCI layout: %v", err)
					}
					if _, err := importLayout(files); err == nil || !strings.Contains(err.Error(), config.h.String()) {
						t.Errorf("importing the consistent layout = %v, want the SHA-512 config not found", err)
					}
				}
			})
		}
	}
}

// TestLoadImageArtifact checks an index that lists an artifact, an image
// manifest whose config is not an image config, here binary, beside its
// image, both with no platform. The artifact is skipped without parsing
// its config, wherever it is; an image config that fails to parse still
// fails the load; and an artifact referenced by itself is refused.
func TestLoadImageArtifact(t *testing.T) {
	binary := []byte{0x00, 0xff, 0xfe, 0x7b, 0x01}
	artifact := func(t *testing.T, repo name.Repository) ocispec.Descriptor {
		config := newRawBlob(t, "sha256", "application/vnd.example.artifact.config.v1+binary", binary)
		layer := newRawBlob(t, "sha256", "application/vnd.example.artifact.v1", []byte("attestation"))
		return pushRawImage(t, repo, config, layer)
	}
	badImage := func(t *testing.T, repo name.Repository) ocispec.Descriptor {
		_, layers := imageBlobs(t, linuxAMD64, "sha256", "sha256", "sha256")
		return pushRawImage(t, repo, newRawBlob(t, "sha256", types.OCIConfigJSON, binary), layers...)
	}

	for _, tc := range []struct {
		name    string
		before  func(*testing.T, name.Repository) ocispec.Descriptor // listed before the image
		alone   bool                                                 // the reference is the entry itself
		wantErr string                                               // empty for the image to load
	}{
		{"artifact before the image", artifact, false, ""},
		{"image config that does not parse", badImage, false, "reading the image config"},
		{"artifact by itself", artifact, true, "not a runnable image"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := testRepo(t)
			first := tc.before(t, repo)
			config, layers := imageBlobs(t, linuxAMD64, "sha256", "sha256", "sha256")
			image := pushRawImage(t, repo, config, layers...)
			var ref name.Digest
			if tc.alone {
				ref = repo.Digest(first.Digest.String())
			} else {
				ref = pushRawIndex(t, repo, first, image)
			}
			d := &fakeDaemon{arch: "amd64"}
			cli := fakeDaemonClient(t, d)

			err := loadImage(t.Context(), cli, ref, Registry{})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("loadImage() = %v, want an error with %q", err, tc.wantErr)
				}
				if d.loadRequests != 0 {
					t.Errorf("load requests = %d, want 0", d.loadRequests)
				}
				return
			}
			if err != nil {
				t.Fatalf("loadImage() = %v", err)
			}
			if got, want := d.images[LoadedName(ref).String()].ID, sha256Digest(config.b); got != want {
				t.Errorf("loaded %q, want the image, %s", got, want)
			}
		})
	}

	t.Run("artifact only", func(t *testing.T) {
		repo := testRepo(t)
		ref := pushRawIndex(t, repo, artifact(t, repo))
		d := &fakeDaemon{arch: "amd64"}
		err := loadImage(t.Context(), fakeDaemonClient(t, d), ref, Registry{})
		if err == nil || !strings.Contains(err.Error(), "not a runnable image") {
			t.Fatalf("loadImage() = %v, want no image, with the artifact skipped as not runnable", err)
		}
		if d.loadRequests != 0 {
			t.Errorf("load requests = %d, want 0", d.loadRequests)
		}
	})
}

// TestLoadImageConfigPreflight loads images whose config both stores
// refuse once they have read the archive: one whose diff IDs are not one
// for each manifest layer, and one whose config is followed by a second
// JSON value, which go-containerregistry's ConfigFile ignores. Each is
// refused before a load request is sent (see checkConfig). A layerless
// image, with no diff IDs, and an image with a diff ID per layer load.
func TestLoadImageConfigPreflight(t *testing.T) {
	// Each case pushes a linux/amd64 image with its first layers layers,
	// the diff IDs diffIDs picks from theirs, and suffix after its config.
	all := func(h []ggcrv1.Hash) []ggcrv1.Hash { return h }
	for _, tc := range []struct {
		name    string
		layers  int
		diffIDs func([]ggcrv1.Hash) []ggcrv1.Hash
		suffix  string
		wantErr string // empty for a load
	}{
		{"one diff ID per layer", 2, all, "", ""},
		{"layerless image", 0, all, "", ""},
		{"no diff IDs for one layer", 1, func([]ggcrv1.Hash) []ggcrv1.Hash { return []ggcrv1.Hash{} }, "", "names 1 layers but its config lists 0 diff IDs"},
		{"a diff ID short", 2, func(h []ggcrv1.Hash) []ggcrv1.Hash { return h[:1] }, "", "names 2 layers but its config lists 1 diff IDs"},
		{"a diff ID over", 1, func(h []ggcrv1.Hash) []ggcrv1.Hash { return append(h, h[0]) }, "", "names 1 layers but its config lists 2 diff IDs"},
		{"second JSON value after the config", 2, all, "\n{}", "not a single JSON document"},
	} {
		for _, store := range stores {
			t.Run(tc.name+"/"+string(store), func(t *testing.T) {
				repo := testRepo(t)
				rawConfig, layers := imageBlobs(t, linuxAMD64, "sha256", "sha256", "sha256")
				var cfg ggcrv1.ConfigFile
				if err := json.Unmarshal(rawConfig.b, &cfg); err != nil {
					t.Fatal(err)
				}
				layers = layers[:tc.layers]
				cfg.RootFS.DiffIDs = tc.diffIDs(slices.Clip(cfg.RootFS.DiffIDs[:tc.layers]))
				b, err := json.Marshal(cfg)
				if err != nil {
					t.Fatal(err)
				}
				config := newRawBlob(t, "sha256", types.OCIConfigJSON, append(b, tc.suffix...))
				desc := pushRawImage(t, repo, config, layers...)
				ref := repo.Digest(desc.Digest.String())
				d := &fakeDaemon{arch: "amd64", store: store}
				cli := fakeDaemonClient(t, d)

				err = loadImage(t.Context(), cli, ref, Registry{})
				if tc.wantErr == "" {
					if err != nil {
						t.Fatalf("loadImage() = %v", err)
					}
					want := sha256Digest(config.b)
					if store == containerdStore {
						want = desc.Digest.String()
					}
					if got, _ := d.lookup(LoadedName(ref).String()); got.ID != want {
						t.Errorf("daemon has %s as %q, want %s", LoadedName(ref), got.ID, want)
					}
					return
				}
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || !strings.Contains(err.Error(), "can't be loaded over ssh") {
					t.Fatalf("loadImage() = %v, want an error with %q", err, tc.wantErr)
				}
				if d.loadRequests != 0 {
					t.Errorf("load requests = %d, want 0: no load starts for an image both stores refuse", d.loadRequests)
				}
			})
		}
	}
}

// TestLoadImageRawPreflight checks configs and manifests that
// go-containerregistry reads as valid but a store refuses once it has read
// the whole archive: a config with no rootfs, or a null one, which the
// classic store refuses (moby image.NewFromJSON), and a manifest followed
// by a second JSON value, which the containerd store refuses (containerd
// core/images/image.go). The preflight refuses each before any load
// request, on both stores.
func TestLoadImageRawPreflight(t *testing.T) {
	dropRootFS := func(t *testing.T, b []byte) []byte {
		t.Helper()
		var m map[string]json.RawMessage
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		delete(m, "rootfs")
		out, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	// A second rootfs member, null, after the config's own: Go keeps the
	// first one's diff IDs in a value field, and moby's pointer is nil.
	nullRootFS := func(_ *testing.T, b []byte) []byte {
		return append(bytes.TrimSuffix(bytes.TrimSpace(b), []byte("}")), `,"rootfs":null}`...)
	}
	// suffix appends s after the manifest's JSON.
	suffix := func(s string) func([]byte) []byte {
		return func(b []byte) []byte { return append(b, s...) }
	}
	// member adds the member m (`"name":value`) at the end of the manifest.
	member := func(m string) func([]byte) []byte {
		return func(b []byte) []byte {
			return append(bytes.TrimSuffix(bytes.TrimSpace(b), []byte("}")), ","+m+"}"...)
		}
	}
	for _, tc := range []struct {
		name     string
		layers   int
		config   func(*testing.T, []byte) []byte
		manifest func([]byte) []byte
		wantErr  string
	}{
		{name: "layerless config with no rootfs", layers: 0, config: dropRootFS, wantErr: "no rootfs"},
		{name: "layerless config with a null rootfs", layers: 0, config: nullRootFS, wantErr: "no rootfs"},
		{name: "layered config whose last rootfs is null", layers: 2, config: nullRootFS, wantErr: "no rootfs"},
		{name: "second JSON value after the manifest", layers: 2, manifest: suffix("\n{}"), wantErr: "manifest is not a single JSON document"},
		// containerd refuses a manifest with any manifests member, even
		// null or empty, as an index (validateMediaType in containerd
		// core/images/image.go). Registries and go-containerregistry
		// accept it. Go's JSON keys match whatever their case.
		{name: "manifest with a null manifests member", layers: 2, manifest: member(`"manifests":null`), wantErr: "manifests member"},
		{name: "manifest with an empty manifests member", layers: 2, manifest: member(`"manifests":[]`), wantErr: "manifests member"},
		{name: "manifest with a Manifests member", layers: 2, manifest: member(`"Manifests":null`), wantErr: "manifests member"},
		{name: "manifest with a schema 1 fsLayers member", layers: 2, manifest: member(`"fsLayers":null`), wantErr: "fsLayers member"},
		// The member comes last, so it overrides the manifest's own.
		{name: "manifest whose mediaType is an OCI index", layers: 2, manifest: member(`"mediaType":"application/vnd.oci.image.index.v1+json"`), wantErr: "an index type"},
		{name: "manifest whose mediaType is a Docker manifest list", layers: 2, manifest: member(`"mediaType":"application/vnd.docker.distribution.manifest.list.v2+json"`), wantErr: "an index type"},
		// A second layers member, which Go's decoders keep, hides the
		// first one's descriptors from the check but not from the archive.
		{name: "manifest with a second layers member", layers: 2, manifest: member(`"layers":[]`), wantErr: "names a member twice"},
		{name: "manifest with a Layers member", layers: 2, manifest: member(`"Layers":[]`), wantErr: "names a member twice"},
	} {
		for _, store := range stores {
			t.Run(tc.name+"/"+string(store), func(t *testing.T) {
				repo, serve := rawManifestRepo(t)
				rawConfig, layers := imageBlobs(t, linuxAMD64, "sha256", "sha256", "sha256")
				var cfg ggcrv1.ConfigFile
				if err := json.Unmarshal(rawConfig.b, &cfg); err != nil {
					t.Fatal(err)
				}
				layers = layers[:tc.layers]
				cfg.RootFS.DiffIDs = slices.Clip(cfg.RootFS.DiffIDs[:tc.layers])
				b, err := json.Marshal(cfg)
				if err != nil {
					t.Fatal(err)
				}
				if tc.config != nil {
					b = tc.config(t, b)
				}
				config := newRawBlob(t, "sha256", types.OCIConfigJSON, b)
				desc := pushRawImageEdited(t, repo, serve, tc.manifest, config, layers...)
				ref := repo.Digest(desc.Digest.String())
				d := &fakeDaemon{arch: "amd64", store: store}
				cli := fakeDaemonClient(t, d)

				err = loadImage(t.Context(), cli, ref, Registry{})
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || !strings.Contains(err.Error(), "can't be loaded over ssh") {
					t.Fatalf("loadImage() = %v, want an error with %q", err, tc.wantErr)
				}
				if d.loadRequests != 0 {
					t.Errorf("load requests = %d, want 0: no load starts for an image a store refuses", d.loadRequests)
				}
			})
		}
	}
}

// TestLoadImageDescriptorURLs loads images whose manifest descriptors list
// download URLs. A descriptor URL can carry a signed storage token, and the
// archive would send the manifest whole to the host, where the containerd
// store keeps it, so an image with any is refused before anything is sent,
// and the error names the descriptor but not the URL. A null or empty urls
// member carries nothing, so that image loads.
func TestLoadImageDescriptorURLs(t *testing.T) {
	const token = "sig=PLACEHOLDERSASTOKEN"
	signedURL := `["https://example.blob.core.windows.net/private/blob?sv=2024-01-01&sr=c&` + token + `"]`
	// setURLs sets the urls member of the descriptor at path (config,
	// layers.N or subject) in the manifest to value.
	setURLs := func(t *testing.T, path, value string) func([]byte) []byte {
		return func(b []byte) []byte {
			t.Helper()
			var m map[string]json.RawMessage
			if err := json.Unmarshal(b, &m); err != nil {
				t.Fatal(err)
			}
			desc := func(raw json.RawMessage) json.RawMessage {
				var d map[string]json.RawMessage
				if err := json.Unmarshal(raw, &d); err != nil {
					t.Fatal(err)
				}
				d["urls"] = json.RawMessage(value)
				out, err := json.Marshal(d)
				if err != nil {
					t.Fatal(err)
				}
				return out
			}
			switch {
			case path == "config":
				m["config"] = desc(m["config"])
			case path == "subject":
				// Any descriptor will do: the check reads only its urls.
				m["subject"] = desc(m["config"])
			case strings.HasPrefix(path, "layers."):
				var layers []json.RawMessage
				if err := json.Unmarshal(m["layers"], &layers); err != nil {
					t.Fatal(err)
				}
				i, err := strconv.Atoi(strings.TrimPrefix(path, "layers."))
				if err != nil {
					t.Fatal(err)
				}
				layers[i] = desc(layers[i])
				out, err := json.Marshal(layers)
				if err != nil {
					t.Fatal(err)
				}
				m["layers"] = out
			default:
				t.Fatalf("unknown descriptor path %q", path)
			}
			out, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			return out
		}
	}
	for _, tc := range []struct {
		name, path, urls, wantErr string
		raw                       string // if set, the descriptor's urls member as raw JSON, members after it included
	}{
		// A later urls member, which Go's decoders keep, would hide the
		// signed URL from the check, while the archive sends it.
		{name: "signed URL then a null urls member", path: "layers.1", raw: `"urls":` + signedURL + `,"urls":null`, wantErr: "names a member twice"},
		{name: "signed URL then an empty URLs member", path: "config", raw: `"urls":` + signedURL + `,"URLs":[]`, wantErr: "names a member twice"},
		{name: "signed URL on a layer", path: "layers.1", urls: signedURL, wantErr: "layer 1 descriptor lists download URLs"},
		{name: "signed URL on the config", path: "config", urls: signedURL, wantErr: "config descriptor lists download URLs"},
		{name: "signed URL on the subject", path: "subject", urls: signedURL, wantErr: "subject descriptor lists download URLs"},
		// Annotations decode into a map, whose keys Go compares exactly:
		// two differing only in case are two annotations, and load. An
		// exact repeat is still refused.
		{name: "annotations differing only in case", path: "layers.0", raw: `"annotations":{"com.example.revision":"a","com.example.Revision":"b"}`},
		{name: "annotation named twice", path: "config", raw: `"annotations":{"com.example.revision":"a","com.example.revision":"b"}`, wantErr: "names a member twice"},
		{name: "null urls member", path: "layers.0", urls: `null`},
		{name: "empty urls member", path: "layers.0", urls: `[]`},
	} {
		for _, store := range stores {
			t.Run(tc.name+"/"+string(store), func(t *testing.T) {
				edit := setURLs(t, tc.path, tc.urls)
				if tc.raw != "" {
					placeholder := setURLs(t, tc.path, `"RAW"`)
					edit = func(b []byte) []byte {
						return bytes.Replace(placeholder(b), []byte(`"urls":"RAW"`), []byte(tc.raw), 1)
					}
				}
				ref := pushContentTypeImage(t, linuxAMD64, types.OCIManifestSchema1, edit)
				d := &fakeDaemon{arch: "amd64", store: store}
				cli := fakeDaemonClient(t, d)

				err := loadImage(t.Context(), cli, ref, Registry{})
				if tc.wantErr == "" {
					if err != nil {
						t.Fatalf("loadImage() = %v", err)
					}
					if d.loadRequests != 1 {
						t.Errorf("load requests = %d, want 1", d.loadRequests)
					}
					return
				}
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || !strings.Contains(err.Error(), "can't be loaded over ssh") {
					t.Fatalf("loadImage() = %v, want an error with %q", err, tc.wantErr)
				}
				if strings.Contains(err.Error(), token) || strings.Contains(err.Error(), "example") {
					t.Errorf("loadImage() error %q carries the URL", err)
				}
				if d.loadRequests != 0 {
					t.Errorf("load requests = %d, want 0: no load starts for an image whose manifest carries download URLs", d.loadRequests)
				}
			})
		}
	}
}

// TestLoadImageConfigSize loads images whose manifest gives the config a
// size over maxConfigBytes, or -1 (unknown), which go-containerregistry
// reads to the end of a response a registry can stream without end. Each
// is refused before the config is read at all.
func TestLoadImageConfigSize(t *testing.T) {
	orig := maxConfigBytes
	maxConfigBytes = 1 << 10
	t.Cleanup(func() { maxConfigBytes = orig })
	for _, tc := range []struct {
		name     string
		pad      int  // bytes of label added to the config
		unknown  bool // the manifest gives the config's size as -1, and the registry streams it
		index    bool // the image is the child of an index
		wantSize string
	}{
		{name: "declared size over the limit", pad: 2 << 10, wantSize: "size of 2"},
		{name: "unknown size, streamed", unknown: true, wantSize: "size of -1"},
		{name: "declared size over the limit in an index", pad: 2 << 10, index: true, wantSize: "size of 2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rawConfig, layers := imageBlobs(t, linuxAMD64, "sha256", "sha256", "sha256")
			config := rawConfig
			if tc.pad > 0 {
				var cfg ggcrv1.ConfigFile
				if err := json.Unmarshal(rawConfig.b, &cfg); err != nil {
					t.Fatal(err)
				}
				cfg.Config.Labels = map[string]string{"pad": strings.Repeat("x", tc.pad)}
				b, err := json.Marshal(cfg)
				if err != nil {
					t.Fatal(err)
				}
				config = newRawBlob(t, "sha256", types.OCIConfigJSON, b)
			}
			configPath := "/blobs/" + config.h.String()

			reg := registry.New()
			var mu sync.Mutex
			manifests := map[string]rawManifest{}
			var configReads atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, configPath) {
					configReads.Add(1)
					if tc.unknown {
						// No Content-Length: chunks until 4 MiB, far over
						// the limit, or the client gives up.
						chunk := bytes.Repeat([]byte("x"), 64<<10)
						for range 64 {
							if _, err := w.Write(chunk); err != nil {
								return
							}
							if f, ok := w.(http.Flusher); ok {
								f.Flush()
							}
						}
						return
					}
				}
				if _, d, ok := strings.Cut(r.URL.Path, "/manifests/"); ok && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
					mu.Lock()
					m, ok := manifests[d]
					mu.Unlock()
					if ok {
						w.Header().Set("Content-Type", string(m.mt))
						w.Header().Set("Docker-Content-Digest", d)
						w.Header().Set("Content-Length", strconv.Itoa(len(m.b)))
						if r.Method == http.MethodGet {
							_, _ = w.Write(m.b)
						}
						return
					}
				}
				reg.ServeHTTP(w, r)
			}))
			t.Cleanup(srv.Close)
			repo, err := name.NewRepository(strings.TrimPrefix(srv.URL, "http://") + "/imagetest/config-size")
			if err != nil {
				t.Fatal(err)
			}
			for _, b := range append([]rawBlob{config}, layers...) {
				if err := remote.WriteLayer(repo, b); err != nil {
					t.Fatal(err)
				}
			}
			configReads.Store(0)
			serve := func(mt types.MediaType, v any) ocispec.Descriptor {
				b, err := json.Marshal(v)
				if err != nil {
					t.Fatal(err)
				}
				d := sha256Digest(b)
				mu.Lock()
				manifests[d] = rawManifest{b: b, mt: mt}
				mu.Unlock()
				return ocispec.Descriptor{MediaType: string(mt), Digest: digest.Digest(d), Size: int64(len(b))}
			}
			m := ocispec.Manifest{SchemaVersion: 2, MediaType: ocispec.MediaTypeImageManifest, Config: config.descriptor()}
			if tc.unknown {
				m.Config.Size = -1
			}
			for _, l := range layers {
				m.Layers = append(m.Layers, l.descriptor())
			}
			desc := serve(types.OCIManifestSchema1, m)
			ref := repo.Digest(desc.Digest.String())
			if tc.index {
				desc.Platform = &ocispec.Platform{OS: "linux", Architecture: "amd64"}
				idx := serve(types.OCIImageIndex, ocispec.Index{SchemaVersion: 2, MediaType: ocispec.MediaTypeImageIndex, Manifests: []ocispec.Descriptor{desc}})
				ref = repo.Digest(idx.Digest.String())
			}
			d := &fakeDaemon{arch: "amd64", store: classicStore}

			err = loadImage(t.Context(), fakeDaemonClient(t, d), ref, Registry{})
			if err == nil || !strings.Contains(err.Error(), tc.wantSize) || !strings.Contains(err.Error(), "a load reads a config of 0 to 1024 bytes") {
				t.Fatalf("loadImage() = %v, want an error with %q and the limit", err, tc.wantSize)
			}
			if n := configReads.Load(); n != 0 {
				t.Errorf("config reads = %d, want 0: the size is refused before the config is read", n)
			}
			if d.loadRequests != 0 {
				t.Errorf("load requests = %d, want 0", d.loadRequests)
			}
		})
	}
}

// paramContentType is an OCI image manifest's media type with a parameter,
// as a registry may send it as the manifest's Content-Type.
const paramContentType = types.OCIManifestSchema1 + "; charset=utf-8"

// pushContentTypeImage pushes an image for platform to a new in-process
// registry, which serves its manifest, edited by edit if it is not nil,
// with contentType, and returns its by-digest reference.
func pushContentTypeImage(t *testing.T, platform ggcrv1.Platform, contentType types.MediaType, edit func([]byte) []byte) name.Digest {
	t.Helper()
	repo, serve := rawManifestRepo(t)
	config, layers := imageBlobs(t, platform, "sha256", "sha256", "sha256")
	serveAs := func(_ types.MediaType, b []byte) ocispec.Descriptor { return serve(contentType, b) }
	desc := pushRawImageEdited(t, repo, serveAs, edit, config, layers...)
	return repo.Digest(desc.Digest.String())
}

// TestLoadImageContentTypeParameter loads an image whose registry sends
// its manifest's Content-Type with a parameter, or as generic JSON, into
// each store. The archive's index.json names the manifest by its media
// type alone, or by the manifest's own mediaType member for a generic
// type, which the containerd store matches whole, so the image is usable
// there too.
func TestLoadImageContentTypeParameter(t *testing.T) {
	for _, store := range stores {
		for _, contentType := range []types.MediaType{paramContentType, "application/json", "application/json; charset=utf-8"} {
			t.Run(string(store)+"/"+string(contentType), func(t *testing.T) {
				ref := pushContentTypeImage(t, linuxAMD64, contentType, nil)
				d := &fakeDaemon{arch: "amd64", store: store}
				cli := fakeDaemonClient(t, d)

				if err := loadImage(t.Context(), cli, ref, Registry{}); err != nil {
					t.Fatalf("loadImage() = %v", err)
				}
				if _, ok := d.lookup(LoadedName(ref).String()); !ok {
					t.Errorf("the daemon has no image %s", LoadedName(ref))
				}
			})
		}
	}
}

// TestLoadImageGenericContentTypeNoMediaType loads an image whose registry
// serves its manifest as generic JSON, and whose manifest has no mediaType
// member. Nothing names its type, so the load fails before anything is
// sent.
func TestLoadImageGenericContentTypeNoMediaType(t *testing.T) {
	dropMediaType := func(b []byte) []byte {
		var m map[string]json.RawMessage
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		delete(m, "mediaType")
		out, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	for _, store := range stores {
		t.Run(string(store), func(t *testing.T) {
			ref := pushContentTypeImage(t, linuxAMD64, "application/json", dropMediaType)
			d := &fakeDaemon{arch: "amd64", store: store}
			cli := fakeDaemonClient(t, d)

			err := loadImage(t.Context(), cli, ref, Registry{})
			if err == nil || !strings.Contains(err.Error(), "names no image or index media type") {
				t.Fatalf("loadImage() = %v, want an error that the manifest names no media type", err)
			}
			d.mu.Lock()
			defer d.mu.Unlock()
			if d.loadRequests != 0 {
				t.Errorf("load requests = %d, want 0: no load starts for a manifest of no known type", d.loadRequests)
			}
		})
	}
}

func TestManifestMediaType(t *testing.T) {
	for _, tc := range []struct {
		served types.MediaType
		raw    string
		want   types.MediaType // empty for an error
	}{
		{served: types.OCIManifestSchema1, raw: `{}`, want: types.OCIManifestSchema1},
		{served: paramContentType, raw: `{}`, want: types.OCIManifestSchema1},
		{served: "application/json", raw: `{"mediaType":"` + string(types.DockerManifestSchema2) + `"}`, want: types.DockerManifestSchema2},
		{served: "application/json", raw: `{"mediaType":"` + string(types.OCIImageIndex) + `"}`, want: types.OCIImageIndex},
		{served: "", raw: `{"mediaType":"` + string(types.OCIManifestSchema1) + `"}`, want: types.OCIManifestSchema1},
		{served: "application/json", raw: `{}`},
		{served: "application/json", raw: `{"mediaType":"application/json"}`},
		{served: "text/plain", raw: `not json`},
	} {
		got, err := manifestMediaType(tc.served, []byte(tc.raw))
		switch {
		case tc.want == "" && err == nil:
			t.Errorf("manifestMediaType(%q, %s) = %q, want an error", tc.served, tc.raw, got)
		case tc.want != "" && (err != nil || got != tc.want):
			t.Errorf("manifestMediaType(%q, %s) = %q, %v, want %q", tc.served, tc.raw, got, err, tc.want)
		}
	}
}

// TestLoadImageRegistryGuard checks the transport a load reads through
// (registryGuard). A load sends nothing over plain HTTP to a registry that
// is not on a loopback address, its credentials least of all: not when
// HTTPS fails and go-containerregistry falls back to HTTP for a private
// address, not to a token realm on plain HTTP, and not after a redirect to
// plain HTTP. And it stops a registry that redirects to itself after
// maxRedirects. Every connection the load's transport opens reaches this
// test's servers, whatever its address: a plain one plainSrv, which records
// what it receives and asks for basic credentials, and a TLS one the case's
// registry, if it has one.
func TestLoadImageRegistryGuard(t *testing.T) {
	const host = "10.255.0.1:5000" // RFC 1918, so go-containerregistry tries HTTP when HTTPS fails
	// requireBasic answers 401 with a basic challenge unless r has basic
	// credentials, and reports whether it did.
	requireBasic := func(w http.ResponseWriter, r *http.Request) bool {
		if _, _, ok := r.BasicAuth(); ok {
			return false
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="imagetest"`)
		w.WriteHeader(http.StatusUnauthorized)
		return true
	}
	// presigned is a placeholder credential in the query of each redirect,
	// as an S3-compatible blob store's presigned URL carries one. A refused
	// redirect's error must not repeat it.
	const presigned = "?X-Amz-Credential=placeholder&X-Amz-Signature=placeholder-signature"
	// bearer answers 401 with a Bearer challenge whose realm is realm on the
	// registry's host. The token requests in these cases all fail, so no
	// request ever carries a token.
	bearer := func(w http.ResponseWriter, realm string) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="https://`+host+realm+`",service="imagetest"`)
		w.WriteHeader(http.StatusUnauthorized)
	}
	// tokenHost is another public HTTPS origin a token service may
	// redirect to. The test's TLS dialer reaches the registry's own
	// server for it, which counts its requests as foreign.
	const tokenHost = "tokens.example.com"
	// publicRealm is a token service on a public address (TEST-NET-1),
	// which the TLS dialer also reaches the registry's server for. Its
	// requests are not foreign; those to any other authority are.
	const publicRealm = "192.0.2.1:5000"
	// nameRealm is a token service on a DNS name, reached the same way.
	const nameRealm = "token.example"
	// v6Realm is a token service on a public IPv6 address (documentation
	// range), reached the same way, as net/http sends its Host header.
	const v6Realm = "[2001:db8::1]"
	// wideHost is the Host header net/http sends for t\uff4fken.example.
	wideHost, err := idna.Punycode.ToASCII("t\uff4fken.example")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		registry http.HandlerFunc    // over HTTPS; nil when HTTPS connections fail
		auth     authn.Authenticator // the keychain's; nil for basic credentials
		wantErr  string              // empty for any error
		// tokenPost: the case's token service must receive the OAuth POST
		// with its refresh token, so that the case exercises what the
		// load does with the token service's answer.
		tokenPost bool
		// wideRealm: the registry's server also answers the Host header
		// net/http sends for t\uff4fken.example (its raw Punycode).
		wideRealm bool
		// secret, when set, is something else the token service sent
		// that neither the error nor the log may repeat.
		secret string
	}{
		{name: "registry only on plain HTTP", wantErr: "plain HTTP"},
		// go-containerregistry refuses this realm itself, before any request.
		{name: "token realm on plain HTTP", wantErr: `realm scheme "http" not allowed`, registry: func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="http://`+host+`/token",service="imagetest"`)
			w.WriteHeader(http.StatusUnauthorized)
		}},
		// A redirect to plain HTTP on the registry's own host is sent over
		// HTTPS (go-containerregistry's schemeTransport), so this one goes
		// to another host.
		{name: "redirect to plain HTTP", wantErr: "plain HTTP", registry: func(w http.ResponseWriter, r *http.Request) {
			if requireBasic(w, r) || r.URL.Path == "/v2/" {
				return
			}
			http.Redirect(w, r, "http://blobs.example.com"+r.URL.Path+presigned, http.StatusTemporaryRedirect)
		}},
		// A redirect whose Location net/http can't parse, a network-path
		// reference with an invalid escape and a presigned query, is
		// refused without repeating the Location.
		{name: "malformed redirect", wantErr: "Location header is not a valid URL", registry: func(w http.ResponseWriter, r *http.Request) {
			if requireBasic(w, r) || r.URL.Path == "/v2/" {
				return
			}
			w.Header().Set("Location", "//blobs.example.invalid/a%zz"+presigned)
			w.WriteHeader(http.StatusTemporaryRedirect)
		}},
		{name: "redirect loop", wantErr: fmt.Sprintf("stopped after %d redirects", maxRedirects), registry: func(w http.ResponseWriter, r *http.Request) {
			if requireBasic(w, r) || r.URL.Path == "/v2/" {
				return
			}
			http.Redirect(w, r, "https://"+host+r.URL.Path+presigned, http.StatusTemporaryRedirect)
		}},
		// The ping and the token request have net/http's redirect limit, or
		// go-containerregistry's realm check with the same one, whose error
		// quotes the raw Location of the redirect it refuses: a relative
		// one with a query carries it past redactURLQueries.
		{name: "relative redirect loop on the ping", wantErr: fmt.Sprintf("stopped after %d redirects", maxRedirects), registry: func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", "/v2/"+presigned)
			w.WriteHeader(http.StatusTemporaryRedirect)
		}},
		{name: "relative redirect loop on the token realm", wantErr: fmt.Sprintf("stopped after %d redirects", maxRedirects), registry: func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/token" {
				w.Header().Set("Location", "/token"+presigned)
				w.WriteHeader(http.StatusTemporaryRedirect)
				return
			}
			bearer(w, "/token")
		}},
		// An identity token makes the token request an OAuth POST with the
		// refresh token in its body, which net/http resends on a 307.
		{name: "token redirect to another origin", auth: authn.FromConfig(authn.AuthConfig{IdentityToken: "placeholder-refresh-token"}), wantErr: "to another origin", registry: func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/token" {
				http.Redirect(w, r, "https://"+tokenHost+"/token", http.StatusTemporaryRedirect)
				return
			}
			bearer(w, "/token")
		}},
		// A token service on a public address redirecting to the same
		// address as an IPv4-mapped IPv6 literal: another HTTP authority,
		// which a proxy can route to another service. The address is public
		// so that go-containerregistry's own realm check lets the request
		// through and the guard is what refuses it.
		{name: "token redirect to the IPv4-mapped address", auth: authn.FromConfig(authn.AuthConfig{IdentityToken: "placeholder-refresh-token"}), wantErr: "to another origin", registry: func(w http.ResponseWriter, r *http.Request) {
			if r.Host == publicRealm {
				h, port, _ := net.SplitHostPort(publicRealm)
				http.Redirect(w, r, "https://[::ffff:"+h+"]:"+port+"/token", http.StatusTemporaryRedirect)
				return
			}
			w.Header().Set("WWW-Authenticate", `Bearer realm="https://`+publicRealm+`/token",service="imagetest"`)
			w.WriteHeader(http.StatusUnauthorized)
		}},
		// A redirect status without a Location, which net/http returns as
		// it is, its body echoing the refresh token.
		{name: "token 307 without a Location echoing the refresh token", wantErr: "unexpected status code 307", auth: authn.FromConfig(authn.AuthConfig{IdentityToken: "placeholder-refresh-token"}), tokenPost: true, registry: func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/token" {
				_ = r.ParseForm()
				w.WriteHeader(http.StatusTemporaryRedirect)
				_, _ = fmt.Fprintf(w, "rejected %s", r.PostForm.Get("refresh_token"))
				return
			}
			bearer(w, "/token")
		}},
		// A token realm redirecting off HTTPS with a path-only Location,
		// which go-containerregistry's realm check would quote whole.
		{name: "token realm redirect to a path-only plain HTTP URL", wantErr: "only over HTTPS", registry: func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/token" {
				w.Header().Set("Location", "http:/token"+presigned)
				w.WriteHeader(http.StatusTemporaryRedirect)
				return
			}
			bearer(w, "/token")
		}},
		// A redirect whose Location has a scheme but no host, which
		// net/http's error would quote, query and all.
		{name: "hostless HTTPS redirect", wantErr: "has no host", registry: func(w http.ResponseWriter, r *http.Request) {
			if requireBasic(w, r) || r.URL.Path == "/v2/" {
				return
			}
			w.Header().Set("Location", "https:/bucket/key"+presigned)
			w.WriteHeader(http.StatusTemporaryRedirect)
		}},
		// A token error whose code isn't a registry error code is withheld
		// whole: the code could be the echoed credential.
		// The code is the echoed refresh token, upper case and shaped like
		// a code, so only the list of registry codes withholds it.
		{name: "token error with an unknown code", wantErr: "unexpected status code 400", auth: authn.FromConfig(authn.AuthConfig{IdentityToken: "PLACEHOLDER_REFRESH_TOKEN"}), tokenPost: true, registry: func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/token" {
				_ = r.ParseForm()
				w.WriteHeader(http.StatusBadRequest)
				_, _ = fmt.Fprintf(w, `{"errors":[{"code":%q},{"code":"DENIED"}]}`, r.PostForm.Get("refresh_token"))
				return
			}
			bearer(w, "/token")
		}},
		// A Bearer realm with a scheme but no host: net/http's error for
		// the token request quotes it, query and all.
		{name: "hostless token realm", wantErr: "no host", registry: func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="https:/token`+presigned+`",service="imagetest"`)
			w.WriteHeader(http.StatusUnauthorized)
		}},
		// The same as an opaque URL, with no slash after the scheme.
		{name: "opaque token realm", wantErr: "no host", registry: func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="https:token`+presigned+`",service="imagetest"`)
			w.WriteHeader(http.StatusUnauthorized)
		}},
		// The same with a space in the realm before its query, which the
		// challenge parser keeps in the quoted value and net/url in the
		// opaque or hostless path; net/http's error quotes it whole.
		{name: "opaque token realm with a space", wantErr: "no host", registry: func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="https:token path`+presigned+`",service="imagetest"`)
			w.WriteHeader(http.StatusUnauthorized)
		}},
		{name: "hostless token realm with a space", wantErr: "no host", registry: func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="https:/token path`+presigned+`",service="imagetest"`)
			w.WriteHeader(http.StatusUnauthorized)
		}},
		// A token service on an IPv6 address redirecting the OAuth POST to
		// another spelling of that address: the same dial target, but
		// net/http sends the literal as spelled in the Host header, another
		// authority a gateway can route elsewhere, so the second spelling
		// receives nothing. The address is public (documentation range) so
		// that go-containerregistry's realm check lets it through.
		{name: "token redirect to another spelling of its IPv6 address", auth: authn.FromConfig(authn.AuthConfig{IdentityToken: "placeholder-refresh-token"}), wantErr: "to another origin", registry: func(w http.ResponseWriter, r *http.Request) {
			if r.Host == v6Realm {
				http.Redirect(w, r, "https://[2001:db8:0::1]/oauth", http.StatusTemporaryRedirect)
				return
			}
			w.Header().Set("WWW-Authenticate", `Bearer realm="https://`+v6Realm+`/token",service="imagetest"`)
			w.WriteHeader(http.StatusUnauthorized)
		}},
		// The same with an explicit default port: net/http sends
		// token.example:443 as the Host, which a gateway (Envoy, by
		// default) matches apart from token.example.
		{name: "token redirect to its host with an explicit default port", auth: authn.FromConfig(authn.AuthConfig{IdentityToken: "placeholder-refresh-token"}), wantErr: "to another origin", registry: func(w http.ResponseWriter, r *http.Request) {
			if r.Host == nameRealm {
				http.Redirect(w, r, "https://"+nameRealm+":443/oauth", http.StatusTemporaryRedirect)
				return
			}
			w.Header().Set("WWW-Authenticate", `Bearer realm="https://`+nameRealm+`/token",service="imagetest"`)
			w.WriteHeader(http.StatusUnauthorized)
		}},
		// A token service redirecting to a private or loopback address with
		// a network-path Location whose query holds a space: net/http quotes
		// the raw Location, and go-containerregistry's refusal quotes the
		// https URL it resolved, which differs; neither may keep the query.
		{name: "token redirect to a private address with a spaced query", wantErr: "refusing token-server redirect", registry: func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/token" {
				w.Header().Set("Location", "//192.168.1.2/token?hint=two words&X-Amz-Signature=placeholder")
				w.WriteHeader(http.StatusTemporaryRedirect)
				return
			}
			bearer(w, "/token")
		}},
		{name: "token redirect to loopback with a spaced query", wantErr: "refusing token-server redirect", registry: func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/token" {
				w.Header().Set("Location", "//127.0.0.1/token?note=hello world&X-Amz-Signature=placeholder")
				w.WriteHeader(http.StatusTemporaryRedirect)
				return
			}
			bearer(w, "/token")
		}},
		// A token service on a fullwidth host redirecting the OAuth POST to
		// a path of its own: the same dial target and the same Host header
		// on both hops, though that host's lookup and Host forms differ,
		// so the body follows and the redirected POST's answer is the
		// error.
		{name: "token redirect within a fullwidth host", wideRealm: true, auth: authn.FromConfig(authn.AuthConfig{IdentityToken: "placeholder-refresh-token"}), tokenPost: true, wantErr: "DENIED", registry: func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/token":
				http.Redirect(w, r, "/oauth", http.StatusTemporaryRedirect)
			case "/oauth":
				if r.ParseForm() != nil || r.PostForm.Get("refresh_token") == "" {
					w.WriteHeader(http.StatusTeapot)
					return
				}
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"errors":[{"code":"DENIED"}]}`)
			default:
				w.Header().Set("WWW-Authenticate", "Bearer realm=\"https://t\uff4fken.example/token\",service=\"imagetest\"")
				w.WriteHeader(http.StatusUnauthorized)
			}
		}},
		// A token service redirecting to its own name with a fullwidth
		// letter: IDNA's lookup form is the same, so it is dialed the
		// same, but net/http sends the raw Punycode as the Host, another
		// authority, which a gateway can route to another backend.
		{name: "token redirect to a fullwidth spelling of its host", auth: authn.FromConfig(authn.AuthConfig{IdentityToken: "placeholder-refresh-token"}), wantErr: "to another origin", registry: func(w http.ResponseWriter, r *http.Request) {
			if r.Host == nameRealm {
				http.Redirect(w, r, "https://t\uff4fken.example/token", http.StatusTemporaryRedirect)
				return
			}
			w.Header().Set("WWW-Authenticate", `Bearer realm="https://`+nameRealm+`/token",service="imagetest"`)
			w.WriteHeader(http.StatusUnauthorized)
		}},
		// A token service's 200 with an error that repeats the realm's
		// signed query in a path-only form.
		{name: "token 200 error repeating the realm query", wantErr: "no token in bearer response", registry: func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/token" {
				_, _ = fmt.Fprintf(w, `{"error":"denied %s"}`, r.URL.RequestURI())
				return
			}
			bearer(w, "/token"+presigned)
		}},
		// A token service's 200 without a token, but with a refresh token,
		// which go-containerregistry would quote whole in its error.
		{name: "OAuth token response without a token", wantErr: "no token in bearer response", tokenPost: true, auth: authn.FromConfig(authn.AuthConfig{IdentityToken: "placeholder-refresh-token"}), registry: func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/token" {
				_, _ = io.WriteString(w, `{"refresh_token":"placeholder-new-refresh-token"}`)
				return
			}
			bearer(w, "/token")
		}},
		// A 200 with a token whose expires_in is a number past an int:
		// go-containerregistry's decoding error would quote the number,
		// which a token service can make a credential.
		{name: "token response with an expires_in past an int", wantErr: "no token in bearer response", secret: "98765432109876543210987", registry: func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/token" {
				_, _ = io.WriteString(w, `{"token":"placeholder-token","expires_in":98765432109876543210987}`)
				return
			}
			bearer(w, "/token")
		}},
		{name: "token GET response without a token", wantErr: "no token in bearer response", registry: func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/token" {
				_, _ = io.WriteString(w, `{"refresh_token":"placeholder-new-refresh-token"}`)
				return
			}
			bearer(w, "/token")
		}},
		// A token service's error echoing the OAuth form, refresh token
		// and all, with no query on the realm.
		{name: "token service error echoing the refresh token", auth: authn.FromConfig(authn.AuthConfig{IdentityToken: "placeholder-refresh-token"}), wantErr: "400", registry: func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/token" {
				_ = r.ParseForm()
				w.WriteHeader(http.StatusBadRequest)
				_, _ = fmt.Fprintf(w, `{"error":"invalid_grant","error_description":"rejected %s"}`, r.PostForm.Get("refresh_token"))
				return
			}
			bearer(w, "/token")
		}},
		// A realm with a query of its own, which the token service's error
		// body repeats in a path-only form.
		{name: "token service error repeating the realm query", wantErr: "DENIED", registry: func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/token" {
				w.WriteHeader(http.StatusForbidden)
				_, _ = fmt.Fprintf(w, `{"errors":[{"code":"DENIED","message":"denied %s"}]}`, r.URL.RequestURI())
				return
			}
			bearer(w, "/token"+presigned)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var plain []string
			plainSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = r.ParseForm()
				mu.Lock()
				plain = append(plain, fmt.Sprintf("%s %s authorization=%t password=%t", r.Method, r.URL.Path, r.Header.Get("Authorization") != "", r.Form.Get("password") != ""))
				mu.Unlock()
				if !requireBasic(w, r) {
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(plainSrv.Close)
			// tlsHits counts the registry's requests. Past 50 it stops
			// redirecting, so a broken limit fails the count below instead
			// of growing without end.
			var tlsHits, foreign, tokenPosts atomic.Int32
			tlsAddr := ""
			if tc.registry != nil {
				srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodPost && r.URL.Path == "/token" && r.ParseForm() == nil && r.PostForm.Get("refresh_token") != "" {
						tokenPosts.Add(1)
					}
					if r.Host != host && r.Host != publicRealm && r.Host != nameRealm && r.Host != v6Realm && (!tc.wideRealm || r.Host != wideHost) {
						foreign.Add(1)
						w.WriteHeader(http.StatusNotFound)
						return
					}
					if tlsHits.Add(1) > 50 {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					tc.registry(w, r)
				}))
				t.Cleanup(srv.Close)
				tlsAddr = srv.Listener.Addr().String()
			}
			orig := registryTransport
			t.Cleanup(func() { registryTransport = orig })
			var dialer net.Dialer
			registryTransport = &http.Transport{
				DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
					return dialer.DialContext(ctx, network, plainSrv.Listener.Addr().String())
				},
				DialTLSContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
					if tlsAddr == "" {
						return nil, errors.New("this registry serves no HTTPS")
					}
					d := tls.Dialer{Config: &tls.Config{InsecureSkipVerify: true}} //nolint:gosec // the test's own server
					return d.DialContext(ctx, network, tlsAddr)
				},
			}
			ref, err := name.ParseReference(host + "/imagetest/gpu-image:latest")
			if err != nil {
				t.Fatal(err)
			}
			auth := tc.auth
			if auth == nil {
				auth = &authn.Basic{Username: "user", Password: "secret"}
			}
			kc := registryKeychain{registry: host, auth: auth}
			d := &fakeDaemon{arch: "amd64", store: classicStore}
			cli := fakeDaemonClient(t, d)

			// Through pullImage, whose retry warning logs the load's error;
			// the first warning cancels the retries, so each case runs one
			// attempt.
			var logs bytes.Buffer
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx = clog.WithLogger(ctx, clog.New(cancelOnWarn{Handler: slog.NewTextHandler(&logs, nil), cancel: cancel}))
			h := &Host{LoadImagesOverSSH: true, Registry: Registry{Keychain: kc}}
			err = h.pullImage(ctx, cli, ref)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("pullImage() = %v, want an error with %q", err, tc.wantErr)
			}
			if !strings.Contains(logs.String(), "failed to pull image, retrying") {
				t.Errorf("pullImage logged no retry warning: %s", logs.String())
			}
			// Any case: an echoed credential can be upper case, an error code.
			for what, s := range map[string]string{"error": err.Error(), "log": logs.String()} {
				if strings.Contains(strings.ToLower(s), "placeholder") {
					t.Errorf("the pull's %s carries the credential: %s", what, s)
				}
				if tc.secret != "" && strings.Contains(s, tc.secret) {
					t.Errorf("the pull's %s carries %q, which the token service sent: %s", what, tc.secret, s)
				}
			}
			if n := foreign.Load(); n != 0 {
				t.Errorf("another origin received %d requests, want none", n)
			}
			if tc.tokenPost && tokenPosts.Load() == 0 {
				t.Error("the token service received no OAuth POST with a refresh token")
			}
			mu.Lock()
			defer mu.Unlock()
			if len(plain) != 0 {
				t.Errorf("the plain HTTP server received %q, want nothing", plain)
			}
			// The ping, the first request, and one for each redirect followed.
			if n := tlsHits.Load(); n > 2+maxRedirects {
				t.Errorf("the registry received %d requests, want at most %d", n, 2+maxRedirects)
			}
			if d.loadRequests != 0 {
				t.Errorf("load requests = %d, want 0", d.loadRequests)
			}
		})
	}
}

// TestLoadImageRedirectedBlobErrorBody checks that a layer read the
// registry redirects to a presigned URL, which then fails with a body that
// repeats the request target, as an object store's error does, leaves the
// signature out of both the load's error and its warning: whether it fails
// with an error status, a 2xx other than 200 (202), or a redirect net/http
// doesn't follow (a 301 or 307 without a Location).
func TestLoadImageRedirectedBlobErrorBody(t *testing.T) {
	const signature = "placeholder-signature"
	for _, tc := range []struct {
		name       string
		status     int
		wantStatus string
		// location, when set, is the layer redirect's raw Location in place of the store's URL.
		location string
	}{
		{name: "error status", status: http.StatusForbidden, wantStatus: "403"},
		{name: "redirect without Location", status: http.StatusMovedPermanently, wantStatus: "301"},
		{name: "temporary redirect without Location", status: http.StatusTemporaryRedirect, wantStatus: "307"},
		// A 2xx other than 200: go-containerregistry's blob read accepts only 200 and puts the body in its error.
		{name: "accepted", status: http.StatusAccepted, wantStatus: "202"},
		// A layer redirect whose Location net/http can't parse, with a presigned query: the manifest
		// and config load, and the blob read's error and the warning omit the query.
		{
			name:       "malformed layer redirect",
			wantStatus: "Location header is not a valid URL",
			location:   "//blobs.example.invalid/a%zz?X-Amz-Credential=placeholder&X-Amz-Signature=" + signature,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			img := ociImage(t, ggcrv1.Platform{OS: "linux", Architecture: "amd64"})
			layers, err := img.Layers()
			if err != nil {
				t.Fatal(err)
			}
			layer, err := layers[0].Digest()
			if err != nil {
				t.Fatal(err)
			}
			reg := registry.New()
			var storeHits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasPrefix(r.URL.Path, "/bucket/"):
					storeHits.Add(1)
					w.Header().Set("Content-Type", "application/xml")
					w.WriteHeader(tc.status)
					_, _ = fmt.Fprintf(w, "<Error><Code>AccessDenied</Code><Resource>%s</Resource></Error>", r.URL.RequestURI())
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/blobs/"+layer.String()) && tc.location != "":
					w.Header().Set("Location", tc.location)
					w.WriteHeader(http.StatusTemporaryRedirect)
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/blobs/"+layer.String()):
					http.Redirect(w, r, "/bucket/"+layer.Hex+"?X-Amz-Credential=placeholder&X-Amz-Signature="+signature, http.StatusTemporaryRedirect)
				default:
					reg.ServeHTTP(w, r)
				}
			}))
			t.Cleanup(srv.Close)
			repo, err := name.NewRepository(strings.TrimPrefix(srv.URL, "http://") + "/imagetest/gpu-image")
			if err != nil {
				t.Fatal(err)
			}
			if err := remote.Write(repo.Tag("latest"), img); err != nil {
				t.Fatal(err)
			}

			var logs bytes.Buffer
			ctx := clog.WithLogger(t.Context(), clog.New(slog.NewTextHandler(&logs, nil)))
			d := &fakeDaemon{arch: "amd64", store: classicStore}
			err = loadImage(ctx, fakeDaemonClient(t, d), repo.Tag("latest"), Registry{})
			if err == nil {
				t.Fatal("loadImage() = nil, want the layer read's error")
			}
			if tc.location == "" && storeHits.Load() == 0 {
				t.Fatal("the redirect target was never read")
			}
			if !strings.Contains(err.Error(), tc.wantStatus) {
				t.Errorf("loadImage() = %v, want the %s status in the error", err, tc.wantStatus)
			}
			for what, s := range map[string]string{"error": err.Error(), "log": logs.String()} {
				if strings.Contains(s, signature) || strings.Contains(s, "placeholder") {
					t.Errorf("the load's %s repeats the presigned query: %s", what, s)
				}
			}
			if !strings.Contains(logs.String(), "image load failed") {
				t.Errorf("logs = %q, want the load's warning", logs.String())
			}
		})
	}
}

// TestLoadImageRedirectedBlobReferer checks that a presigned blob URL that
// redirects on to another HTTPS host doesn't hand that host its signature:
// net/http would send it as the Referer of the second redirect.
func TestLoadImageRedirectedBlobReferer(t *testing.T) {
	const signature = "placeholder-signature"
	img := ociImage(t, ggcrv1.Platform{OS: "linux", Architecture: "amd64"})
	layers, err := img.Layers()
	if err != nil {
		t.Fatal(err)
	}
	layer, err := layers[0].Digest()
	if err != nil {
		t.Fatal(err)
	}
	rc, err := layers[0].Compressed()
	if err != nil {
		t.Fatal(err)
	}
	blob, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatal(err)
	}

	// final serves the layer at an unsigned URL on its own host, and
	// records every header value it receives.
	var mu sync.Mutex
	var finalHeaders []string
	final := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		for k, vs := range r.Header {
			for _, v := range vs {
				finalHeaders = append(finalHeaders, k+": "+v)
			}
		}
		mu.Unlock()
		_, _ = w.Write(blob)
	}))
	t.Cleanup(final.Close)
	// signed is the presigned URL, on another host, that redirects there.
	signed := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, final.URL+"/"+layer.Hex, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(signed.Close)
	if signed.Listener.Addr().String() == final.Listener.Addr().String() {
		t.Fatal("the two hosts share an address")
	}

	reg := registry.New()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/blobs/"+layer.String()) {
			http.Redirect(w, r, signed.URL+"/bucket/"+layer.Hex+"?X-Amz-Credential=placeholder&X-Amz-Signature="+signature, http.StatusTemporaryRedirect)
			return
		}
		reg.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	repo, err := name.NewRepository(strings.TrimPrefix(srv.URL, "http://") + "/imagetest/gpu-image")
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(repo.Tag("latest"), img); err != nil {
		t.Fatal(err)
	}

	orig := registryTransport
	t.Cleanup(func() { registryTransport = orig })
	registryTransport = &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}} //nolint:gosec // the test's own servers

	d := &fakeDaemon{arch: "amd64", store: classicStore}
	if err := loadImage(t.Context(), fakeDaemonClient(t, d), repo.Tag("latest"), Registry{}); err != nil {
		t.Fatalf("loadImage() = %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(finalHeaders) == 0 {
		t.Fatal("the final host was never read")
	}
	for _, h := range finalHeaders {
		if strings.Contains(h, signature) || strings.Contains(h, "placeholder") {
			t.Errorf("the final host received %q, want no presigned query in its headers", h)
		}
	}
}

// TestLoadImageSignedBlobURL loads an image whose registry redirects a
// layer read to a presigned URL that serves the layer's bytes with HTTP
// 200 itself, as an ordinary signed pull does. registryGuard withholds
// the bodies of failed redirected requests with a query; this checks it
// passes a successful one on, so the image loads into each store.
func TestLoadImageSignedBlobURL(t *testing.T) {
	img := ociImage(t, ggcrv1.Platform{OS: "linux", Architecture: "amd64"})
	layers, err := img.Layers()
	if err != nil {
		t.Fatal(err)
	}
	layer, err := layers[0].Digest()
	if err != nil {
		t.Fatal(err)
	}
	rc, err := layers[0].Compressed()
	if err != nil {
		t.Fatal(err)
	}
	blob, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatal(err)
	}

	for _, store := range stores {
		t.Run(string(store), func(t *testing.T) {
			// signed serves the layer at its presigned URL, with HTTP 200,
			// and counts the reads that carried the signature.
			var signedReads atomic.Int32
			signed := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("X-Amz-Signature") == "" {
					http.Error(w, "unsigned", http.StatusForbidden)
					return
				}
				signedReads.Add(1)
				w.Header().Set("Content-Type", "application/octet-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(blob)
			}))
			t.Cleanup(signed.Close)

			reg := registry.New()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/blobs/"+layer.String()) {
					http.Redirect(w, r, signed.URL+"/bucket/"+layer.Hex+"?X-Amz-Credential=placeholder&X-Amz-Signature=placeholder-signature", http.StatusTemporaryRedirect)
					return
				}
				reg.ServeHTTP(w, r)
			}))
			t.Cleanup(srv.Close)
			repo, err := name.NewRepository(strings.TrimPrefix(srv.URL, "http://") + "/imagetest/signed-image")
			if err != nil {
				t.Fatal(err)
			}
			if err := remote.Write(repo.Tag("latest"), img); err != nil {
				t.Fatal(err)
			}

			orig := registryTransport
			t.Cleanup(func() { registryTransport = orig })
			registryTransport = &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}} //nolint:gosec // the test's own servers

			d := &fakeDaemon{arch: "amd64", store: store}
			ref := repo.Tag("latest")
			if err := loadImage(t.Context(), fakeDaemonClient(t, d), ref, Registry{}); err != nil {
				t.Fatalf("loadImage() = %v", err)
			}
			if n := signedReads.Load(); n == 0 {
				t.Fatal("the presigned URL was never read: the layer did not come from the redirect")
			}
			if d.loadRequests != 1 {
				t.Errorf("load requests = %d, want 1", d.loadRequests)
			}
			if _, ok := d.lookup(LoadedName(ref).String()); !ok {
				t.Errorf("the daemon has no image %s", LoadedName(ref))
			}
		})
	}
}

// TestRegistryGuardKeepsDirectErrorBody checks that registryGuard passes on
// the error body of a registry read that no redirect sent, since that body
// is the registry's own diagnostic, and that a token exchange's error keeps
// only its codes: a token service's message can repeat the credential.
func TestRegistryGuardKeepsDirectErrorBody(t *testing.T) {
	const body = `{"errors":[{"code":"DENIED","message":"requested access to the resource is denied placeholder"}]}`
	g := registryGuard{inner: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
	for _, tc := range []struct{ name, target, want string }{
		{"registry read", "https://registry.example.com/v2/a/manifests/latest", body},
		{"token request", "https://registry.example.com/token?scope=repository:a:pull&service=registry", `{"errors":[{"code":"DENIED","message":"(message withheld)"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := g.RoundTrip(httptest.NewRequest(http.MethodGet, tc.target, nil))
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.want {
				t.Errorf("body = %q, want %q", got, tc.want)
			}
			if resp.StatusCode != http.StatusForbidden {
				t.Errorf("status = %d, want 403", resp.StatusCode)
			}
		})
	}
}

// closeTracker is a request body that records whether it was closed.
type closeTracker struct {
	io.Reader
	closed bool
}

func (c *closeTracker) Close() error { c.closed = true; return nil }

// roundTripperFunc is an http.RoundTripper made from a function.
type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestRegistryGuardClosesRefusedBody checks that registryGuard closes the
// body of a request it refuses, as an http.RoundTripper must, and never
// passes that request on. A token request is a POST with the credentials in
// its body.
func TestRegistryGuardClosesRefusedBody(t *testing.T) {
	// redirected returns a request that is the nth redirect of a chain.
	redirected := func(n int) *http.Request {
		var prev *http.Request
		for range n {
			r := httptest.NewRequest(http.MethodGet, "https://registry.example.com/v2/", nil)
			if prev != nil {
				r.Response = &http.Response{Request: prev}
			}
			prev = r
		}
		r := httptest.NewRequest(http.MethodPost, "https://registry.example.com/token", nil)
		r.Response = &http.Response{Request: prev}
		return r
	}
	for _, tc := range []struct {
		name    string
		req     *http.Request
		wantErr string
	}{
		{name: "plain HTTP", req: httptest.NewRequest(http.MethodPost, "http://10.255.0.1:5000/token", nil), wantErr: "plain HTTP"},
		{name: "at the redirect limit", req: redirected(maxRedirects), wantErr: "redirects"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := &closeTracker{Reader: strings.NewReader("password=secret")}
			tc.req.Body = body
			inner := roundTripperFunc(func(*http.Request) (*http.Response, error) {
				t.Error("the refused request reached the inner transport")
				return nil, errors.New("unexpected")
			})
			resp, err := registryGuard{inner: inner}.RoundTrip(tc.req)
			if resp != nil {
				_ = resp.Body.Close()
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("RoundTrip() = %v, want an error with %q", err, tc.wantErr)
			}
			if !body.closed {
				t.Error("the refused request's body was not closed")
			}
		})
	}
	// The last redirect net/http itself would follow, the 9th, still goes through.
	t.Run("below the redirect limit", func(t *testing.T) {
		passed := false
		inner := roundTripperFunc(func(*http.Request) (*http.Response, error) {
			passed = true
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		})
		resp, err := registryGuard{inner: inner}.RoundTrip(redirected(maxRedirects - 1))
		if err != nil {
			t.Fatalf("RoundTrip() = %v, want the request passed on", err)
		}
		_ = resp.Body.Close()
		if !passed {
			t.Error("the request did not reach the inner transport")
		}
	})
}

// TestWriteArchive checks that the archive's two halves name the same
// image: manifest.json, which the classic store reads, and the OCI layout,
// which the containerd store reads, with the registry's manifest as is.
func TestWriteArchive(t *testing.T) {
	_, arm64 := gpuRegistry(t)
	tag, err := name.NewTag("index.docker.io/library/gpu-image:v1")
	if err != nil {
		t.Fatal(err)
	}
	files := archiveFiles(t, tag, arm64)

	if err := checkLayout(files); err != nil {
		t.Errorf("the archive is not a consistent OCI layout: %v", err)
	}

	// Docker's stores name an image fully qualified, under docker.io.
	const want = "docker.io/library/gpu-image:v1"
	classic, err := importManifestJSON(files, classicStore)
	if err != nil {
		t.Fatalf("reading manifest.json: %v", err)
	}
	if img, ok := classic[want]; !ok || img.ID != wantID(t, classicStore, arm64) {
		t.Errorf("manifest.json gives %v, want %s with the config digest", classic, want)
	}
	layout, err := importLayout(files)
	if err != nil {
		t.Fatalf("reading the layout: %v", err)
	}
	if img, ok := layout[want]; !ok || img.ID != wantID(t, containerdStore, arm64) {
		t.Errorf("index.json gives %v, want %s with the manifest digest", layout, want)
	}
}

// TestLoadImageStalledRegistry stops the load while the archive writer is
// blocked reading a layer from a registry that has stalled: either the
// Docker connection drops, as a dropped tunnel does, or the daemon answers
// with an error without reading on. Either way the load returns promptly,
// with the daemon's error: the registry read is cancelled when the
// connection fails or the request ends, rather than left to hold the
// attempt, and the host lock, until the outer context's deadline. The
// outer context here has none.
func TestLoadImageStalledRegistry(t *testing.T) {
	for _, tc := range []struct {
		name   string
		daemon func(stalled <-chan struct{}) *fakeDaemon
		// unwatched uses a client whose connections are not watched,
		// so only the end of the request can cancel the read.
		unwatched bool
	}{
		{"tunnel drops", func(stalled <-chan struct{}) *fakeDaemon {
			return &fakeDaemon{arch: "arm64", dropConnOn: stalled}
		}, false},
		{"daemon answers early", func(stalled <-chan struct{}) *fakeDaemon {
			return &fakeDaemon{arch: "arm64", failEarlyOn: stalled, failLoad: "no space left on device"}
		}, false},
		{"daemon answers early, unwatched client", func(stalled <-chan struct{}) *fakeDaemon {
			return &fakeDaemon{arch: "arm64", failEarlyOn: stalled, failLoad: "no space left on device"}
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref, stalled := stallingRegistry(t)
			d := tc.daemon(stalled)
			cli := fakeDaemonClient(t, d)
			if tc.unwatched {
				var err error
				if cli, err = client.New(client.WithHost(cli.DaemonHost())); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = cli.Close() })
			}

			// No deadline: only the cancel stops the blocked read.
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- loadImage(ctx, cli, ref, Registry{}) }()

			select {
			case <-stalled:
			case <-time.After(30 * time.Second):
				t.Fatal("the archive writer never reached the stalled layer")
			}
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("loadImage() = nil, want the daemon's error")
				}
				t.Logf("loadImage() = %v", err)
			case <-time.After(10 * time.Second):
				cancel()
				t.Logf("loadImage() after the test's cancel = %v", <-done)
				t.Fatal("loadImage() still blocked 10s after the daemon stopped reading: the stalled registry read was not cancelled")
			}
		})
	}
}

// stallingRegistry pushes an arm64 image to an in-process registry that
// serves half of its first layer, then sends nothing more until the
// request is cancelled. It returns the image's by-digest reference and a
// channel closed once a read has stalled.
func stallingRegistry(t *testing.T) (name.Digest, <-chan struct{}) {
	t.Helper()
	img := ociImage(t, linuxARM64)
	layers, err := img.Layers()
	if err != nil {
		t.Fatal(err)
	}
	stalledLayer, err := layers[0].Digest()
	if err != nil {
		t.Fatal(err)
	}
	size, err := layers[0].Size()
	if err != nil {
		t.Fatal(err)
	}

	reg := registry.New()
	stalled := make(chan struct{})
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/blobs/"+stalledLayer.String()) {
			reg.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(size))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(make([]byte, size/2))
		_ = http.NewResponseController(w).Flush()
		once.Do(func() { close(stalled) })
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)

	repo, err := name.NewRepository(strings.TrimPrefix(srv.URL, "http://") + "/imagetest/gpu-image")
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(repo.Tag("latest"), img); err != nil {
		t.Fatal(err)
	}
	d, err := img.Digest()
	if err != nil {
		t.Fatal(err)
	}
	return repo.Digest(d.String()), stalled
}

// TestStreamLoadCountsBytes checks that the bytes streamLoad reports are
// the bytes the daemon read.
func TestStreamLoadCountsBytes(t *testing.T) {
	_, arm64 := gpuRegistry(t)
	d := &fakeDaemon{arch: "arm64"}
	cli := fakeDaemonClient(t, d)

	tag, err := name.NewTag("example.com/repo:latest")
	if err != nil {
		t.Fatal(err)
	}
	sent, err := streamLoad(t.Context(), cli, tag, arm64, func() {})
	if err != nil {
		t.Fatalf("streamLoad() = %v", err)
	}
	if sent == 0 || sent != d.loadBytes {
		t.Errorf("streamLoad() sent %d bytes, daemon read %d", sent, d.loadBytes)
	}
}

// TestPullImageLoads checks that pullImage loads over the tunnel when
// LoadImagesOverSSH is set, rather than asking the daemon to pull.
func TestPullImageLoads(t *testing.T) {
	ref, _ := gpuRegistry(t)
	d := &fakeDaemon{arch: "arm64"}
	cli := fakeDaemonClient(t, d)

	h := &Host{LoadImagesOverSSH: true}
	if err := h.pullImage(t.Context(), cli, ref); err != nil {
		t.Fatalf("pullImage() = %v", err)
	}
	if d.loads != 1 {
		t.Errorf("loads = %d, want 1", d.loads)
	}
	if _, ok := d.lookup(LoadedName(ref).String()); !ok {
		t.Errorf("daemon has no image named %s after pullImage", LoadedName(ref))
	}
}

// imageStoreEnv names the image store TestLoadImageDocker's daemon must
// run, classic or containerd. When it is set, a missing daemon fails the
// test instead of skipping it, so a CI job can't pass without running it.
const imageStoreEnv = "IMAGETEST_DOCKER_IMAGE_STORE"

// daemonImageStore returns the image store a daemon runs: containerd when
// containerd's snapshotter backs its images, classic otherwise.
func daemonImageStore(info system.Info) imageStore {
	for _, kv := range info.DriverStatus {
		if kv[0] == "driver-type" && kv[1] == "io.containerd.snapshotter.v1" {
			return containerdStore
		}
	}
	return classicStore
}

// TestLoadImageDocker loads an image into a real Docker daemon, with
// whichever image store it runs (IMAGETEST_DOCKER_IMAGE_STORE pins one),
// twice: the first load sends the archive, and the second finds the image
// already on the host and sends nothing. It then makes the lookups a GPU
// test makes through the Docker socket: an inspect and a container create
// from the IMAGES reference. The daemon never reaches the registry, which
// is in this process. Skips when no daemon is reachable, unless
// IMAGETEST_DOCKER_IMAGE_STORE is set.
func TestLoadImageDocker(t *testing.T) {
	wantStore := imageStore(os.Getenv(imageStoreEnv))
	switch wantStore {
	case "", classicStore, containerdStore:
	default:
		t.Fatalf("%s=%q, want %q or %q", imageStoreEnv, wantStore, classicStore, containerdStore)
	}
	skip := t.Skipf
	if wantStore != "" {
		skip = t.Fatalf
	}

	// Count the archives sent: every POST to /images/load.
	var uploads atomic.Int32
	cli, err := client.New(client.FromEnv, client.WithHTTPRequestHook(func(r *http.Request) error {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/images/load") {
			uploads.Add(1)
		}
		return nil
	}))
	if err != nil {
		skip("no docker client: %v", err)
	}
	// Registered first, so it runs after the removals below.
	t.Cleanup(func() { _ = cli.Close() })

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	if _, err := cli.Ping(ctx, client.PingOptions{}); err != nil {
		skip("docker daemon not reachable: %v", err)
	}
	platform, err := daemonPlatform(ctx, cli)
	if err != nil {
		skip("daemon platform: %v", err)
	}
	info, err := cli.Info(ctx, client.InfoOptions{})
	if err != nil {
		t.Fatal(err)
	}
	store := daemonImageStore(info.Info)
	t.Logf("daemon %s, %s image store, storage driver %s, driver status %v", platforms.FormatAll(platform), store, info.Info.Driver, info.Info.DriverStatus)
	if wantStore != "" && store != wantStore {
		t.Fatalf("the daemon runs the %s image store, want %s (%s)", store, wantStore, imageStoreEnv)
	}

	// A higher variant first, then the daemon's baseline, then another
	// architecture.
	own := ggcrv1.Platform{OS: platform.OS, Architecture: platform.Architecture}
	higher := own
	higher.Variant = "v9"
	if own.Architecture == "amd64" {
		higher.Variant = "v4"
	}
	other := linuxARM64
	if own.Architecture == "arm64" {
		other = linuxAMD64
	}
	ref, _ := testRegistry(t, higher, own, other)
	tag := LoadedName(ref)
	dockerCleanup(t, "image "+tag.String(), func(ctx context.Context) error {
		_, err := cli.ImageRemove(ctx, tag.String(), client.ImageRemoveOptions{Force: true})
		return err
	})

	if err := loadImage(ctx, cli, ref, Registry{}); err != nil {
		t.Fatalf("loadImage() = %v", err)
	}
	if n := uploads.Load(); n != 1 {
		t.Fatalf("the first loadImage sent %d archives, want 1", n)
	}
	// The second load is the warm-cache path a second run on the host
	// takes: the daemon reports the image under its loaded name with the
	// ID this store gives it, so no archive is sent.
	if err := loadImage(ctx, cli, ref, Registry{}); err != nil {
		t.Fatalf("second loadImage() = %v", err)
	}
	if n := uploads.Load(); n != 1 {
		t.Errorf("after a second loadImage, %d archives were sent, want 1: the %s store's image was not recognized as already on the host", n, store)
	}

	// The GPU canary inspects, then runs, the IMAGES reference.
	res, err := cli.ImageInspect(ctx, tag.String())
	if err != nil {
		t.Fatalf("inspecting the IMAGES reference %s: %v", tag, err)
	}
	if res.Architecture != own.Architecture || res.Variant != "" {
		t.Errorf("the IMAGES reference is %s/%s/%s, want the baseline %s image", res.Os, res.Architecture, res.Variant, own.Architecture)
	}
	created, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config: &container.Config{Image: tag.String(), Cmd: []string{"true"}},
	})
	if err != nil {
		t.Fatalf("creating a container from the IMAGES reference %s: %v", tag, err)
	}
	dockerCleanup(t, "container "+created.ID, func(ctx context.Context) error {
		_, err := cli.ContainerRemove(ctx, created.ID, client.ContainerRemoveOptions{Force: true})
		return err
	})

	if _, err := cli.ImageInspect(ctx, ref.String()); !cerrdefs.IsNotFound(err) {
		t.Errorf("inspecting the registry reference %s = %v, want not found on a daemon that never pulled it", ref, err)
	}

	// An image whose registry sends its manifest's Content-Type with a
	// parameter, or as generic JSON, loads, and a container is created
	// from it: the containerd store matches the archive's media type whole
	// when it walks the image.
	for _, contentType := range []types.MediaType{paramContentType, "application/json"} {
		paramRef := pushContentTypeImage(t, own, contentType, nil)
		paramTag := LoadedName(paramRef)
		dockerCleanup(t, "image "+paramTag.String(), func(ctx context.Context) error {
			_, err := cli.ImageRemove(ctx, paramTag.String(), client.ImageRemoveOptions{Force: true})
			return err
		})
		if err := loadImage(ctx, cli, paramRef, Registry{}); err != nil {
			t.Fatalf("loadImage() of an image served as %q = %v", contentType, err)
		}
		paramCreated, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{
			Config: &container.Config{Image: paramTag.String(), Cmd: []string{"true"}},
		})
		if err != nil {
			t.Fatalf("creating a container from %s, served as %q: %v", paramTag, contentType, err)
		}
		dockerCleanup(t, "container "+paramCreated.ID, func(ctx context.Context) error {
			_, err := cli.ContainerRemove(ctx, paramCreated.ID, client.ContainerRemoveOptions{Force: true})
			return err
		})
	}
}

// cleanupTimeout bounds each removal dockerCleanup registers.
const cleanupTimeout = 30 * time.Second

// dockerCleanup removes a Docker resource at the end of the test (see
// runCleanup), and reports a failure.
func dockerCleanup(t *testing.T, what string, remove func(context.Context) error) {
	t.Helper()
	t.Cleanup(func() {
		if err := runCleanup(cleanupTimeout, remove); err != nil {
			t.Errorf("removing %s: %v", what, err)
		}
	})
}

// runCleanup runs remove with a context of its own, bounded by timeout:
// the test's context is cancelled before cleanups run, and the Docker
// client has no request timeout, so a daemon that stopped answering would
// otherwise hold the test indefinitely. A resource already gone is not a
// failure.
func runCleanup(timeout time.Duration, remove func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := remove(ctx); err != nil && !cerrdefs.IsNotFound(err) {
		return err
	}
	return nil
}

// TestRunCleanup checks runCleanup against a daemon that never answers,
// one that has already removed the resource, and one that fails.
func TestRunCleanup(t *testing.T) {
	// Closed when the test ends, so a handler that never answers lets the
	// server close even if runCleanup is not bounded.
	stop := make(chan struct{})
	stopOnce := sync.OnceFunc(func() { close(stop) })
	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
		wantErr bool
	}{
		{"daemon stops answering", func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-stop:
			}
		}, true},
		{"already removed", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			_, _ = fmt.Fprint(w, `{"message":"No such image"}`)
		}, false},
		{"removal fails", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusConflict)
			_, _ = fmt.Fprint(w, `{"message":"image is in use"}`)
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(tc.handler)
			t.Cleanup(srv.Close)
			t.Cleanup(stopOnce)
			cli, err := client.New(client.WithHost("tcp://" + srv.Listener.Addr().String()))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = cli.Close() })

			done := make(chan error, 1)
			go func() {
				done <- runCleanup(500*time.Millisecond, func(ctx context.Context) error {
					_, err := cli.ImageRemove(ctx, "example.com/repo:tag", client.ImageRemoveOptions{Force: true})
					return err
				})
			}()
			select {
			case err := <-done:
				if (err != nil) != tc.wantErr {
					t.Errorf("runCleanup() = %v, want an error: %t", err, tc.wantErr)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("runCleanup() still running 10s in, past its 500ms bound")
			}
		})
	}
}

// TestRedactURLQueries checks that a load's error keeps each URL's scheme,
// host and path but not its query, and still unwraps to its cause.
func TestRedactURLQueries(t *testing.T) {
	if redactURLQueries(nil) != nil {
		t.Error("redactURLQueries(nil) != nil")
	}
	plain := errors.New("no URL here")
	if got := redactURLQueries(plain); got != plain {
		t.Errorf("redactURLQueries(%v) = %v, want the same error", plain, got)
	}
	cause := &url.Error{Op: "Get", URL: "https://blobs.example.com/b/sha256:abc?X-Amz-Signature=placeholder&X-Amz-Credential=placeholder", Err: context.DeadlineExceeded}
	err := redactURLQueries(fmt.Errorf("reading layer: %w", cause))
	const want = `reading layer: Get "https://blobs.example.com/b/sha256:abc?REDACTED": context deadline exceeded`
	if err.Error() != want {
		t.Errorf("redactURLQueries() = %q, want %q", err, want)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Error("the redacted error does not unwrap to its cause")
	}
	// A *url.Error whose opaque or hostless URL holds a space before its
	// query, wrapped, as net/http quotes it.
	for _, u := range []string{"https:token path?X-Amz-Signature=placeholder", "https:/token path?X-Amz-Signature=placeholder"} {
		cause := fmt.Errorf("fetching token: %w", &url.Error{Op: "Post", URL: u, Err: errors.New("refusing a registry request whose URL has no host")})
		got := redactURLQueries(cause)
		if strings.Contains(got.Error(), "placeholder") {
			t.Errorf("redactURLQueries(%q) = %q, still carries the query", cause, got)
		}
		if !strings.Contains(got.Error(), "?REDACTED") {
			t.Errorf("redactURLQueries(%q) = %q, want the query marked redacted", cause, got)
		}
		if _, ok := errors.AsType[*url.Error](got); !ok {
			t.Errorf("redactURLQueries(%q) does not unwrap to its *url.Error", cause)
		}
	}
	// A Location net/http failed to parse, quoted in its error: a
	// network-path reference, and a scheme in upper case.
	for msg, want := range map[string]string{
		`failed to parse Location header "//blobs.example.com/a%zz?X-Amz-Signature=placeholder": invalid URL escape "%zz"`: `failed to parse Location header "//blobs.example.com/a%zz?REDACTED": invalid URL escape "%zz"`,
		`Get "HTTPS://blobs.example.com/b?X-Amz-Signature=placeholder": EOF`:                                               `Get "HTTPS://blobs.example.com/b?REDACTED": EOF`,
		`Post "https:token?X-Amz-Signature=placeholder": refusing`:                                                         `Post "https:token?REDACTED": refusing`,
		// go-containerregistry quotes the URL it resolved from a Location,
		// whose query can hold a space or an escaped quote: cut to the
		// closing quote.
		`refusing token-server redirect to "https://127.0.0.1/token?note=hello world&X-Amz-Signature=placeholder": private`: `refusing token-server redirect to "https://127.0.0.1/token?REDACTED": private`,
		`Get "//192.168.1.2/token?hint=a \"b\" c&X-Amz-Signature=placeholder": refused`:                                     `Get "//192.168.1.2/token?REDACTED": refused`,
	} {
		if got := redactURLQueries(errors.New(msg)).Error(); got != want {
			t.Errorf("redactURLQueries(%q) = %q, want %q", msg, got, want)
		}
	}
}

// TestSameOrigin checks the origin a body may follow a redirect within:
// the host and effective port as the transport dials them (IDNA's lookup
// form, a canonical IP), and the Host header exactly as net/http sends it
// (raw Punycode, the URL's own spelling and port), compared apart.
func TestSameOrigin(t *testing.T) {
	for _, tc := range []struct {
		a, b            string
		dial, authority bool
	}{
		{"https://registry.example/token", "https://registry.example/token/", true, true},
		// The Host header is compared as sent: letter case, an explicit
		// default port and an IP literal's spelling all count.
		{"https://registry.example/token", "https://REGISTRY.example/token", true, false},
		{"https://registry.example/token", "https://registry.example:443/token/", true, false},
		{"https://registry.example:443/token", "https://registry.example:443/oauth", true, true},
		{"http://127.0.0.1/token", "http://127.0.0.1:80/token", true, false},
		{"https://registry.example/token", "https://registry.example:8443/token", false, false},
		{"https://[2001:db8::1]/token", "https://[2001:db8::1]/oauth/token", true, true},
		{"https://[2001:db8::1]/token", "https://[2001:db8:0::1]/oauth", true, false},
		{"https://[2001:db8::1]/token", "https://[2001:db8:0::1]:443/token", true, false},
		{"https://[2001:db8::1]/token", "https://[2001:db8::2]/token", false, false},
		// An IPv4-mapped IPv6 address is another HTTP authority.
		{"https://192.0.2.1/token", "https://[::ffff:192.0.2.1]/token", false, false},
		{"https://registry.example/token", "http://registry.example/token", false, false},
		// strings.EqualFold matches the medial and final sigma; DNS
		// lookups don't.
		{"https://token\u03c3.example/token", "https://token\u03c2.example/token", false, false},
		// A fullwidth letter looks up as its ASCII one, but net/http sends
		// it as raw Punycode in the Host header: another authority.
		{"https://token.example/token", "https://t\uff4fken.example/token", true, false},
		// The same fullwidth host on both hops is the same on both counts.
		{"https://t\uff4fken.example/token", "https://t\uff4fken.example/oauth", true, true},
		{"https://tokens.example/token", "https://other.example/token", false, false},
		// A host with no IDNA lookup form is never the same dial target.
		{"https://a\u200d.example/token", "https://a\u200d.example/token", false, true},
	} {
		a, err := url.Parse(tc.a)
		if err != nil {
			t.Fatal(err)
		}
		b, err := url.Parse(tc.b)
		if err != nil {
			t.Fatal(err)
		}
		if got := sameOrigin(a, b); got != tc.dial {
			t.Errorf("sameOrigin(%q, %q) = %t, want %t", tc.a, tc.b, got, tc.dial)
		}
		if got := sameAuthority(a, b); got != tc.authority {
			t.Errorf("sameAuthority(%q, %q) = %t, want %t", tc.a, tc.b, got, tc.authority)
		}
	}
}

// TestRegistryGuardFollowedTokenRedirectBody checks that a token exchange's
// followed redirect keeps its status and Location, and has its body
// replaced unread: one over the token response cap still redirects.
func TestRegistryGuardFollowedTokenRedirectBody(t *testing.T) {
	// A body that records whether the guard read or closed it: a guard
	// that drained it would stall on a slow token server's.
	body := &recordingBody{}
	g := registryGuard{inner: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		h := http.Header{}
		h.Set("Location", "/token/")
		return &http.Response{StatusCode: http.StatusTemporaryRedirect, Header: h, Body: body, Request: r}, nil
	})}
	req := httptest.NewRequest(http.MethodPost, "https://registry.example.com/token", strings.NewReader("grant_type=refresh_token&refresh_token=placeholder"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := g.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip() = %v", err)
	}
	if resp.StatusCode != http.StatusTemporaryRedirect || resp.Header.Get("Location") != "/token/" {
		t.Errorf("status, Location = %d, %q, want 307, /token/", resp.StatusCode, resp.Header.Get("Location"))
	}
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != withheldTokenBody {
		t.Errorf("body = %.40q, want the withheld message", got)
	}
	if body.reads.Load() != 0 || !body.closed.Load() {
		t.Errorf("redirect body reads, closed = %d, %t; want it closed unread", body.reads.Load(), body.closed.Load())
	}
}

// recordingBody is a response body that counts its reads, any one of
// which a stalled token server's body would block, and records its close.
type recordingBody struct {
	reads  atomic.Int32
	closed atomic.Bool
}

func (b *recordingBody) Read([]byte) (int, error) {
	b.reads.Add(1)
	return 0, io.EOF
}

func (b *recordingBody) Close() error {
	b.closed.Store(true)
	return nil
}

// cancelOnWarn is a slog handler that cancels a context at the first
// warning it handles, after passing it on.
type cancelOnWarn struct {
	slog.Handler
	cancel context.CancelFunc
}

func (h cancelOnWarn) Handle(ctx context.Context, r slog.Record) error {
	err := h.Handler.Handle(ctx, r)
	if r.Level >= slog.LevelWarn {
		h.cancel()
	}
	return err
}

// TestLoadImageInlineConfigManifestSize serves an image whose manifest
// embeds its config in the config descriptor's data member, past the
// manifest limit, and checks that the load refuses the manifest before
// go-containerregistry decodes it, and sends Docker nothing.
func TestLoadImageInlineConfigManifestSize(t *testing.T) {
	orig := maxManifestBytes
	maxManifestBytes = 4 << 10
	t.Cleanup(func() { maxManifestBytes = orig })
	repo, serve := rawManifestRepo(t)
	config, layers := imageBlobs(t, linuxAMD64, "sha256", "sha256", "sha256")
	inline := func(b []byte) []byte {
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		cfg, ok := m["config"].(map[string]any)
		if !ok {
			t.Fatalf("manifest config = %v, want an object", m["config"])
		}
		cfg["data"] = base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("x"), 8<<10))
		out, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	desc := pushRawImageEdited(t, repo, serve, inline, config, layers...)
	d := &fakeDaemon{arch: "amd64", store: classicStore}
	err := loadImage(t.Context(), fakeDaemonClient(t, d), repo.Digest(desc.Digest.String()), Registry{})
	if err == nil || !strings.Contains(err.Error(), "refusing the manifest") || !strings.Contains(err.Error(), "over the 4096") {
		t.Fatalf("loadImage() = %v, want the manifest refused at its 4096-byte limit", err)
	}
	if d.loadRequests != 0 {
		t.Errorf("load requests = %d, want 0", d.loadRequests)
	}
}

// TestRegistryGuardCapsStreamedManifest checks that a manifest read whose
// response gives no Content-Length fails once its body passes the limit,
// and that one within it reads whole.
func TestRegistryGuardCapsStreamedManifest(t *testing.T) {
	orig := maxManifestBytes
	maxManifestBytes = 1 << 10
	t.Cleanup(func() { maxManifestBytes = orig })
	for _, tc := range []struct {
		size    int
		wantErr bool
	}{{size: 1 << 10}, {size: 1<<10 + 1, wantErr: true}, {size: 64 << 10, wantErr: true}} {
		inner := roundTripperFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK, ContentLength: -1, Header: http.Header{},
				Body: io.NopCloser(bytes.NewReader(bytes.Repeat([]byte("x"), tc.size))),
			}, nil
		})
		req := httptest.NewRequest(http.MethodGet, "https://registry.example/v2/imagetest/image/manifests/latest", nil)
		resp, err := registryGuard{inner: inner}.RoundTrip(req)
		if err != nil {
			t.Fatalf("size %d: RoundTrip() = %v", tc.size, err)
		}
		b, err := io.ReadAll(resp.Body)
		if tc.wantErr != (err != nil) {
			t.Errorf("size %d: reading the body = %d bytes, %v; want an error: %t", tc.size, len(b), err, tc.wantErr)
		}
		if err != nil && !strings.Contains(err.Error(), "over the 1024 bytes") {
			t.Errorf("size %d: reading the body = %v, want the limit named", tc.size, err)
		}
	}
}

// TestPullImageBearerRedirectAuthority has a registry answer an
// authorized manifest read with a redirect to its own host under another
// authority (https://registry.example:443), to which go-containerregistry
// would send the registry's bearer token, and checks that pullImage
// refuses the redirect before anything reaches that authority: with a
// credentialed exchange, and with an empty keychain whose exchange carries
// its credential in a signed realm's query instead.
func TestPullImageBearerRedirectAuthority(t *testing.T) {
	const regHost = "registry.example"
	for _, tc := range []struct {
		name  string
		realm string
		reg   Registry
	}{
		{name: "credentialed exchange", realm: "https://" + regHost + "/token", reg: Registry{Keychain: registryKeychain{registry: regHost, auth: &authn.Basic{Username: "user", Password: "secret"}}}},
		{name: "signed realm, empty keychain", realm: "https://" + regHost + "/token?signature=placeholder-signature"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var redirected atomic.Int32
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Host != regHost:
					redirected.Add(1)
					w.WriteHeader(http.StatusNotFound)
				case r.URL.Path == "/token":
					if strings.Contains(tc.realm, "signature=") && r.URL.Query().Get("signature") != "placeholder-signature" {
						w.WriteHeader(http.StatusUnauthorized)
						return
					}
					_, _ = io.WriteString(w, `{"token":"placeholder-registry-token"}`)
				case r.Header.Get("Authorization") != "Bearer placeholder-registry-token":
					w.Header().Set("WWW-Authenticate", `Bearer realm="`+tc.realm+`",service="imagetest"`)
					w.WriteHeader(http.StatusUnauthorized)
				default:
					http.Redirect(w, r, "https://"+regHost+":443"+r.URL.Path, http.StatusTemporaryRedirect)
				}
			}))
			t.Cleanup(srv.Close)
			orig := registryTransport
			t.Cleanup(func() { registryTransport = orig })
			registryTransport = &http.Transport{
				DialContext: func(context.Context, string, string) (net.Conn, error) {
					return nil, errors.New("this registry serves no plain HTTP")
				},
				DialTLSContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
					d := tls.Dialer{Config: &tls.Config{InsecureSkipVerify: true}} //nolint:gosec // the test's own server
					return d.DialContext(ctx, network, srv.Listener.Addr().String())
				},
			}
			ref, err := name.ParseReference(regHost + "/imagetest/image:latest")
			if err != nil {
				t.Fatal(err)
			}
			d := &fakeDaemon{arch: "amd64", store: classicStore}
			var logs bytes.Buffer
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx = clog.WithLogger(ctx, clog.New(cancelOnWarn{Handler: slog.NewTextHandler(&logs, nil), cancel: cancel}))
			h := &Host{LoadImagesOverSSH: true, Registry: tc.reg}
			err = h.pullImage(ctx, fakeDaemonClient(t, d), ref)
			if err == nil || !strings.Contains(err.Error(), "Authorization header to another authority") {
				t.Fatalf("pullImage() = %v, want the redirect refused", err)
			}
			if n := redirected.Load(); n != 0 {
				t.Errorf("registry.example:443 received %d requests, want none", n)
			}
			if strings.Contains(err.Error(), "placeholder") || strings.Contains(logs.String(), "placeholder") {
				t.Errorf("the pull's error or log carries the token: %v\n%s", err, logs.String())
			}
			if d.loadRequests != 0 {
				t.Errorf("load requests = %d, want 0", d.loadRequests)
			}
		})
	}
}

// TestPullImagePingRedirect has a credentialed registry redirect its /v2/
// discovery to another authority whose challenge names its own token
// service, and checks that the pull is refused before that authority, or
// its token service, receives anything, so the registry's credential
// never reaches them, and no token is granted to that authority: with an
// empty keychain and the registry's own signed realm too.
func TestPullImagePingRedirect(t *testing.T) {
	const regHost, otherHost = "registry.example", "other.example"
	credentialed := Registry{Keychain: registryKeychain{registry: regHost, auth: &authn.Basic{Username: "user", Password: "secret"}}}
	for _, tc := range []struct {
		name, target, realm string
		reg                 Registry
	}{
		{name: "another host", target: "https://" + otherHost + "/v2/", realm: "https://" + otherHost + "/token", reg: credentialed},
		{name: "explicit port", target: "https://" + regHost + ":443/v2/", realm: "https://" + otherHost + "/token", reg: credentialed},
		{name: "explicit port, signed realm, empty keychain", target: "https://" + regHost + ":443/v2/", realm: "https://" + regHost + "/token?signature=placeholder-signature"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var redirected, exchanged atomic.Int32
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/token":
					exchanged.Add(1)
					_, _ = io.WriteString(w, `{"token":"placeholder-other-token"}`)
				case r.Host != regHost:
					redirected.Add(1)
					w.Header().Set("WWW-Authenticate", `Bearer realm="`+tc.realm+`",service="imagetest",scope="repository:imagetest/image:pull"`)
					w.WriteHeader(http.StatusUnauthorized)
				case r.URL.Path == "/v2/":
					http.Redirect(w, r, tc.target, http.StatusFound)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(srv.Close)
			orig := registryTransport
			t.Cleanup(func() { registryTransport = orig })
			registryTransport = &http.Transport{
				DialContext: func(context.Context, string, string) (net.Conn, error) {
					return nil, errors.New("this registry serves no plain HTTP")
				},
				DialTLSContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
					d := tls.Dialer{Config: &tls.Config{InsecureSkipVerify: true}} //nolint:gosec // the test's own server
					return d.DialContext(ctx, network, srv.Listener.Addr().String())
				},
			}
			ref, err := name.ParseReference(regHost + "/imagetest/image:latest")
			if err != nil {
				t.Fatal(err)
			}
			d := &fakeDaemon{arch: "amd64", store: classicStore}
			var logs bytes.Buffer
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx = clog.WithLogger(ctx, clog.New(cancelOnWarn{Handler: slog.NewTextHandler(&logs, nil), cancel: cancel}))
			h := &Host{LoadImagesOverSSH: true, Registry: tc.reg}
			err = h.pullImage(ctx, fakeDaemonClient(t, d), ref)
			if err == nil || !strings.Contains(err.Error(), "discovery is not followed to another authority") {
				t.Fatalf("pullImage() = %v, want the discovery redirect refused", err)
			}
			if n, x := redirected.Load(), exchanged.Load(); n != 0 || x != 0 {
				t.Errorf("the redirect target received %d requests and its token service %d, want none", n, x)
			}
			if d.loadRequests != 0 {
				t.Errorf("load requests = %d, want 0", d.loadRequests)
			}
		})
	}
}

// TestLoadImageNestedIndexLimits serves an image under a chain of
// indexes, each listing the next with no platform, and checks that a load
// follows a chain up to maxIndexDepth, and refuses one deeper, or one past
// the walk's manifest count, before it sends Docker anything.
func TestLoadImageNestedIndexLimits(t *testing.T) {
	for _, tc := range []struct {
		name      string
		indexes   int   // the chain's indexes, the outermost included
		manifests int   // maxIndexManifests for the case; 0 keeps it
		bytes     int64 // maxIndexBytes for the case; 0 keeps it
		wantErr   string
	}{
		{name: "at the depth limit", indexes: maxIndexDepth + 1},
		{name: "past the depth limit", indexes: maxIndexDepth + 2, wantErr: fmt.Sprintf("nests indexes more than %d deep", maxIndexDepth)},
		{name: "past the manifest count", indexes: 3, manifests: 2, wantErr: "read more than 2 manifests"},
		{name: "past the byte count", indexes: 3, bytes: 400, wantErr: "or 400 bytes of them"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.bytes > 0 {
				orig := maxIndexBytes
				maxIndexBytes = tc.bytes
				t.Cleanup(func() { maxIndexBytes = orig })
			}
			if tc.manifests > 0 {
				orig := maxIndexManifests
				maxIndexManifests = tc.manifests
				t.Cleanup(func() { maxIndexManifests = orig })
			}
			repo, serve := rawManifestRepo(t)
			config, layers := imageBlobs(t, linuxAMD64, "sha256", "sha256", "sha256")
			desc := pushRawImageEdited(t, repo, serve, nil, config, layers...)
			for range tc.indexes {
				b, err := json.Marshal(ocispec.Index{SchemaVersion: 2, MediaType: ocispec.MediaTypeImageIndex, Manifests: []ocispec.Descriptor{desc}})
				if err != nil {
					t.Fatal(err)
				}
				desc = serve(types.OCIImageIndex, b)
			}
			var gets atomic.Int32
			orig := registryTransport
			t.Cleanup(func() { registryTransport = orig })
			registryTransport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				if isManifestRequest(r) && r.Method == http.MethodGet {
					gets.Add(1)
				}
				return orig.RoundTrip(r)
			})
			d := &fakeDaemon{arch: "amd64", store: classicStore}
			err := loadImage(t.Context(), fakeDaemonClient(t, d), repo.Digest(desc.Digest.String()), Registry{})
			if tc.manifests > 0 && int(gets.Load()) > tc.manifests {
				t.Errorf("manifest reads = %d, want at most %d", gets.Load(), tc.manifests)
			}
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("loadImage() = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("loadImage() = %v, want an error with %q", err, tc.wantErr)
			}
			if d.loadRequests != 0 {
				t.Errorf("load requests = %d, want 0", d.loadRequests)
			}
		})
	}
}

// TestIsManifestRequest checks that only /v2/<name>/manifests/<reference>
// paths are manifest reads, not the blob paths of a repository with a
// "manifests" component in its name.
func TestIsManifestRequest(t *testing.T) {
	for path, want := range map[string]bool{
		"/v2/imagetest/image/manifests/latest":        true,
		"/v2/acme/manifests/app/manifests/sha256:abc": true,
		"/v2/manifests/manifests/latest":              true,
		"/v2/acme/manifests/app/blobs/sha256:abc":     false,
		"/v2/manifests/blobs/sha256:abc":              false,
		"/v2/imagetest/image/blobs/sha256:abc":        false,
		"/v2/manifests/latest":                        false,
		"/token":                                      false,
	} {
		req := httptest.NewRequest(http.MethodGet, "https://registry.example"+path, nil)
		if got := isManifestRequest(req); got != want {
			t.Errorf("isManifestRequest(%s) = %t, want %t", path, got, want)
		}
	}
}

// TestRegistryGuardTokenBackToRegistry checks that a hop carrying the
// registry's Authorization header is let through when a CDN redirects it
// back to the registry's own origin, and refused at another authority.
func TestRegistryGuardTokenBackToRegistry(t *testing.T) {
	sent := 0
	g := registryGuard{inner: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		sent++
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: http.NoBody, Request: r}, nil
	})}
	hop := func(prev *http.Request, target string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, target, nil)
		r.Host = ""
		r.Response = &http.Response{StatusCode: http.StatusTemporaryRedirect, Request: prev}
		return r
	}
	first := httptest.NewRequest(http.MethodGet, "https://registry.example/v2/imagetest/image/blobs/sha256:abc", nil)
	first.Host = ""
	first.Header.Set("Authorization", "Bearer placeholder")
	cdn := hop(first, "https://cdn.example/blob")
	for target, wantErr := range map[string]bool{
		"https://registry.example/v2/imagetest/image/blobs/sha256:abc?x=1": false,
		"https://registry.example:443/v2/imagetest/image/blobs/sha256:abc": true,
	} {
		back := hop(cdn, target)
		back.Header.Set("Authorization", "Bearer placeholder")
		sent = 0
		_, err := g.RoundTrip(back)
		if (err != nil) != wantErr || (sent == 1) == wantErr {
			t.Errorf("hop back to %s: err = %v, sent = %d; want refused: %t", target, err, sent, wantErr)
		}
	}
}

// TestRemoteGetRedirectedRegistryToken has a registry redirect authorized
// manifest reads to a mirror that answers each with its own bearer
// challenge, mints a fresh token for each exchange, and answers the first
// read that carries one with a 503, and checks that, through one guard and
// more reads than maxCrossHostTokens, the mirror gets the token its own
// anonymous exchange issued each time, go-containerregistry's retry of the
// 503 included, while the registry's token never reaches it.
func TestRemoteGetRedirectedRegistryToken(t *testing.T) {
	const regHost, mirrorHost = "registry.example", "mirror.example"
	const reads = maxCrossHostTokens + 6
	manifest := []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":"sha256:44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a","size":2},"layers":[]}`)
	var leaked, served, minted, unavailable atomic.Int32
	var mirrorTokens sync.Map
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		switch r.Host {
		case regHost:
			switch {
			case r.URL.Path == "/token":
				if u, p, ok := r.BasicAuth(); !ok || u != "user" || p != "secret" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				_, _ = io.WriteString(w, `{"token":"placeholder-registry-token"}`)
			case auth != "Bearer placeholder-registry-token":
				w.Header().Set("WWW-Authenticate", `Bearer realm="https://`+regHost+`/token",service="imagetest"`)
				w.WriteHeader(http.StatusUnauthorized)
			default:
				http.Redirect(w, r, "https://"+mirrorHost+r.URL.Path, http.StatusTemporaryRedirect)
			}
		case mirrorHost:
			if strings.Contains(auth, "placeholder-registry-token") || strings.HasPrefix(auth, "Basic ") {
				leaked.Add(1)
			}
			switch {
			case r.URL.Path == "/token":
				if auth != "" {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				tok := fmt.Sprintf("placeholder-mirror-token-%d", minted.Add(1))
				mirrorTokens.Store("Bearer "+tok, true)
				_, _ = io.WriteString(w, `{"token":"`+tok+`"}`)
			case func() bool { _, ok := mirrorTokens.Load(auth); return !ok }():
				w.Header().Set("WWW-Authenticate", `Bearer realm="https://`+mirrorHost+`/token",service="mirror",scope="repository:imagetest/image:pull"`)
				w.WriteHeader(http.StatusUnauthorized)
			case unavailable.Add(1) == 1:
				w.WriteHeader(http.StatusServiceUnavailable)
			default:
				served.Add(1)
				w.Header().Set("Content-Type", string(types.OCIManifestSchema1))
				w.Header().Set("Docker-Content-Digest", sha256Digest(manifest))
				_, _ = w.Write(manifest)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	orig := registryTransport
	t.Cleanup(func() { registryTransport = orig })
	registryTransport = &http.Transport{
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("this registry serves no plain HTTP")
		},
		DialTLSContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			d := tls.Dialer{Config: &tls.Config{InsecureSkipVerify: true}} //nolint:gosec // the test's own server
			return d.DialContext(ctx, network, srv.Listener.Addr().String())
		},
	}
	ref, err := name.ParseReference(regHost + "/imagetest/image:latest")
	if err != nil {
		t.Fatal(err)
	}
	kc := registryKeychain{registry: regHost, auth: &authn.Basic{Username: "user", Password: "secret"}}
	opts := Registry{Keychain: kc}.options(t.Context())
	for i := range reads {
		desc, err := remote.Get(ref, opts...)
		if err != nil {
			t.Fatalf("remote.Get() #%d = %v", i+1, err)
		}
		if !bytes.Equal(desc.Manifest, manifest) {
			t.Fatalf("remote.Get() #%d read %q, want the mirror's manifest", i+1, desc.Manifest)
		}
	}
	if served.Load() != reads || minted.Load() != reads {
		t.Errorf("mirror served %d reads and minted %d tokens, want %d each", served.Load(), minted.Load(), reads)
	}
	if n := leaked.Load(); n != 0 {
		t.Errorf("the mirror received the registry's credentials %d times, want none", n)
	}
}

// TestRegistryGuardCrossHostRecordSize has many mirrors each answer a
// redirected read with a usable challenge, whose realm names an empty port
// as net/http drops it, and a second, unused one whose realm runs to a
// megabyte, each read redirected there by a Location with a megabyte
// fragment. It checks that every mirror's retry carries its token through,
// and that the guard keeps a fixed-size record per challenge, sharing no
// storage with a realm or a Location.
func TestRegistryGuardCrossHostRecordSize(t *testing.T) {
	const usable = "https://auth.example:/token"
	huge := "https://huge.example/token?pad=" + strings.Repeat("a", 1<<20)
	var minted atomic.Int32
	inner := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/token" {
			body := fmt.Sprintf(`{"token":"mirror-%d"}`, minted.Add(1))
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
		}
		if r.Header.Get("Authorization") == "" {
			h := http.Header{}
			h.Add("WWW-Authenticate", `Bearer realm="`+usable+`",service="mirror",scope="repository:imagetest/image:pull"`)
			h.Add("WWW-Authenticate", `Bearer realm="`+huge+`",service="mirror",scope="repository:imagetest/image:pull"`)
			return &http.Response{StatusCode: http.StatusUnauthorized, Header: h, Body: io.NopCloser(strings.NewReader(`{}`)), Request: r}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{}`)), Request: r}, nil
	})
	c := &crossHostTokens{}
	g := registryGuard{inner: inner, crossHost: c}
	read := func(target, auth string) error {
		first := httptest.NewRequest(http.MethodGet, "https://registry.example/v2/imagetest/image/blobs/sha256:0", nil)
		first.Host = ""
		// http.NewRequest, as net/http's redirect does with a Location,
		// slices the URL's scheme and host out of target.
		r, err := http.NewRequest(http.MethodGet, target, nil)
		if err != nil {
			return err
		}
		r.Host = ""
		r.Response = &http.Response{StatusCode: http.StatusTemporaryRedirect, Request: first}
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		resp, err := g.RoundTrip(r)
		if err == nil {
			_ = resp.Body.Close()
		}
		return err
	}
	var locations []string
	for i := range maxCrossHostTokens + 8 {
		mirror := fmt.Sprintf("https://cdn-%d.example/v2/imagetest/image/blobs/sha256:0#%s", i, strings.Repeat("f", 1<<20))
		locations = append(locations, mirror)
		if err := read(mirror, ""); err != nil {
			t.Fatalf("mirror %d's unauthenticated read: %v", i, err)
		}
		// The exchange go-containerregistry sends: the realm with scope and
		// service set, through http.NewRequest, which drops the empty port.
		u, err := url.Parse(usable)
		if err != nil {
			t.Fatal(err)
		}
		u.RawQuery = url.Values{"scope": {"repository:imagetest/image:pull"}, "service": {"mirror"}}.Encode()
		ex, err := http.NewRequest(http.MethodGet, u.String(), nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := g.RoundTrip(ex)
		if err != nil {
			t.Fatalf("mirror %d's exchange: %v", i, err)
		}
		b, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		tok, _ := bearerToken(b)
		if err := read(mirror, "Bearer "+tok); err != nil {
			t.Fatalf("mirror %d's retry with its token: %v, want it sent", i, err)
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	retained := 0
	for _, list := range [][]crossHostGrant{c.challenges, c.grants} {
		if len(list) > maxCrossHostTokens {
			t.Errorf("%d records kept, want at most %d", len(list), maxCrossHostTokens)
		}
		for _, r := range list {
			retained += len(r.key) + len(r.origin.String()) + len(r.authority.String())
			for _, f := range []string{r.origin.Scheme, r.origin.Host, r.authority.Scheme, r.authority.Host} {
				for _, loc := range locations {
					if sharesStorage(f, loc) {
						t.Fatalf("a record's %q shares storage with a %d-byte Location", f, len(loc))
					}
				}
			}
		}
	}
	if retained > 64<<10 {
		t.Errorf("the guard keeps %d bytes of challenge records, want a fixed size per record", retained)
	}
}

// sharesStorage reports whether s's bytes lie within within's.
func sharesStorage(s, within string) bool {
	if s == "" || within == "" {
		return false
	}
	p, base := uintptr(unsafe.Pointer(unsafe.StringData(s))), uintptr(unsafe.Pointer(unsafe.StringData(within)))
	return p >= base && p < base+uintptr(len(within))
}

// TestRegistryGuardCrossHostToken checks that a redirected request may
// carry a bearer token only to an authority whose own challenge named the
// realm of the anonymous exchange that issued it, as often as the client
// retries it: not a token issued before any challenge, one a credentialed
// exchange issued, one the registry's own realm issued to an anonymous
// exchange, or one granted to another authority. Two authorities whose
// challenges name one realm each get the tokens their exchanges return,
// whichever exchange finishes first, and a 401 with several challenges
// grants the token of whichever the client exchanges.
func TestRegistryGuardCrossHostToken(t *testing.T) {
	const mirrorRealm, otherRealm = "https://auth.example/token", "https://other.example/token"
	var minted atomic.Int32
	inner := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/token" {
			body := fmt.Sprintf(`{"token":"%s-%d"}`, r.URL.Hostname(), minted.Add(1))
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
		}
		if r.Header.Get("Authorization") == "" {
			h := http.Header{}
			h.Add("WWW-Authenticate", `Bearer realm="`+mirrorRealm+`",service="mirror",scope="repository:imagetest/image:pull"`)
			h.Add("WWW-Authenticate", `Bearer realm="`+otherRealm+`",service="mirror",scope="repository:imagetest/image:pull"`)
			return &http.Response{StatusCode: http.StatusUnauthorized, Header: h, Body: io.NopCloser(strings.NewReader(`{}`)), Request: r}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{}`)), Request: r}, nil
	})
	g := registryGuard{inner: inner, crossHost: &crossHostTokens{}}
	exchange := func(realm, auth string) string {
		u, ok := exchangeURL(realm, "repository:imagetest/image:pull", "mirror")
		if !ok {
			t.Fatalf("exchangeURL(%q) failed", realm)
		}
		r := httptest.NewRequest(http.MethodGet, u, nil)
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		resp, err := g.RoundTrip(r)
		if err != nil {
			t.Fatalf("token exchange at %s: %v", realm, err)
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		tok, _ := bearerToken(b)
		return "Bearer " + tok
	}
	read := func(target, auth string) error {
		first := httptest.NewRequest(http.MethodGet, "https://registry.example/v2/imagetest/image/manifests/latest", nil)
		first.Host = ""
		r := httptest.NewRequest(http.MethodGet, target, nil)
		r.Host = ""
		r.Response = &http.Response{StatusCode: http.StatusTemporaryRedirect, Request: first}
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		resp, err := g.RoundTrip(r)
		if err == nil {
			_ = resp.Body.Close()
		}
		return err
	}
	const mirrorA, mirrorB = "https://cdn-a.example/v2/imagetest/image/manifests/latest", "https://cdn-b.example/v2/imagetest/image/manifests/latest"
	sent := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Errorf("%s: %v, want it sent", what, err)
		}
	}
	refused := func(what string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "another authority") {
			t.Errorf("%s: %v, want it refused", what, err)
		}
	}
	early := exchange(mirrorRealm, "")
	refused("a token issued before any challenge", read(mirrorA, early))
	// Both shards challenge naming one realm; B's exchange finishes first.
	sent("cdn-a's unauthenticated read", read(mirrorA, ""))
	sent("cdn-b's unauthenticated read", read(mirrorB, ""))
	tokB := exchange(mirrorRealm, "")
	tokA := exchange(mirrorRealm, "")
	sent("cdn-b's token", read(mirrorB, tokB))
	sent("cdn-a's token", read(mirrorA, tokA))
	sent("cdn-a's token, retried", read(mirrorA, tokA))
	// The second challenge of the 401, exchanged instead of the first.
	sent("a token from the 401's second challenge", read(mirrorA, exchange(otherRealm, "")))
	refused("a credentialed exchange's token", read(mirrorA, exchange(mirrorRealm, "Basic dXNlcjpzZWNyZXQ=")))
	refused("the registry realm's token", read(mirrorA, exchange("https://registry.example/token?signature=placeholder", "")))
	refused("cdn-a's token at another authority", read("https://cdn-a.example:8443/v2/imagetest/image/manifests/latest", tokA))
	// A grant is pushed out only by maxCrossHostTokens newer ones.
	for i := range maxCrossHostTokens {
		target := fmt.Sprintf("https://cdn-%d.example/v2/imagetest/image/manifests/latest", i)
		sent("a shard's unauthenticated read", read(target, ""))
		sent("a shard's token", read(target, exchange(mirrorRealm, "")))
	}
	refused("cdn-a's token after newer grants pushed it out", read(mirrorA, tokA))
}

// TestParseChallenge checks the WWW-Authenticate parsing the guard uses to
// follow a cross-host exchange against the forms go-containerregistry reads.
func TestParseChallenge(t *testing.T) {
	scheme, p := parseChallenge(`Bearer realm="https://auth.example/token?a=1",service=registry, scope="repository:x:pull" ,Error="a\"b"`)
	if scheme != "bearer" || p["realm"] != "https://auth.example/token?a=1" || p["service"] != "registry" || p["scope"] != "repository:x:pull" || p["error"] != `a"b` {
		t.Errorf("parseChallenge() = %q, %q", scheme, p)
	}
	if scheme, p := parseChallenge(`Basic realm="x`); scheme != "basic" || len(p) != 0 {
		t.Errorf("unterminated quote: parseChallenge() = %q, %q, want basic with no parameters", scheme, p)
	}
}

// TestLoadImageIndexConflictingDescriptors serves an index that lists one
// digest, an arm64 index, both as that index and as an amd64 image, and
// checks that an amd64 load refuses it after reading the root and that one
// child, before go-containerregistry could follow the child as an index,
// and sends Docker nothing.
func TestLoadImageIndexConflictingDescriptors(t *testing.T) {
	repo, serve := rawManifestRepo(t)
	config, layers := imageBlobs(t, linuxAMD64, "sha256", "sha256", "sha256")
	img := pushRawImageEdited(t, repo, serve, nil, config, layers...)
	img.Platform = &ocispec.Platform{OS: "linux", Architecture: "amd64"}
	inner, err := json.Marshal(ocispec.Index{SchemaVersion: 2, MediaType: ocispec.MediaTypeImageIndex, Manifests: []ocispec.Descriptor{img}})
	if err != nil {
		t.Fatal(err)
	}
	child := serve(types.OCIImageIndex, inner)
	asIndex, asImage := child, child
	asIndex.Platform = &ocispec.Platform{OS: "linux", Architecture: "arm64"}
	asImage.MediaType = ocispec.MediaTypeImageManifest
	asImage.Platform = &ocispec.Platform{OS: "linux", Architecture: "amd64"}
	outer, err := json.Marshal(ocispec.Index{SchemaVersion: 2, MediaType: ocispec.MediaTypeImageIndex, Manifests: []ocispec.Descriptor{asIndex, asImage}})
	if err != nil {
		t.Fatal(err)
	}
	root := serve(types.OCIImageIndex, outer)
	var reads sync.Map
	orig := registryTransport
	t.Cleanup(func() { registryTransport = orig })
	registryTransport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		if _, d, ok := strings.Cut(r.URL.Path, "/manifests/"); ok && r.Method == http.MethodGet {
			reads.Store(d, true)
		}
		return orig.RoundTrip(r)
	})
	d := &fakeDaemon{arch: "amd64", store: classicStore}
	err = loadImage(t.Context(), fakeDaemonClient(t, d), repo.Digest(root.Digest.String()), Registry{})
	if err == nil || !strings.Contains(err.Error(), "the index lists it as "+ocispec.MediaTypeImageManifest) {
		t.Fatalf("loadImage() = %v, want the conflicting descriptor refused", err)
	}
	if _, ok := reads.Load(img.Digest.String()); ok {
		t.Errorf("the load read the nested image manifest %s, want it unread", img.Digest)
	}
	if d.loadRequests != 0 {
		t.Errorf("load requests = %d, want 0", d.loadRequests)
	}
}

// TestLoadImageIndexEmbeddedChild checks that the index walk takes a
// child manifest the index embeds in its descriptor's data member without
// reading it from the registry, which serves it nowhere else, that a child
// served as plain JSON with no mediaType member takes the type its index
// entry gives it, and that embedded content that doesn't match its
// descriptor is refused before Docker is sent anything.
func TestLoadImageIndexEmbeddedChild(t *testing.T) {
	stripMediaType := func(b []byte) []byte {
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		delete(m, "mediaType")
		out, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	for _, tc := range []struct {
		name    string
		child   func(t *testing.T, repo name.Repository, serve func(types.MediaType, []byte) ocispec.Descriptor, config rawBlob, layers []rawBlob) ocispec.Descriptor
		wantErr string
	}{
		{name: "embedded only", child: func(t *testing.T, repo name.Repository, _ func(types.MediaType, []byte) ocispec.Descriptor, config rawBlob, layers []rawBlob) ocispec.Descriptor {
			var desc ocispec.Descriptor
			pushRawImageEdited(t, repo, func(mt types.MediaType, b []byte) ocispec.Descriptor {
				desc = ocispec.Descriptor{MediaType: string(mt), Digest: digest.Digest(sha256Digest(b)), Size: int64(len(b)), Data: b}
				return desc
			}, nil, config, layers...)
			return desc
		}},
		{name: "embedded, content mismatched", wantErr: "the content the index embeds", child: func(t *testing.T, repo name.Repository, _ func(types.MediaType, []byte) ocispec.Descriptor, config rawBlob, layers []rawBlob) ocispec.Descriptor {
			var desc ocispec.Descriptor
			pushRawImageEdited(t, repo, func(mt types.MediaType, b []byte) ocispec.Descriptor {
				desc = ocispec.Descriptor{MediaType: string(mt), Digest: digest.Digest(sha256Digest(b)), Size: int64(len(b)), Data: append(append([]byte{}, b...), ' ')}
				return desc
			}, nil, config, layers...)
			return desc
		}},
		{name: "served as plain JSON, typed by its index entry", child: func(t *testing.T, repo name.Repository, serve func(types.MediaType, []byte) ocispec.Descriptor, config rawBlob, layers []rawBlob) ocispec.Descriptor {
			desc := pushRawImageEdited(t, repo, func(_ types.MediaType, b []byte) ocispec.Descriptor {
				return serve("application/json", b)
			}, stripMediaType, config, layers...)
			desc.MediaType = ocispec.MediaTypeImageManifest
			return desc
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, serve := rawManifestRepo(t)
			config, layers := imageBlobs(t, linuxAMD64, "sha256", "sha256", "sha256")
			child := tc.child(t, repo, serve, config, layers)
			child.Platform = &ocispec.Platform{OS: "linux", Architecture: "amd64"}
			b, err := json.Marshal(ocispec.Index{SchemaVersion: 2, MediaType: ocispec.MediaTypeImageIndex, Manifests: []ocispec.Descriptor{child}})
			if err != nil {
				t.Fatal(err)
			}
			ref := repo.Digest(serve(types.OCIImageIndex, b).Digest.String())
			var childReads atomic.Int32
			orig := registryTransport
			t.Cleanup(func() { registryTransport = orig })
			registryTransport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				if strings.HasSuffix(r.URL.Path, "/manifests/"+child.Digest.String()) {
					childReads.Add(1)
				}
				return orig.RoundTrip(r)
			})
			d := &fakeDaemon{arch: "amd64", store: classicStore}
			err = loadImage(t.Context(), fakeDaemonClient(t, d), ref, Registry{})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("loadImage() = %v, want an error naming %q", err, tc.wantErr)
				}
				if d.loadRequests != 0 {
					t.Errorf("load requests = %d, want 0", d.loadRequests)
				}
				return
			}
			if err != nil {
				t.Fatalf("loadImage() = %v", err)
			}
			if got, _ := d.lookup(LoadedName(ref).String()); got.ID != sha256Digest(config.b) {
				t.Errorf("daemon has %s as %q, want %s", LoadedName(ref), got.ID, sha256Digest(config.b))
			}
			if child.Data != nil && childReads.Load() != 0 {
				t.Errorf("the load read the embedded child from the registry %d times, want none", childReads.Load())
			}
		})
	}
}

// TestAnonymousExchangeChain checks that a token exchange is anonymous only
// when no request of its redirect chain carried a credential: a Basic GET
// redirected on with no header, or an OAuth POST a 302 turned into a GET,
// is not.
func TestAnonymousExchangeChain(t *testing.T) {
	hop := func(prev *http.Request, target string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, target, nil)
		r.Response = &http.Response{StatusCode: http.StatusFound, Request: prev}
		return r
	}
	basic := httptest.NewRequest(http.MethodGet, "https://registry.example/token?scope=x&service=registry", nil)
	basic.SetBasicAuth("user", "secret")
	post := httptest.NewRequest(http.MethodPost, "https://registry.example/token", strings.NewReader("grant_type=refresh_token&refresh_token=placeholder"))
	post.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	plain := httptest.NewRequest(http.MethodGet, "https://mirror.example/token?scope=x&service=mirror", nil)
	for name, tc := range map[string]struct {
		req  *http.Request
		want bool
	}{
		"anonymous GET":                     {plain, true},
		"anonymous GET, redirected":         {hop(plain, "https://cdn.example/token?scope=x&service=mirror"), true},
		"Basic GET, redirected bare":        {hop(basic, "https://other.example/token?scope=x&service=registry"), false},
		"OAuth POST, redirected into a GET": {hop(post, "https://other.example/token"), false},
	} {
		if got := anonymousExchange(tc.req); got != tc.want {
			t.Errorf("%s: anonymousExchange() = %t, want %t", name, got, tc.want)
		}
	}
}

// TestIsLoopback checks the names and addresses the guard lets a read use
// plain HTTP for; the transport under it still dials plain HTTP only to an
// address that resolves to loopback.
func TestIsLoopback(t *testing.T) {
	for host, want := range map[string]bool{
		"localhost":            true,
		"LocalHost":            true,
		"registry.localhost":   true,
		"localhost.":           true,
		"registry.localhost.":  true,
		"localhost..":          false,
		".":                    false,
		"127.0.0.1":            true,
		"127.0.0.2":            true,
		"::1":                  true,
		"localhost.example":    false,
		"notlocalhost":         false,
		"10.0.0.1":             false,
		"registry.example.com": false,
	} {
		if got := isLoopback(host); got != want {
			t.Errorf("isLoopback(%q) = %t, want %t", host, got, want)
		}
	}
}

// TestRealmQuery checks which requests' queries the guard treats as not
// the registry client's, whose error bodies it then withholds: a token
// request's realm query is, a push's own queries are not.
func TestRealmQuery(t *testing.T) {
	for _, tc := range []struct {
		name, method, url, contentType string
		want                           bool
	}{
		{"read", http.MethodGet, "https://r.example/v2/a/manifests/latest", "", false},
		{"token GET", http.MethodGet, "https://auth.example/token?scope=repository:a:pull&service=r", "", false},
		{"token GET with a realm query", http.MethodGet, "https://auth.example/token?sig=s&scope=repository:a:pull", "", true},
		{"OAuth token POST with a realm query", http.MethodPost, "https://auth.example/token?sig=s", "application/x-www-form-urlencoded", true},
		{"blob mount", http.MethodPost, "https://r.example/v2/a/blobs/uploads/?mount=sha256:00&from=b", "", false},
		{"upload commit", http.MethodPut, "https://r.example/v2/a/blobs/uploads/u?_state=x&digest=sha256:00", "application/octet-stream", false},
	} {
		req, err := http.NewRequest(tc.method, tc.url, nil)
		if err != nil {
			t.Fatal(err)
		}
		if tc.contentType != "" {
			req.Header.Set("Content-Type", tc.contentType)
		}
		if got := (registryGuard{}).realmQuery(req); got != tc.want {
			t.Errorf("realmQuery(%s) = %t, want %t", tc.name, got, tc.want)
		}
	}
}

// TestGuardTokenRequestByQuery checks that the guard takes any GET with
// scope or service in its query as a token exchange, whatever realm, if
// any, a challenge named: a foreign layer's descriptor URL with them keeps
// its body, as a 200 whose body isn't a JSON object carries no token; a
// token GET gets the token response handling at the challenged realm and
// at a realm no discovery named (one whose scheme the client's discovery
// changed, or one a long-lived client still uses);
// and a token service's error there doesn't reach the client with the
// credential it echoes.
func TestGuardTokenRequestByQuery(t *testing.T) {
	const blob = "synthetic-layer-bytes"
	const tokenless = `{"refresh_token":"synthetic-refresh-g1h2"}`
	g := registryGuard{inner: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		h := http.Header{}
		body := blob
		status := http.StatusOK
		if r.URL.Path == "/v2/" {
			status = http.StatusUnauthorized
			h.Set("WWW-Authenticate", `Bearer realm="https://auth.example/token",service="registry.example"`)
			body = ""
		}
		if r.URL.Path == "/token" && r.URL.Query().Get("scope") != "blob" {
			body = tokenless
		}
		if r.URL.Query().Get("scope") == "fail" {
			status = http.StatusUnauthorized
			body = `{"errors":[{"code":"UNAUTHORIZED","message":"bad credential synthetic-secret-z9y8"}]}`
		}
		return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	}), crossHost: &crossHostTokens{}}
	get := func(u string) string {
		t.Helper()
		resp, err := g.RoundTrip(httptest.NewRequest(http.MethodGet, u, nil))
		if err != nil {
			t.Fatalf("RoundTrip(%s) = %v", u, err)
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if got := get("https://layers.example/base.tar.gz?service=registry"); got != blob {
		t.Errorf("foreign layer before any challenge = %q, want its body", got)
	}
	get("https://registry.example/v2/")
	if got := get("https://layers.example/base.tar.gz?service=registry&scope=x"); got != blob {
		t.Errorf("foreign layer after a challenge = %q, want its body", got)
	}
	if got := get("https://auth.example/token?scope=repository%3Aa%3Apull&service=registry.example"); got != "{}" {
		t.Errorf("token GET at the challenged realm = %q, want the body replaced (no token in it)", got)
	}
	if got := get("https://auth.example/token?scope=blob&service=registry.example"); got != blob {
		t.Errorf("a blob at the challenged realm = %q, want its body", got)
	}
	if got := get("https://auth.other.example/token?scope=repository%3Aa%3Apull&service=other"); got != "{}" {
		t.Errorf("token GET at a realm no discovery named = %q, want the body replaced (no token in it)", got)
	}
	if got := get("https://auth.other.example/token?scope=fail&service=other"); strings.Contains(got, "synthetic-secret-z9y8") {
		t.Errorf("a token service's error at a realm no discovery named = %q, want the credential withheld", got)
	}
}
