package sshhost

import (
	"archive/tar"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	ggcrv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/moby/moby/client"
)

// fakeDaemon is the part of the Docker API loadImage uses: version, image
// inspect and image load. A load really reads the docker-save tarball and
// records its tag with the config digest as the image ID, as the classic
// image store does.
type fakeDaemon struct {
	arch string

	mu        sync.Mutex
	images    map[string]string // name -> image ID
	loads     int
	loadBytes int64
	loadedTar map[string]bool // tar entry names of the last load

	// failLoad answers a load with an error in the stream.
	failLoad string
	// dropLoad answers a load with success but records nothing.
	dropLoad bool
}

var apiVersionPrefix = regexp.MustCompile(`^/v[0-9.]+`)

func (d *fakeDaemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := apiVersionPrefix.ReplaceAllString(r.URL.Path, "")
	switch {
	case path == "/version":
		_ = json.NewEncoder(w).Encode(map[string]string{"Os": "linux", "Arch": d.arch, "ApiVersion": "1.51"})
	case strings.HasPrefix(path, "/images/") && strings.HasSuffix(path, "/json"):
		ref, err := url.PathUnescape(strings.TrimSuffix(strings.TrimPrefix(path, "/images/"), "/json"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		d.mu.Lock()
		id, ok := d.images[ref]
		d.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = fmt.Fprintf(w, `{"message":"No such image: %s"}`, ref)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"Id": id, "RepoTags": []string{ref}})
	case path == "/images/load" && r.Method == http.MethodPost:
		d.load(w, r)
	default:
		http.Error(w, "unexpected "+r.Method+" "+path, http.StatusNotImplemented)
	}
}

func (d *fakeDaemon) load(w http.ResponseWriter, r *http.Request) {
	counted := &countingReader{r: r.Body}
	tr := tar.NewReader(counted)
	entries := map[string]bool{}
	var manifest []struct {
		Config   string
		RepoTags []string
		Layers   []string
	}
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
		if hdr.Name == "manifest.json" {
			if err := json.NewDecoder(tr).Decode(&manifest); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
		}
	}
	_, _ = io.Copy(io.Discard, counted)

	d.mu.Lock()
	defer d.mu.Unlock()
	d.loads++
	d.loadBytes = counted.n.Load()
	d.loadedTar = entries

	if d.failLoad != "" {
		_, _ = fmt.Fprintf(w, `{"errorDetail":{"message":%q},"error":%q}`+"\n", d.failLoad, d.failLoad)
		return
	}
	if d.dropLoad {
		_, _ = fmt.Fprintln(w, `{"stream":"Loaded image\n"}`)
		return
	}
	for _, m := range manifest {
		for _, layer := range m.Layers {
			if !entries[layer] {
				http.Error(w, "layer "+layer+" missing from the tarball", http.StatusBadRequest)
				return
			}
		}
		for _, tag := range m.RepoTags {
			d.images[tag] = m.Config
			_, _ = fmt.Fprintf(w, `{"stream":"Loaded image: %s\n"}`+"\n", tag)
		}
	}
}

// testRegistry pushes a two-platform index (amd64 and arm64) to an
// in-process registry and returns its by-digest reference and the arm64
// image.
func testRegistry(t *testing.T) (name.Digest, ggcrv1.Image) {
	t.Helper()
	srv := httptest.NewServer(registry.New())
	t.Cleanup(srv.Close)

	host := strings.TrimPrefix(srv.URL, "http://")
	repo, err := name.NewRepository(host + "/imagetest/gpu-image")
	if err != nil {
		t.Fatal(err)
	}

	images := map[string]ggcrv1.Image{}
	idx := mutate.IndexMediaType(empty.Index, "application/vnd.oci.image.index.v1+json")
	for _, arch := range []string{"amd64", "arm64"} {
		img, err := random.Image(2048, 3)
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := img.ConfigFile()
		if err != nil {
			t.Fatal(err)
		}
		cfg.OS, cfg.Architecture = "linux", arch
		if img, err = mutate.ConfigFile(img, cfg); err != nil {
			t.Fatal(err)
		}
		images[arch] = img
		idx = mutate.AppendManifests(idx, mutate.IndexAddendum{
			Add:      img,
			Platform: &ggcrv1.Platform{OS: "linux", Architecture: arch},
		})
	}
	tag := repo.Tag("latest")
	if err := remote.WriteIndex(tag, idx); err != nil {
		t.Fatal(err)
	}
	d, err := idx.Digest()
	if err != nil {
		t.Fatal(err)
	}
	return repo.Digest(d.String()), images["arm64"]
}

func fakeDaemonClient(t *testing.T, d *fakeDaemon) *client.Client {
	t.Helper()
	if d.images == nil {
		d.images = map[string]string{}
	}
	srv := httptest.NewServer(d)
	t.Cleanup(srv.Close)
	cli, err := client.New(client.WithHost("tcp://" + srv.Listener.Addr().String()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	return cli
}

func TestLoadedName(t *testing.T) {
	hex := strings.Repeat("a", 64)
	for _, tc := range []struct {
		ref, want string
	}{
		{"cgr.dev/chainguard/wolfi-base:latest", "cgr.dev/chainguard/wolfi-base:latest"},
		{"123456789012.dkr.ecr.us-west-2.amazonaws.com/imagetest@sha256:" + hex, "123456789012.dkr.ecr.us-west-2.amazonaws.com/imagetest:imagetest-sha256-" + hex},
		{"example.com/repo:v1@sha256:" + hex, "example.com/repo:imagetest-sha256-" + hex},
	} {
		ref, err := name.ParseReference(tc.ref)
		if err != nil {
			t.Fatal(err)
		}
		got := loadedName(ref)
		if got.String() != tc.want {
			t.Errorf("loadedName(%s) = %s, want %s", tc.ref, got, tc.want)
		}
		// Docker limits a tag to 128 characters.
		if len(got.TagStr()) > 128 {
			t.Errorf("loadedName(%s) tag is %d characters, over Docker's 128", tc.ref, len(got.TagStr()))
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

// TestLoadImage loads a by-digest multi-arch image into an arm64 daemon:
// the arm64 image goes over, under its loaded tag, and a second load sends
// nothing.
func TestLoadImage(t *testing.T) {
	ref, arm64 := testRegistry(t)
	d := &fakeDaemon{arch: "arm64"}
	cli := fakeDaemonClient(t, d)

	if err := loadImage(t.Context(), cli, ref); err != nil {
		t.Fatalf("loadImage() = %v", err)
	}

	wantConfig, err := arm64.ConfigName()
	if err != nil {
		t.Fatal(err)
	}
	tag := loadedName(ref).String()
	if d.loads != 1 {
		t.Fatalf("loads = %d, want 1", d.loads)
	}
	if got := d.images[tag]; got != wantConfig.String() {
		t.Errorf("daemon has %s as %q, want the arm64 config %s", tag, got, wantConfig)
	}
	layers, err := arm64.Layers()
	if err != nil {
		t.Fatal(err)
	}
	if d.loadBytes == 0 || len(d.loadedTar) < len(layers)+2 {
		t.Errorf("load sent %d bytes and %d entries, want the config, manifest and %d layers", d.loadBytes, len(d.loadedTar), len(layers))
	}

	if err := loadImage(t.Context(), cli, ref); err != nil {
		t.Fatalf("second loadImage() = %v", err)
	}
	if d.loads != 1 {
		t.Errorf("loads after a second loadImage = %d, want 1: an image already on the host is not sent again", d.loads)
	}
}

// TestLoadImageAlreadyPresent checks which IDs count as the image being on
// the host: the config digest (classic store) and the manifest digest
// (containerd store), and nothing else.
func TestLoadImageAlreadyPresent(t *testing.T) {
	ref, arm64 := testRegistry(t)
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
			d := &fakeDaemon{arch: "arm64", images: map[string]string{loadedName(ref).String(): tc.id}}
			cli := fakeDaemonClient(t, d)
			if err := loadImage(t.Context(), cli, ref); err != nil {
				t.Fatalf("loadImage() = %v", err)
			}
			if d.loads != tc.wantLoads {
				t.Errorf("loads = %d, want %d", d.loads, tc.wantLoads)
			}
		})
	}
}

// TestLoadImageFailures checks that a load fails when the daemon reports an
// error in the stream, and when it reports success but has no such image
// afterwards.
func TestLoadImageFailures(t *testing.T) {
	ref, _ := testRegistry(t)

	t.Run("error in the stream", func(t *testing.T) {
		d := &fakeDaemon{arch: "arm64", failLoad: "unexpected EOF"}
		err := loadImage(t.Context(), fakeDaemonClient(t, d), ref)
		if err == nil || !strings.Contains(err.Error(), "unexpected EOF") {
			t.Fatalf("loadImage() = %v, want an error with the stream's message", err)
		}
	})

	t.Run("load did not take", func(t *testing.T) {
		d := &fakeDaemon{arch: "arm64", dropLoad: true}
		err := loadImage(t.Context(), fakeDaemonClient(t, d), ref)
		if err == nil || !strings.Contains(err.Error(), "the daemon has no image") {
			t.Fatalf("loadImage() = %v, want an error that the image is not there", err)
		}
	})

	t.Run("no image for the daemon's platform", func(t *testing.T) {
		d := &fakeDaemon{arch: "s390x"}
		err := loadImage(t.Context(), fakeDaemonClient(t, d), ref)
		if err == nil {
			t.Fatal("loadImage() = nil, want an error for a platform the index lacks")
		}
		if d.loads != 0 {
			t.Errorf("loads = %d, want 0", d.loads)
		}
	})
}

// TestStreamLoadCountsBytes checks that the bytes streamLoad reports are
// the bytes the daemon read.
func TestStreamLoadCountsBytes(t *testing.T) {
	_, arm64 := testRegistry(t)
	d := &fakeDaemon{arch: "arm64"}
	cli := fakeDaemonClient(t, d)

	tag, err := name.NewTag("example.com/repo:latest")
	if err != nil {
		t.Fatal(err)
	}
	sent, err := streamLoad(t.Context(), cli, tag, arm64)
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
	ref, _ := testRegistry(t)
	d := &fakeDaemon{arch: "arm64"}
	cli := fakeDaemonClient(t, d)

	h := &Host{LoadImagesOverSSH: true}
	if err := h.pullImage(t.Context(), cli, ref); err != nil {
		t.Fatalf("pullImage() = %v", err)
	}
	if d.loads != 1 {
		t.Errorf("loads = %d, want 1", d.loads)
	}
	if _, ok := d.images[loadedName(ref).String()]; !ok {
		t.Errorf("daemon has no image named %s after pullImage", loadedName(ref))
	}
}
