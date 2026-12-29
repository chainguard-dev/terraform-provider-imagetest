package provider

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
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
	"github.com/google/go-containerregistry/pkg/v1/tarball"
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
		Add:        img,
		Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "amd64"}},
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
	require.NoError(t, push(entrypointLayersUnder(t.Context(), stored, store.ropts), "under"))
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
// signed upload Location, where the upload is refused with an error body
// that repeats the signed query. The provider's error keeps the registry's
// error code and drops the signature.
func TestRegistryOptionsWithholdSignedUploadError(t *testing.T) {
	const sig = "synthetic-signature-j1k2l3"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v2/":
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/blobs/uploads/"):
			w.Header().Set("Location", "/upload/u?X-Amz-Signature="+sig)
			w.WriteHeader(http.StatusAccepted)
		case strings.HasPrefix(r.URL.Path, "/upload/"):
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"errors":[{"code":"DENIED","message":"denied: `+r.URL.RawQuery+`"}]}`)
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
	assert.Contains(t, err.Error(), "DENIED")
	assert.NotContains(t, err.Error(), sig)
}
