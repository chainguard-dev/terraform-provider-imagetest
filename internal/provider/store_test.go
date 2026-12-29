package provider

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chainguard-dev/terraform-provider-imagetest/internal/bundler"
	"github.com/chainguard-dev/terraform-provider-imagetest/internal/dockerauth/dockerauthtest"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/static"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
)

// tarLayer builds an in-memory layer containing the given paths. Paths with a
// trailing "/" become directories, everything else an empty regular file.
func tarLayer(t *testing.T, paths ...string) v1.Layer {
	t.Helper()

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, p := range paths {
		hdr := &tar.Header{Name: p, Mode: 0o644, Typeflag: tar.TypeReg}
		if p[len(p)-1] == '/' {
			hdr.Typeflag = tar.TypeDir
			hdr.Mode = 0o755
		}
		require.NoError(t, tw.WriteHeader(hdr))
	}
	require.NoError(t, tw.Close())

	l, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(buf.Bytes())), nil
	})
	require.NoError(t, err)
	return l
}

func TestFilterEntrypointLayers(t *testing.T) {
	// Mirrors the ko-built entrypoint image: a base image layer followed by
	// the kodata and app binary layers. Path styles (leading "/" or not)
	// match what ko and apko actually produce.
	baseLayer := tarLayer(t,
		"bin/",
		"etc/apk/repositories",
		"etc/apk/world",
		"usr/lib/apk/db/installed",
	)
	kodataLayer := tarLayer(t,
		"/var/",
		"/var/run/",
		"/var/run/ko/",
		"/var/run/ko/entrypoint-wrapper.sh",
	)
	appLayer := tarLayer(t,
		"ko-app/",
		"/ko-app/entrypoint",
	)

	t.Run("drops base image layers", func(t *testing.T) {
		got, err := filterEntrypointLayers([]v1.Layer{baseLayer, kodataLayer, appLayer})
		require.NoError(t, err)
		assert.Equal(t, []v1.Layer{kodataLayer, appLayer}, got)
	})

	t.Run("filtered layers contain no apk paths", func(t *testing.T) {
		got, err := filterEntrypointLayers([]v1.Layer{baseLayer, kodataLayer, appLayer})
		require.NoError(t, err)

		for _, l := range got {
			rc, err := l.Uncompressed()
			require.NoError(t, err)
			defer rc.Close()

			tr := tar.NewReader(rc)
			for {
				hdr, err := tr.Next()
				if err == io.EOF {
					break
				}
				require.NoError(t, err)
				assert.True(t, entrypointPathAllowed(hdr.Name), "unexpected path %q in filtered layer", hdr.Name)
			}
		}
	})

	t.Run("errors when only base layers remain", func(t *testing.T) {
		_, err := filterEntrypointLayers([]v1.Layer{baseLayer})
		require.Error(t, err)
	})
}

func TestEntrypointPathAllowed(t *testing.T) {
	allowed := []string{
		"/", ".", "./",
		"ko-app", "ko-app/", "/ko-app/entrypoint", "./ko-app/entrypoint",
		"var", "/var/run", "var/run/ko/", "/var/run/ko/entrypoint-wrapper.sh",
	}
	for _, p := range allowed {
		assert.True(t, entrypointPathAllowed(p), "expected %q to be allowed", p)
	}

	denied := []string{
		"bin", "etc/apk/world", "usr/lib/apk/db/installed",
		"var/run/secrets", "var/log", "ko-app2/entrypoint",
	}
	for _, p := range denied {
		assert.False(t, entrypointPathAllowed(p), "expected %q to be denied", p)
	}
}

// TestProviderKeychainStalledDockerHelper resolves a registry that only
// Docker's config covers, through a credential helper that never answers,
// as ECR's does when it stalls fetching a token. The resolve returns at
// the caller's deadline and the helper is no longer running, so an ssh
// load can't hold the host lock past its deadline.
func TestProviderKeychainStalledDockerHelper(t *testing.T) {
	pid := dockerauthtest.StallingHelper(t, "123456789012.dkr.ecr.us-east-1.amazonaws.com")
	reg, err := name.NewRegistry("123456789012.dkr.ecr.us-east-1.amazonaws.com")
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err = authn.Resolve(ctx, providerKeychain(authn.NewMultiKeychain()), reg)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Resolve() = %v, want the context's deadline", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("Resolve() returned after %s, want soon after its 500ms deadline", elapsed)
	}
	if p, running := dockerauthtest.StillRunning(t, pid); running {
		t.Errorf("the credential helper (pid %d) still runs after the resolve returned", p)
	}
}

// TestProviderKeychainDetachesGoogleContext checks that the Google keychain
// resolves under a context that keeps the caller's values but not its
// cancellation or deadline, since google.Keychain keeps its first context
// for every later token refresh, and that the context carries a token
// client with googleTokenTimeout, which bounds each token request instead.
func TestProviderKeychainDetachesGoogleContext(t *testing.T) {
	type key struct{}
	rec := &recordingKeychain{}
	ctx, cancel := context.WithTimeout(context.WithValue(t.Context(), key{}, "value"), time.Hour)
	defer cancel()

	if _, err := authn.Resolve(ctx, providerKeychain(rec), googleRegistry(t)); err != nil {
		t.Fatalf("Resolve() = %v", err)
	}
	if rec.ctx == nil {
		t.Fatal("the Google keychain was not asked")
	}
	cancel()
	if err := rec.ctx.Err(); err != nil {
		t.Errorf("the Google keychain's context ended with the caller's: %v", err)
	}
	if _, ok := rec.ctx.Deadline(); ok {
		t.Error("the Google keychain got a context with a deadline")
	}
	if got := rec.ctx.Value(key{}); got != "value" {
		t.Errorf("the Google keychain's context lost the caller's values: %v", got)
	}
	hc, ok := rec.ctx.Value(oauth2.HTTPClient).(*http.Client)
	if !ok || hc.Timeout != googleTokenTimeout {
		t.Errorf("the Google keychain's context has token client %+v, want one with a %v timeout", hc, googleTokenTimeout)
	}
}

// TestProviderKeychainStalledGoogleCredentials stalls the Google keychain,
// as google.Keychain stalls on a token endpoint that accepts the
// connection and never answers, first while it resolves, then while it
// refreshes a token. A registry read whose context has a deadline, as the
// ssh driver's setup has, still ends at that deadline, and the next read
// is not held up behind the stalled one.
func TestProviderKeychainStalledGoogleCredentials(t *testing.T) {
	for _, tc := range []struct {
		name string
		kc   *stallingKeychain
	}{
		{"resolve", &stallingKeychain{stallResolve: true, release: make(chan struct{})}},
		{"token refresh", &stallingKeychain{release: make(chan struct{})}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer close(tc.kc.release)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
				w.WriteHeader(http.StatusUnauthorized)
			}))
			defer srv.Close()
			ref, err := name.ParseReference(strings.TrimPrefix(srv.URL, "http://")+"/test/image:latest", name.Insecure)
			if err != nil {
				t.Fatal(err)
			}
			kc := providerKeychain(tc.kc)

			for i := range 2 {
				ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
				done := make(chan error, 1)
				go func() {
					_, err := remote.Get(ref, remote.WithAuthFromKeychain(kc), remote.WithContext(ctx))
					done <- err
				}()
				select {
				case err := <-done:
					if !errors.Is(err, context.DeadlineExceeded) {
						t.Errorf("read %d: remote.Get() = %v, want the read's deadline", i, err)
					}
				case <-time.After(5 * time.Second):
					t.Fatalf("read %d: remote.Get() still waiting 5s past its 200ms deadline, on the stalled credentials", i)
				}
				cancel()
			}
			if tc.kc.calls.Load() == 0 {
				t.Error("the Google keychain was not asked")
			}
		})
	}
}

// googleRegistry is an Artifact Registry host, which google.Keychain
// resolves for.
func googleRegistry(t *testing.T) name.Registry {
	t.Helper()
	res, err := name.NewRegistry("us-docker.pkg.dev")
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// recordingKeychain records the context it resolves with and resolves
// anonymously.
type recordingKeychain struct{ ctx context.Context }

func (r *recordingKeychain) Resolve(authn.Resource) (authn.Authenticator, error) {
	return authn.Anonymous, nil
}

func (r *recordingKeychain) ResolveContext(ctx context.Context, _ authn.Resource) (authn.Authenticator, error) {
	r.ctx = ctx
	return authn.Anonymous, nil
}

// stallingKeychain blocks until release is closed, ignoring every
// context: in ResolveContext with stallResolve, otherwise in the
// Authorization of the authenticator it resolves.
type stallingKeychain struct {
	stallResolve bool
	release      chan struct{}
	calls        atomic.Int32
}

func (s *stallingKeychain) Resolve(r authn.Resource) (authn.Authenticator, error) {
	return s.ResolveContext(context.Background(), r)
}

func (s *stallingKeychain) ResolveContext(context.Context, authn.Resource) (authn.Authenticator, error) {
	s.calls.Add(1)
	if s.stallResolve {
		<-s.release
	}
	return stallingAuth{s.release}, nil
}

type stallingAuth struct{ release chan struct{} }

func (s stallingAuth) Authorization() (*authn.AuthConfig, error) {
	<-s.release
	return &authn.AuthConfig{Username: "oauth2accesstoken", Password: "token"}, nil
}

// TestRegistryOptionsRefusePlainHTTPOffLoopback reads a registry marked
// insecure, so go-containerregistry would fall back to plain HTTP, at an
// address of this machine that is not loopback, with the shared registry
// options. The read must fail before the registry sees a plain HTTP
// request, which would carry the caller's credentials in the clear.
func TestRegistryOptionsRefusePlainHTTPOffLoopback(t *testing.T) {
	addrs, err := net.InterfaceAddrs()
	require.NoError(t, err)
	var ip net.IP
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && !n.IP.IsLoopback() && !n.IP.IsLinkLocalUnicast() {
			ip = n.IP
			break
		}
	}
	if ip == nil {
		t.Skip("no non-loopback IPv4 address to listen on")
	}
	l, err := net.Listen("tcp", net.JoinHostPort(ip.String(), "0"))
	if err != nil {
		t.Skipf("listening on %s: %v", ip, err)
	}
	// go-containerregistry tries HTTPS first, and that handshake reaches
	// the listener; no plain HTTP request may.
	var reqs atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reqs.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	_ = srv.Listener.Close()
	srv.Listener = l
	srv.Start()
	t.Cleanup(srv.Close)

	ref, err := name.ParseReference(l.Addr().String()+"/private/image:latest", name.Insecure)
	require.NoError(t, err)
	kc := registryKeychainFor(ref.Context().RegistryStr())
	_, err = remote.Get(ref, append(newRegistryOptions(kc), remote.WithContext(t.Context()))...)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "loopback address")
	assert.Zero(t, reqs.Load(), "the registry received a request over plain HTTP")
}

// registryKeychainFor resolves registry to a basic credential.
func registryKeychainFor(registry string) authn.Keychain {
	return registryKeychain{registry: registry, auth: &authn.Basic{Username: "u", Password: "p"}}
}

// TestNewProviderStoreEntrypointContext makes a provider store whose
// entrypoint is on a registry only a stalled Docker credential helper
// covers: the entrypoint read runs under Configure's context, so the store
// returns at that context's deadline and the helper no longer runs.
func TestNewProviderStoreEntrypointContext(t *testing.T) {
	const host = "123456789012.dkr.ecr.us-east-1.amazonaws.com"
	pid := dockerauthtest.StallingHelper(t, host)
	t.Setenv("IMAGETEST_ENTRYPOINT_REF", host+"/imagetest/entrypoint:latest")
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := newProviderStore(ctx, name.Repository{}, providerKeychain(authn.NewMultiKeychain()))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("newProviderStore() = %v, want the context's deadline", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("newProviderStore() returned after %s, want soon after its 500ms deadline", elapsed)
	}
	if p, running := dockerauthtest.StillRunning(t, pid); running {
		t.Errorf("the credential helper (pid %d) still runs after the store returned", p)
	}
}

// TestRegistryTransportTokenRedirectKeepsBody sends an OAuth token POST,
// refresh token in its body, through the shared registry transport to a
// token endpoint that answers with a 307 to another authority. net/http
// would resend the body there; the transport must refuse the redirect
// first. go-containerregistry's own realm redirect check lets such a
// redirect through to another public HTTPS host, so it is no guard here.
func TestRegistryTransportTokenRedirectKeepsBody(t *testing.T) {
	const refresh = "synthetic-refresh-token-a1b2c3"
	var leaked atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if b, _ := io.ReadAll(r.Body); strings.Contains(string(b), refresh) {
			leaked.Add(1)
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(other.Close)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/token", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(srv.Close)

	client := &http.Client{Transport: registryTransport}
	resp, err := client.Post(srv.URL+"/token", "application/x-www-form-urlencoded",
		strings.NewReader("grant_type=refresh_token&refresh_token="+refresh))
	if err == nil {
		_ = resp.Body.Close()
	}
	require.Error(t, err)
	assert.Contains(t, err.Error(), "resend the request's body")
	assert.Zero(t, leaked.Load(), "the refresh token followed the redirect to another authority")
}

// TestRegistryOptionsWithholdSignedErrorBody reads, through the shared
// registry options, a manifest the registry redirects to a signed object
// store URL, whose error body repeats the URL's signature. The provider's
// error must not quote it.
func TestRegistryOptionsWithholdSignedErrorBody(t *testing.T) {
	const sig = "synthetic-signature-d4e5f6"
	var storeHits atomic.Int32
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		storeHits.Add(1)
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, "<Error><Code>AccessDenied</Code><Resource>"+r.URL.Path+"?"+r.URL.RawQuery+"</Resource></Error>")
	}))
	t.Cleanup(store.Close)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/" {
			return
		}
		http.Redirect(w, r, store.URL+"/bucket/manifest?X-Amz-Signature="+sig, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(srv.Close)

	ref, err := name.ParseReference(strings.TrimPrefix(srv.URL, "http://") + "/private/image:latest")
	require.NoError(t, err)
	_, err = remote.Get(ref, append(newRegistryOptions(authn.NewMultiKeychain()), remote.WithContext(t.Context()))...)
	require.Error(t, err)
	assert.NotZero(t, storeHits.Load(), "the redirect never reached the object store")
	assert.Contains(t, err.Error(), "403", "the caller should get the object store's status")
	assert.NotContains(t, err.Error(), sig)
}

// TestRegistryOptionsLargeManifest reads, through the shared registry
// options, an index over the 4 MiB an ssh load caps manifests at: the
// provider's own reads take any size go-containerregistry accepts.
func TestRegistryOptionsLargeManifest(t *testing.T) {
	idx := `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[],"annotations":{"pad":"` + strings.Repeat("x", 5<<20) + `"}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/" {
			return
		}
		w.Header().Set("Content-Type", "application/vnd.oci.image.index.v1+json")
		_, _ = io.WriteString(w, idx)
	}))
	t.Cleanup(srv.Close)

	ref, err := name.ParseReference(strings.TrimPrefix(srv.URL, "http://") + "/base:latest")
	require.NoError(t, err)
	desc, err := remote.Get(ref, append(newRegistryOptions(authn.NewMultiKeychain()), remote.WithContext(t.Context()))...)
	require.NoError(t, err)
	assert.Len(t, desc.Manifest, len(idx))
}

// TestEntrypointLayersOutliveConfigure makes a provider store under a
// context it then cancels, as Terraform does when Configure returns, and
// pushes an image with the stored entrypoint layers to another registry,
// which has no copy to mount, so the push uploads them. The stored layers
// themselves read under the ended context; entrypointLayersUnder's read
// under the push's.
func TestEntrypointLayersOutliveConfigure(t *testing.T) {
	quiet := registry.Logger(log.New(io.Discard, "", 0))
	src := httptest.NewServer(registry.New(quiet))
	defer src.Close()
	dst := httptest.NewServer(registry.New(quiet))
	defer dst.Close()

	img, err := mutate.ConfigFile(empty.Image, &v1.ConfigFile{OS: "linux", Architecture: "amd64", RootFS: v1.RootFS{Type: "layers"}})
	require.NoError(t, err)
	img, err = mutate.AppendLayers(img, tarLayer(t, "ko-app/", "ko-app/entrypoint"))
	require.NoError(t, err)
	idx := mutate.AppendManifests(empty.Index, mutate.IndexAddendum{
		Add:      img,
		Platform: &v1.Platform{OS: "linux", Architecture: "amd64"},
	})
	eref, err := name.ParseReference(strings.TrimPrefix(src.URL, "http://") + "/entrypoint:latest")
	require.NoError(t, err)
	require.NoError(t, remote.WriteIndex(eref, idx))
	t.Setenv("IMAGETEST_ENTRYPOINT_REF", eref.String())

	ctx, cancel := context.WithCancel(t.Context())
	store, err := newProviderStore(ctx, name.Repository{}, providerKeychain(authn.NewMultiKeychain()))
	require.NoError(t, err)
	cancel()
	stored := store.entrypointLayers["amd64"]
	require.Len(t, stored, 1)

	push := func(layers []v1.Layer, tag string) error {
		out, err := mutate.AppendLayers(empty.Image, layers...)
		require.NoError(t, err)
		ref, err := name.ParseReference(strings.TrimPrefix(dst.URL, "http://") + "/tests:" + tag)
		require.NoError(t, err)
		return remote.Write(ref, out, append(slices.Clip(store.ropts), remote.WithContext(t.Context()))...)
	}
	require.ErrorIs(t, push(stored, "stored"), context.Canceled, "the stored layers should read under Configure's ended context")
	require.NoError(t, push(entrypointLayersUnder(t.Context(), stored, store.keychain), "under"))
}

// TestEntrypointLayersWithoutTheirIndex is TestEntrypointLayersOutliveConfigure
// with an entrypoint index the source no longer serves once Configure has
// read it: the tag moved on and the registry pruned the old index, or the
// index was pinned by a SHA-512 digest, the only reference it is served
// under. The push to a registry without the layer reads the blob by its
// digest from the descriptor Configure verified, not the index again.
func TestEntrypointLayersWithoutTheirIndex(t *testing.T) {
	for _, tc := range []struct {
		name   string
		sha512 bool
	}{
		{name: "pruned after Configure"},
		{name: "pinned by SHA-512", sha512: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			quiet := registry.Logger(log.New(io.Discard, "", 0))
			reg := registry.New(quiet)
			var pruned atomic.Bool
			img, err := mutate.ConfigFile(empty.Image, &v1.ConfigFile{OS: "linux", Architecture: "amd64", RootFS: v1.RootFS{Type: "layers"}})
			require.NoError(t, err)
			img, err = mutate.AppendLayers(img, tarLayer(t, "ko-app/", "ko-app/entrypoint"))
			require.NoError(t, err)
			idx := mutate.AppendManifests(empty.Index, mutate.IndexAddendum{
				Add:      img,
				Platform: &v1.Platform{OS: "linux", Architecture: "amd64"},
			})
			raw, err := idx.RawManifest()
			require.NoError(t, err)
			d256, err := idx.Digest()
			require.NoError(t, err)
			sum := sha512.Sum512(raw)
			// Set before the source serves anything: its handler reads them.
			idxSHA256, idxSHA512 := d256.String(), "sha512:"+hex.EncodeToString(sum[:])
			src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				p := r.URL.Path
				if r.Method != http.MethodGet && r.Method != http.MethodHead {
					reg.ServeHTTP(w, r)
					return
				}
				switch {
				case tc.sha512 && strings.HasSuffix(p, "/manifests/"+idxSHA512) && !pruned.Load():
					r.URL.Path = strings.TrimSuffix(p, idxSHA512) + "hidden"
				case strings.HasSuffix(p, "/manifests/hidden"), (tc.sha512 || pruned.Load()) && strings.HasSuffix(p, "/manifests/"+idxSHA256),
					pruned.Load() && strings.HasSuffix(p, "/manifests/"+idxSHA512), pruned.Load() && strings.HasSuffix(p, "/manifests/latest"):
					w.WriteHeader(http.StatusNotFound)
					return
				}
				reg.ServeHTTP(w, r)
			}))
			defer src.Close()
			dst := httptest.NewServer(registry.New(quiet))
			defer dst.Close()

			repo, err := name.NewRepository(strings.TrimPrefix(src.URL, "http://") + "/entrypoint")
			require.NoError(t, err)
			ref := repo.Tag("latest").String()
			if tc.sha512 {
				require.NoError(t, remote.WriteIndex(repo.Tag("hidden"), idx))
				ref = repo.Digest(idxSHA512).String()
			} else {
				require.NoError(t, remote.WriteIndex(repo.Tag("latest"), idx))
			}
			t.Setenv("IMAGETEST_ENTRYPOINT_REF", ref)

			ctx, cancel := context.WithCancel(t.Context())
			store, err := newProviderStore(ctx, name.Repository{}, providerKeychain(authn.NewMultiKeychain()))
			require.NoError(t, err)
			cancel()
			stored := store.entrypointLayers["amd64"]
			require.Len(t, stored, 1)
			pruned.Store(true)

			out, err := mutate.AppendLayers(empty.Image, entrypointLayersUnder(t.Context(), stored, store.keychain)...)
			require.NoError(t, err)
			dref, err := name.ParseReference(strings.TrimPrefix(dst.URL, "http://") + "/tests:pruned")
			require.NoError(t, err)
			require.NoError(t, remote.Write(dref, out, append(slices.Clip(store.ropts), remote.WithContext(t.Context()))...))
		})
	}
}

// rawManifest is a manifest to remote.Put as its bytes.
type rawManifest struct {
	raw []byte
	mt  types.MediaType
}

func (m rawManifest) RawManifest() ([]byte, error)        { return m.raw, nil }
func (m rawManifest) MediaType() (types.MediaType, error) { return m.mt, nil }

// TestEntrypointLayersDescriptorData is TestEntrypointLayersOutliveConfigure
// with an entrypoint layer the source registry doesn't serve as a blob: its
// manifest descriptor carries its bytes inline (data), or lists a URL that
// serves them (urls). Configure reads the layer from its descriptor, so the
// push after Configure must too, rather than fail on the blob by digest.
// The index carries the child manifest inline, and the registry doesn't
// serve the child by digest; after Configure it stops serving the index as
// well, so the push must read neither.
func TestEntrypointLayersDescriptorData(t *testing.T) {
	const user, pass = "puller", "synthetic-password"
	for _, tc := range []struct {
		name    string
		foreign bool
		// sameOrigin puts the URL on the entrypoint's registry, which
		// serves it only with the registry's credentials.
		sameOrigin bool
		// After Configure, the registry is down (every request, its /v2/
		// handshake too, gets a 503), or serves the blob as a 200 with a
		// short error document and its Content-Length: either way the
		// push reads the layer from its foreign URL.
		srcDown, shortBlob bool
		// nondistributable gives the layer a non-distributable media type,
		// which a push doesn't upload: the pushed manifest must keep the
		// layer's urls for a reader to get it.
		nondistributable bool
		// urlFlaky has the same-origin URL answer its first authenticated
		// GET after Configure with a 503, while the registry's blob stays
		// unavailable: the fallback read must be retried, with the
		// registry's credentials, for the push to succeed.
		urlFlaky bool
	}{
		{name: "inline data"},
		{name: "foreign URL", foreign: true},
		{name: "URL on the registry's origin", foreign: true, sameOrigin: true},
		{name: "URL on the registry's origin with a transient error", foreign: true, sameOrigin: true, urlFlaky: true},
		{name: "foreign URL with the registry down", foreign: true, srcDown: true},
		{name: "foreign URL with a short registry blob", foreign: true, shortBlob: true},
		{name: "non-distributable layer", foreign: true, nondistributable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			quiet := registry.Logger(log.New(io.Discard, "", 0))
			var hidden, hiddenManifest atomic.Pointer[string]
			hidden.Store(new(string))
			hiddenManifest.Store(new(string))
			var pruned, down, short, flaky, flaked atomic.Bool
			reg := registry.New(quiet)
			var data []byte
			// The registry, private: every request needs its credentials.
			src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if down.Load() {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				if u, p, ok := r.BasicAuth(); !ok || u != user || p != pass {
					w.Header().Set("WWW-Authenticate", `Basic realm="entrypoint"`)
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				if r.URL.Path == "/layer" {
					if flaky.CompareAndSwap(true, false) {
						flaked.Store(true)
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					_, _ = w.Write(data)
					return
				}
				if h := *hidden.Load(); h != "" && strings.HasSuffix(r.URL.Path, "/blobs/"+h) {
					if short.Load() {
						_, _ = w.Write([]byte("gateway error"))
						return
					}
					w.WriteHeader(http.StatusNotFound)
					return
				}
				// The child manifest is served only inside the index, and
				// the index only until Configure has read it.
				if h := *hiddenManifest.Load(); h != "" && strings.HasSuffix(r.URL.Path, "/manifests/"+h) ||
					pruned.Load() && strings.Contains(r.URL.Path, "/manifests/") {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				reg.ServeHTTP(w, r)
			}))
			defer src.Close()
			dst := httptest.NewServer(registry.New(quiet))
			defer dst.Close()

			img, err := mutate.ConfigFile(empty.Image, &v1.ConfigFile{OS: "linux", Architecture: "amd64", RootFS: v1.RootFS{Type: "layers"}})
			require.NoError(t, err)
			img, err = mutate.AppendLayers(img, tarLayer(t, "ko-app/", "ko-app/entrypoint"))
			require.NoError(t, err)
			// localhost, not 127.0.0.1: go-containerregistry, and the
			// provider after it, refuse a loopback IP address as a foreign
			// layer URL's host, and a URL on the registry's origin must
			// name the same host.
			srcHost := strings.Replace(strings.TrimPrefix(src.URL, "http://"), "127.0.0.1", "localhost", 1)
			repo, err := name.NewRepository(srcHost + "/entrypoint")
			require.NoError(t, err)
			srcAuth := remote.WithAuth(&authn.Basic{Username: user, Password: pass})
			require.NoError(t, remote.Write(repo.Tag("blobs"), img, srcAuth))

			m, err := img.Manifest()
			require.NoError(t, err)
			ls, err := img.Layers()
			require.NoError(t, err)
			rc, err := ls[0].Compressed()
			require.NoError(t, err)
			data, err = io.ReadAll(rc)
			require.NoError(t, err)
			require.NoError(t, rc.Close())
			switch {
			case tc.sameOrigin:
				m.Layers[0].URLs = []string{"http://" + srcHost + "/layer?sig=synthetic"}
			case tc.foreign:
				// Another origin gets none of the registry's credentials.
				fs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Header.Get("Authorization") != "" {
						t.Errorf("the foreign URL's origin got an Authorization header")
					}
					_, _ = w.Write(data)
				}))
				defer fs.Close()
				m.Layers[0].URLs = []string{strings.Replace(fs.URL, "127.0.0.1", "localhost", 1) + "/layer?sig=synthetic"}
			default:
				m.Layers[0].Data = data
			}
			if tc.nondistributable {
				m.Layers[0].MediaType = types.OCIRestrictedLayer
			}
			raw, err := json.Marshal(m)
			require.NoError(t, err)
			mdigest, msize, err := v1.SHA256(bytes.NewReader(raw))
			require.NoError(t, err)
			require.NoError(t, remote.Put(repo.Digest(mdigest.String()), rawManifest{raw, types.OCIManifestSchema1}, srcAuth))
			idx, err := json.Marshal(v1.IndexManifest{
				SchemaVersion: 2,
				MediaType:     types.OCIImageIndex,
				Manifests: []v1.Descriptor{{
					MediaType: types.OCIManifestSchema1, Digest: mdigest, Size: msize, Data: raw,
					Platform: &v1.Platform{OS: "linux", Architecture: "amd64"},
				}},
			})
			require.NoError(t, err)
			require.NoError(t, remote.Put(repo.Tag("latest"), rawManifest{idx, types.OCIImageIndex}, srcAuth))
			h := m.Layers[0].Digest.String()
			hidden.Store(&h)
			md := mdigest.String()
			hiddenManifest.Store(&md)
			t.Setenv("IMAGETEST_ENTRYPOINT_REF", repo.Tag("latest").String())

			ctx, cancel := context.WithCancel(t.Context())
			store, err := newProviderStore(ctx, name.Repository{}, staticKeychain{srcHost: &authn.Basic{Username: user, Password: pass}})
			require.NoError(t, err)
			cancel()
			stored := store.entrypointLayers["amd64"]
			require.Len(t, stored, 1)
			require.IsType(t, &entrypointLayer{}, stored[0], "the stored layer should be a remote one, which entrypointLayersUnder reopens")
			pruned.Store(true)
			down.Store(tc.srcDown)
			short.Store(tc.shortBlob)
			flaky.Store(tc.urlFlaky)

			out, err := mutate.AppendLayers(empty.Image, entrypointLayersUnder(t.Context(), stored, store.keychain)...)
			require.NoError(t, err)
			ref, err := name.ParseReference(strings.TrimPrefix(dst.URL, "http://") + "/tests:data")
			require.NoError(t, err)
			require.NoError(t, remote.Write(ref, out, append(slices.Clip(store.ropts), remote.WithContext(t.Context()))...))
			if tc.urlFlaky {
				require.True(t, flaked.Load(), "the same-origin URL never answered with its 503")
			}

			// The pushed manifest keeps the layer's descriptor, its data
			// included, and a reader gets the layer from it. Only a
			// non-distributable layer, which isn't uploaded, keeps its urls:
			// a distributable one's bytes were copied, and its urls, signed
			// for the entrypoint's storage, must not reach the destination.
			pushed, err := remote.Image(ref, remote.WithContext(t.Context()))
			require.NoError(t, err)
			pm, err := pushed.Manifest()
			require.NoError(t, err)
			require.Len(t, pm.Layers, 1)
			want, gotDesc := m.Layers[0], pm.Layers[0]
			assert.Equal(t, want.MediaType, gotDesc.MediaType)
			assert.Equal(t, want.Size, gotDesc.Size)
			assert.Equal(t, want.Digest, gotDesc.Digest)
			assert.Equal(t, want.Data, gotDesc.Data)
			if tc.nondistributable {
				assert.Equal(t, want.URLs, gotDesc.URLs)
			} else {
				assert.Empty(t, gotDesc.URLs)
				rawPushed, err := pushed.RawManifest()
				require.NoError(t, err)
				assert.NotContains(t, string(rawPushed), "sig=synthetic", "the destination manifest carries the source's signed URL")
			}
			pls, err := pushed.Layers()
			require.NoError(t, err)
			prc, err := pls[0].Compressed()
			require.NoError(t, err)
			got, err := io.ReadAll(prc)
			require.NoError(t, err)
			require.NoError(t, prc.Close())
			assert.Equal(t, data, got)
		})
	}
}

// staticKeychain gives each registry, by host, its authenticator, and
// every other one none.
type staticKeychain map[string]authn.Authenticator

func (k staticKeychain) Resolve(r authn.Resource) (authn.Authenticator, error) {
	if a, ok := k[r.RegistryStr()]; ok {
		return a, nil
	}
	return authn.Anonymous, nil
}

// TestContextLayerHoldsTheRegistryBlobToItsSize has the registry serve an
// entrypoint layer's blob chunked, with no Content-Length, and keep going
// past the descriptor's size: the read must fail there, not stream on.
func TestContextLayerHoldsTheRegistryBlobToItsSize(t *testing.T) {
	data := []byte("entrypoint layer bytes")
	d, size, err := v1.SHA256(bytes.NewReader(data))
	require.NoError(t, err)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/blobs/") {
			return
		}
		f := http.NewResponseController(w)
		_, _ = w.Write(data)
		_ = f.Flush()
		for range 64 {
			if _, err := w.Write(bytes.Repeat([]byte("x"), 1024)); err != nil {
				return
			}
			_ = f.Flush()
		}
	}))
	defer srv.Close()
	repo, err := name.NewRepository(strings.TrimPrefix(srv.URL, "http://") + "/entrypoint")
	require.NoError(t, err)
	l := &contextLayer{
		repo: repo,
		desc: v1.Descriptor{MediaType: types.OCILayer, Digest: d, Size: size},
		ctx:  t.Context(),
		kc:   authn.NewMultiKeychain(),
	}
	rc, err := l.openBlob()
	require.NoError(t, err)
	defer rc.Close()
	got, err := io.ReadAll(rc)
	require.ErrorContains(t, err, "the registry served over")
	assert.LessOrEqual(t, int64(len(got)), size+1)
}

// TestContextLayerRetriesATransientRegistryError has the registry answer
// an entrypoint layer's blob with a 503 once: the read is retried, as
// go-containerregistry retries it, and gets the blob.
func TestContextLayerRetriesATransientRegistryError(t *testing.T) {
	data := []byte("entrypoint layer bytes")
	d, size, err := v1.SHA256(bytes.NewReader(data))
	require.NoError(t, err)
	var failed atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/blobs/") {
			return
		}
		if !failed.Swap(true) {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write(data)
	}))
	defer srv.Close()
	repo, err := name.NewRepository(strings.TrimPrefix(srv.URL, "http://") + "/entrypoint")
	require.NoError(t, err)
	l := &contextLayer{
		repo: repo,
		desc: v1.Descriptor{MediaType: types.OCILayer, Digest: d, Size: size},
		ctx:  t.Context(),
		kc:   authn.NewMultiKeychain(),
	}
	rc, err := l.openBlob()
	require.NoError(t, err)
	defer rc.Close()
	got, err := io.ReadAll(rc)
	require.NoError(t, err)
	assert.Equal(t, data, got)
	assert.True(t, failed.Load(), "the registry never answered with its 503")
}

// redirectingTransport answers a request to from with a redirect to to,
// and one to to's host with status and reason, and records every request.
type redirectingTransport struct {
	from, to       string
	status         int
	reason         string
	mu             sync.Mutex
	requestedHosts []string
}

func (rt *redirectingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	rt.mu.Lock()
	rt.requestedHosts = append(rt.requestedHosts, r.URL.Host)
	rt.mu.Unlock()
	resp := &http.Response{Request: r, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("")), ContentLength: 0}
	if r.URL.Host == rt.from {
		resp.StatusCode, resp.Status = http.StatusFound, "302 Found"
		resp.Header.Set("Location", rt.to)
		return resp, nil
	}
	resp.StatusCode, resp.Status = rt.status, fmt.Sprintf("%d %s", rt.status, rt.reason)
	return resp, nil
}

// TestContextLayerRegistryBlobRedirects has the entrypoint's registry
// redirect a blob read: to a private address on another host the read
// stops before any request reaches it, as go-containerregistry's fetcher
// stops it; to storage that answers with an error, the error leaves out
// the storage's reason phrase, which may carry the signed URL's secret.
func TestContextLayerRegistryBlobRedirects(t *testing.T) {
	const secret = "synthetic-signature"
	data := []byte("entrypoint layer bytes")
	d, size, err := v1.SHA256(bytes.NewReader(data))
	require.NoError(t, err)
	repo, err := name.NewRepository("registry.example/entrypoint")
	require.NoError(t, err)
	l := &contextLayer{repo: repo, desc: v1.Descriptor{MediaType: types.OCILayer, Digest: d, Size: size}, ctx: t.Context()}
	for _, tc := range []struct {
		name, to, reason string
		reached          bool
		wantErr          string
	}{
		{name: "private IP on another host", to: "https://10.1.2.3/blob", wantErr: "private, loopback, link-local or unspecified"},
		{name: "link-local IP on another host", to: "https://169.254.169.254/latest", wantErr: "private, loopback, link-local or unspecified"},
		{name: "legacy IPv4 form on another host", to: "https://0x7f.1/blob", wantErr: "not a valid name or IP address"},
		{name: "storage error with a reason phrase", to: "https://storage.example/blob?sig=" + secret, reason: "denied sig=" + secret, reached: true, wantErr: "403 Forbidden"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := &redirectingTransport{from: "registry.example", to: tc.to, status: http.StatusForbidden, reason: tc.reason}
			rc, err := l.openRegistryBlob(rt)
			if rc != nil {
				_ = rc.Close()
			}
			require.ErrorContains(t, err, tc.wantErr)
			assert.NotContains(t, err.Error(), secret)
			u, perr := url.Parse(tc.to)
			require.NoError(t, perr)
			assert.Equal(t, tc.reached, slices.Contains(rt.requestedHosts, u.Host), "requests: %v", rt.requestedHosts)
		})
	}
}

// TestCheckForeignURL covers the foreign layer URLs a stored entrypoint
// layer may read, as go-containerregistry's own check allows them.
func TestCheckForeignURL(t *testing.T) {
	for _, tc := range []struct {
		url      string
		insecure bool
		ok       bool
	}{
		{url: "https://layers.example/blob", ok: true},
		{url: "http://layers.example/blob"},
		{url: "http://localhost:5000/blob", insecure: true, ok: true},
		{url: "ftp://layers.example/blob"},
		{url: "https://127.0.0.1/blob"},
		{url: "https://[::ffff:10.0.0.1]/blob"},
		{url: "https://169.254.169.254/latest"},
		{url: "https://[fe80::1%25eth0]/blob"},
		{url: "https://0.0.0.0/blob"},
		{url: "https://0x7f.1/blob"},
		{url: "https://2130706433/blob"},
		{url: "https://１２７.０.０.１/blob"},
		{url: "https://8.8.8.8/blob", ok: true},
	} {
		u, err := url.Parse(tc.url)
		require.NoError(t, err)
		err = checkForeignURL(u, tc.insecure)
		if tc.ok {
			require.NoError(t, err, tc.url)
		} else {
			require.Error(t, err, tc.url)
		}
	}
}

// TestOpenForeignLayerVerifies refuses a foreign layer URL's bytes that
// don't match the descriptor, and keeps the URL's query out of the error.
func TestOpenForeignLayerVerifies(t *testing.T) {
	want := []byte("layer bytes")
	d := v1.Descriptor{Size: int64(len(want))}
	var err error
	d.Digest, _, err = v1.SHA256(bytes.NewReader(want))
	require.NoError(t, err)
	for _, tc := range []struct {
		name string
		body string
		code int
		ok   bool
	}{
		{name: "match", body: string(want), code: http.StatusOK, ok: true},
		{name: "other bytes", body: "layer bytez", code: http.StatusOK},
		{name: "short", body: "layer", code: http.StatusOK},
		{name: "long", body: string(want) + "!", code: http.StatusOK},
		{name: "not found", body: "sig=synthetic", code: http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.code)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer fs.Close()
			u := strings.Replace(fs.URL, "127.0.0.1", "localhost", 1) + "/layer?sig=synthetic"
			rc, err := openForeignLayer(t.Context(), registryTransport, u, d, true)
			if err == nil {
				_, err = io.ReadAll(rc)
				require.NoError(t, rc.Close())
			}
			if tc.ok {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			require.NotContains(t, err.Error(), "synthetic")
		})
	}
}

// TestMutateRefusedTokenRedirectRedacted bundles through the shared
// registry options from a registry whose OAuth token service redirects the
// refresh-token POST to another HTTPS origin with a signed query. The
// transport refuses that redirect before dialing it (other.example doesn't
// resolve, so a dial would fail differently), and net/http's error quotes
// the destination whole; the error bundler.Mutate returns must not carry
// its signature.
func TestMutateRefusedTokenRedirectRedacted(t *testing.T) {
	const sig = "synthetic-signature-g7h8i9"
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			http.Redirect(w, r, "https://other.example/token?sig="+sig, http.StatusTemporaryRedirect)
			return
		}
		w.Header().Set("WWW-Authenticate", `Bearer realm="`+srv.URL+`/token",service="test"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)

	host := strings.TrimPrefix(srv.URL, "http://")
	kc := registryKeychain{registry: host, auth: authn.FromConfig(authn.AuthConfig{IdentityToken: "synthetic-refresh-token"})}
	base, err := name.ParseReference(host + "/base:latest")
	require.NoError(t, err)
	target, err := name.NewRepository(host + "/tests")
	require.NoError(t, err)
	_, err = bundler.Mutate(t.Context(), base, target, bundler.MutateOpts{RemoteOptions: newRegistryOptions(kc)})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "resend the request's body", "the transport should refuse the token redirect")
	assert.Contains(t, err.Error(), "other.example/token?REDACTED")
	assert.NotContains(t, err.Error(), sig)
}

// TestRegistryOptionsWithholdSignedUploadError pushes, through the shared
// registry options, to a registry whose upload initiation answers with a
// signed upload Location, where the upload fails with a body that repeats
// the signed query: a 403 to the PATCH, and statuses the client doesn't
// accept for the commit PUT, a 200 from a storage gateway and a 302 with
// no Location. The provider's error keeps the status and any registry
// error code, and drops the signature.
func TestRegistryOptionsWithholdSignedUploadError(t *testing.T) {
	const sig = "synthetic-signature-j1k2l3"
	for _, tc := range []struct {
		name        string
		patchStatus int
		putStatus   int
		want        string
		commitPath  string // the commit PUT's path, which the PATCH's Location names
		// redirect, when set, is where the commit PUT's 3xx sends it, with
		// the signature in its query; that GET answers 200.
		redirect string
	}{
		{"patch 403", http.StatusForbidden, 0, "DENIED", "", ""},
		{"commit 200", http.StatusAccepted, http.StatusOK, "200", "", ""},
		{"commit 202", http.StatusAccepted, http.StatusAccepted, "202", "", ""},
		{"commit 302 without Location", http.StatusAccepted, http.StatusFound, "302", "", ""},
		// A registry picks the commit's Location, a manifest-shaped one
		// too; the bodyless commit PUT is still no manifest PUT.
		{"manifest-shaped commit 200", http.StatusAccepted, http.StatusOK, "200", "/v2/tests/manifests/upload", ""},
		{"manifest-shaped commit 202", http.StatusAccepted, http.StatusAccepted, "202", "/v2/tests/manifests/upload", ""},
		// A 302 or 303 turns the commit into a GET, whose 200 is still not
		// the PUT's 201.
		{"commit 302 to a signed GET", http.StatusAccepted, http.StatusFound, "200", "", "/status/u"},
		{"commit 303 to a signed GET", http.StatusAccepted, http.StatusSeeOther, "200", "", "/status/u"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			commitPath := tc.commitPath
			if commitPath == "" {
				commitPath = "/upload/u"
			}
			echo := func(w http.ResponseWriter, r *http.Request, status int) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				if status == http.StatusForbidden {
					_, _ = io.WriteString(w, `{"errors":[{"code":"DENIED","message":"denied: `+r.URL.RawQuery+`"}]}`)
					return
				}
				_, _ = io.WriteString(w, `{"error":"unexpected","signature":"`+r.URL.Query().Get("X-Amz-Signature")+`"}`)
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/v2/":
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/blobs/uploads/"):
					w.Header().Set("Location", "/upload/u?X-Amz-Signature="+sig)
					w.WriteHeader(http.StatusAccepted)
				case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/upload/"):
					_, _ = io.Copy(io.Discard, r.Body)
					if tc.patchStatus != http.StatusAccepted {
						echo(w, r, tc.patchStatus)
						return
					}
					w.Header().Set("Location", commitPath+"?X-Amz-Signature="+sig)
					w.WriteHeader(http.StatusAccepted)
				case r.Method == http.MethodPut && r.URL.Path == commitPath && tc.redirect != "":
					w.Header().Set("Location", tc.redirect+"?X-Amz-Signature="+sig)
					w.WriteHeader(tc.putStatus)
				case r.Method == http.MethodPut && r.URL.Path == commitPath:
					echo(w, r, tc.putStatus)
				case r.Method == http.MethodGet && tc.redirect != "" && r.URL.Path == tc.redirect:
					echo(w, r, http.StatusOK)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(srv.Close)

			ref, err := name.ParseReference(strings.TrimPrefix(srv.URL, "http://") + "/tests:latest")
			require.NoError(t, err)
			img, err := mutate.AppendLayers(empty.Image, tarLayer(t, "a"))
			require.NoError(t, err)
			err = remote.Write(ref, img, append(newRegistryOptions(authn.NewMultiKeychain()), remote.WithContext(t.Context()))...)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.NotContains(t, err.Error(), sig)
		})
	}
}

// TestRegistryOptionsPushUploadRedirect pushes, through the shared registry
// options, to a registry that answers each upload PATCH with a 307 to a
// signed object store URL on another origin, as the distribution spec
// allows. The layer must follow the redirect there (only a token request's
// body is held to its origin), and the push must succeed.
func TestRegistryOptionsPushUploadRedirect(t *testing.T) {
	for _, tc := range []struct {
		name string
		// failFirst has the object store answer the first PATCH 400 with
		// BLOB_UPLOAD_INVALID, a code go-containerregistry restarts the
		// upload on.
		failFirst bool
		// signed has the upload start at a URL with a query, and the
		// registry's 307 to the object store cut its body short.
		signed bool
		// manifestRedirect has the registry answer the manifest PUT with a
		// 307 to a signed object store URL, which accepts it with a 200
		// whose body is cut short.
		manifestRedirect bool
	}{
		{name: "redirected"},
		{name: "a temporary upload error restarts it", failFirst: true},
		{name: "a signed start, its redirect's body cut short", signed: true},
		{name: "a redirected manifest PUT, its 200's body cut short", manifestRedirect: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu       sync.Mutex
				uploaded = map[string][]byte{}
				srv      *httptest.Server
				failed   atomic.Bool
			)
			var manifestStored atomic.Bool
			// The registry requires a credential, which every request to it
			// carries, the original PATCH included; the PATCH the 307 sends
			// to the object store must carry none (the store refuses one).
			cred := &authn.Basic{Username: "imagetest", Password: "synthetic-registry-pass"}
			wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte(cred.Username+":"+cred.Password))
			var authedPatches atomic.Int32
			storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/manifests/") && r.URL.Query().Get("X-Amz-Signature") != "" {
					if _, err := io.ReadAll(r.Body); err != nil {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					manifestStored.Store(true)
					// Promise more body than is sent: reading it fails.
					w.Header().Set("Content-Length", "64")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, "short")
					return
				}
				if r.Method != http.MethodPatch || r.URL.Query().Get("X-Amz-Signature") == "" {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if r.Header.Get("Authorization") != "" {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				b, err := io.ReadAll(r.Body)
				if err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if tc.failFirst && failed.CompareAndSwap(false, true) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, `{"errors":[{"code":"BLOB_UPLOAD_INVALID","message":"upload expired at `+r.URL.String()+`"}]}`)
					return
				}
				id := strings.TrimPrefix(r.URL.Path, "/bucket/")
				mu.Lock()
				uploaded[id] = append(uploaded[id], b...)
				mu.Unlock()
				w.Header().Set("Location", srv.URL+"/upload/"+id)
				w.WriteHeader(http.StatusAccepted)
			}))
			t.Cleanup(storage.Close)
			var next atomic.Int32
			srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != wantAuth {
					w.Header().Set("WWW-Authenticate", `Basic realm="registry"`)
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				switch {
				case r.URL.Path == "/v2/":
				case r.Method == http.MethodHead:
					w.WriteHeader(http.StatusNotFound)
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/blobs/uploads/"):
					loc := fmt.Sprintf("/upload/%d", next.Add(1))
					if tc.signed {
						loc += "?sig=synthetic"
					}
					w.Header().Set("Location", loc)
					w.WriteHeader(http.StatusAccepted)
				case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/upload/"):
					authedPatches.Add(1)
					w.Header().Set("Location", storage.URL+"/bucket/"+strings.TrimPrefix(r.URL.Path, "/upload/")+"?X-Amz-Signature=synthetic")
					if tc.signed {
						// Promise more body than is sent: reading it fails.
						w.Header().Set("Content-Length", "64")
						w.WriteHeader(http.StatusTemporaryRedirect)
						_, _ = io.WriteString(w, "short")
						return
					}
					w.WriteHeader(http.StatusTemporaryRedirect)
				case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/upload/"):
					mu.Lock()
					b := uploaded[strings.TrimPrefix(r.URL.Path, "/upload/")]
					mu.Unlock()
					if got := fmt.Sprintf("sha256:%x", sha256.Sum256(b)); got != r.URL.Query().Get("digest") {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					w.WriteHeader(http.StatusCreated)
				case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/manifests/"):
					if tc.manifestRedirect {
						w.Header().Set("Location", storage.URL+"/manifests/tests?X-Amz-Signature=synthetic")
						w.WriteHeader(http.StatusTemporaryRedirect)
						return
					}
					w.WriteHeader(http.StatusCreated)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(srv.Close)

			ref, err := name.ParseReference(strings.TrimPrefix(srv.URL, "http://") + "/tests:latest")
			require.NoError(t, err)
			img, err := mutate.AppendLayers(empty.Image, tarLayer(t, "a"))
			require.NoError(t, err)
			require.NoError(t, remote.Write(ref, img, append(newRegistryOptions(registryKeychain{registry: ref.Context().RegistryStr(), auth: cred}), remote.WithContext(t.Context()))...))
			mu.Lock()
			defer mu.Unlock()
			assert.Len(t, uploaded, 2, "the layer and config should both reach the object store")
			assert.Positive(t, authedPatches.Load(), "the original PATCH should reach the registry with its credential")
			if tc.failFirst {
				assert.True(t, failed.Load(), "the first upload should have failed and been restarted")
			}
			if tc.manifestRedirect {
				assert.True(t, manifestStored.Load(), "the manifest should follow the redirect to the object store")
			}
		})
	}
}

// TestRegistryOptionsTokenRealmCollisions reads through the shared registry
// options after another registry's /v2/ discovery named, as its Bearer
// realm, a URL an ordinary read later fetches: a second registry's manifest,
// and a foreign layer whose descriptor URL carries service in its query.
// The guard classifies a request by its query, not by any discovery it saw:
// a GET with scope or service gets the token response handling. The test
// checks that the ordinary reads still get their actual bytes through it:
// the manifest, and the foreign layer, whose JSON-free body passes through
// untouched though its URL carries service.
func TestRegistryOptionsTokenRealmCollisions(t *testing.T) {
	quiet := registry.Logger(log.New(io.Discard, "", 0))
	// The other registry never serves the foreign layer below: it is read
	// from its descriptor's URL.
	var foreignBlob atomic.Pointer[string]
	foreignBlob.Store(new(string))
	otherReg := registry.New(quiet)
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h := *foreignBlob.Load(); h != "" && strings.HasSuffix(r.URL.Path, "/blobs/"+h) {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		otherReg.ServeHTTP(w, r)
	}))
	t.Cleanup(other.Close)
	// Realms are named by host: go-containerregistry refuses a realm on a
	// loopback IP literal other than the registry's (validateRealmURL).
	otherURL := localhostURL(other.URL)
	host := strings.TrimPrefix(otherURL, "http://")
	opts := append(newRegistryOptions(authn.NewMultiKeychain()), remote.WithContext(t.Context()))

	const layerBytes = "synthetic-foreign-layer"
	// A real foreign layer too, whose descriptor names it by a URL with both
	// service and scope in its query, as a token GET has.
	foreign := tarLayer(t, "base/", "base/file")
	foreignDigest, err := foreign.Digest()
	require.NoError(t, err)
	fd := foreignDigest.String()
	foreignBlob.Store(&fd)
	frc, err := foreign.Compressed()
	require.NoError(t, err)
	foreignBytes, err := io.ReadAll(frc)
	require.NoError(t, err)
	require.NoError(t, frc.Close())
	// OCI uncompressed nondistributable layers too, plain tars whose first
	// entry's name starts with '{', so their bodies start like a JSON
	// object: a small one, one over the token response limit, and one over
	// it whose first entry's name, {}, is a whole JSON object, which the
	// tar header's NUL padding follows.
	brace := map[string][]byte{
		"/brace-small.tar": rawTar(t, "{file", []byte("x")),
		"/brace-large.tar": rawTar(t, "{metadata", bytes.Repeat([]byte("y"), 2<<20)),
		"/brace-empty.tar": rawTar(t, "{}", bytes.Repeat([]byte("z"), 2<<20)),
	}
	layers := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/foreign.tar.gz" {
			_, _ = w.Write(foreignBytes)
			return
		}
		if b, ok := brace[r.URL.Path]; ok {
			_, _ = w.Write(b)
			return
		}
		_, _ = io.WriteString(w, layerBytes)
	}))
	t.Cleanup(layers.Close)
	layersURL := localhostURL(layers.URL)
	layerURL := layersURL + "/base.tar.gz?service=registry"
	foreignURL := layersURL + "/foreign.tar.gz?service=registry&scope=blob.read"

	img, err := mutate.ConfigFile(empty.Image, &v1.ConfigFile{OS: "linux", Architecture: "amd64"})
	require.NoError(t, err)
	oref, err := name.ParseReference(host + "/b:latest")
	require.NoError(t, err)
	require.NoError(t, remote.Write(oref, img, opts...))
	manifestURL := otherURL + "/v2/b/manifests/latest"

	// A registry whose discovery names each URL as its realm, in turn.
	var realm atomic.Pointer[string]
	hostile := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="`+*realm.Load()+`",service="registry"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(hostile.Close)
	href, err := name.ParseReference(strings.TrimPrefix(hostile.URL, "http://") + "/a:latest")
	require.NoError(t, err)
	for _, u := range []string{manifestURL, layersURL + "/base.tar.gz", layersURL + "/foreign.tar.gz", layersURL + "/brace-small.tar", layersURL + "/brace-large.tar", layersURL + "/brace-empty.tar"} {
		realm.Store(&u)
		_, err := remote.Get(href, opts...)
		require.Error(t, err, "the hostile registry's exchange at %s should reach the realm and fail", u)
	}

	// The image with the foreign layer, its blob on no registry: the pull reads
	// it from its descriptor's URL, whose query carries service, so the guard
	// classifies the GET as a token exchange; the layer's actual bytes must
	// still pass through it.
	fimg, err := mutate.Append(img, mutate.Addendum{Layer: foreign, URLs: []string{foreignURL}, MediaType: types.DockerForeignLayer})
	require.NoError(t, err)
	fref, err := name.ParseReference(host + "/f:latest")
	require.NoError(t, err)
	require.NoError(t, remote.Write(fref, fimg, opts...))
	fgot, err := remote.Image(fref, opts...)
	require.NoError(t, err)
	fl, err := fgot.LayerByDigest(foreignDigest)
	require.NoError(t, err)
	flrc, err := fl.Compressed()
	require.NoError(t, err)
	fread, err := io.ReadAll(flrc)
	require.NoError(t, err, "the foreign layer read from its URL should pass its digest check")
	require.NoError(t, flrc.Close())
	assert.Equal(t, foreignBytes, fread, "the foreign layer should keep its body")

	for path, b := range brace {
		bl := static.NewLayer(b, types.OCIUncompressedRestrictedLayer)
		bd, err := bl.Digest()
		require.NoError(t, err)
		bds := bd.String()
		foreignBlob.Store(&bds)
		bimg, err := mutate.Append(img, mutate.Addendum{Layer: bl, URLs: []string{layersURL + path + "?service=registry&scope=blob.read"}, MediaType: types.OCIUncompressedRestrictedLayer})
		require.NoError(t, err)
		bref, err := name.ParseReference(host + "/brace:" + strings.Trim(strings.TrimSuffix(path, ".tar"), "/"))
		require.NoError(t, err)
		require.NoError(t, remote.Write(bref, bimg, opts...))
		bgot, err := remote.Image(bref, opts...)
		require.NoError(t, err)
		bgl, err := bgot.LayerByDigest(bd)
		require.NoError(t, err)
		brc, err := bgl.Compressed()
		require.NoError(t, err)
		bread, err := io.ReadAll(brc)
		require.NoError(t, err, "the uncompressed layer %s read from its URL should pass its digest check", path)
		require.NoError(t, brc.Close())
		assert.Equal(t, b, bread, "the uncompressed layer %s should keep its body", path)
	}

	got, err := remote.Image(oref, opts...)
	require.NoError(t, err, "the other registry's manifest should keep its body")
	_, err = got.Manifest()
	require.NoError(t, err)

	resp, err := (&http.Client{Transport: registryTransport}).Get(layerURL)
	require.NoError(t, err)
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, layerBytes, string(b), "the foreign layer should keep its body")
}

// rawTar is an uncompressed tar of one file, name, holding body.
func rawTar(t *testing.T, name string, body []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}))
	_, err := tw.Write(body)
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	return buf.Bytes()
}

// localhostURL names u, an httptest server's URL, by localhost rather than
// its loopback IP literal.
func localhostURL(u string) string { return strings.Replace(u, "127.0.0.1", "localhost", 1) }

// TestRegistryOptionsDiscoveryManyRealms reads, through the shared registry
// options, from a registry whose /v2/ discovery carries 65 Bearer
// challenges with distinct realms. go-containerregistry answers the first,
// whose token service fails with a body that repeats a refresh token; the
// provider's error must not quote it, however many realms the discovery
// named.
func TestRegistryOptionsDiscoveryManyRealms(t *testing.T) {
	const refresh = "synthetic-refresh-token-m4n5o6"
	tokens := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"errors":[{"code":"UNAUTHORIZED","message":"refresh token `+refresh+` expired"}],"refresh_token":"`+refresh+`"}`)
	}))
	t.Cleanup(tokens.Close)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for i := range 65 {
			w.Header().Add("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/token/%d",service="registry"`, localhostURL(tokens.URL), i))
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)

	ref, err := name.ParseReference(strings.TrimPrefix(srv.URL, "http://") + "/a:latest")
	require.NoError(t, err)
	_, err = remote.Get(ref, append(newRegistryOptions(authn.NewMultiKeychain()), remote.WithContext(t.Context()))...)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "UNAUTHORIZED")
	assert.NotContains(t, err.Error(), refresh)
}
