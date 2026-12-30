package provider

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/google"
	"golang.org/x/oauth2"
)

// fakeGcloud writes a gcloud stand-in that runs script, and returns its
// path.
func fakeGcloud(t *testing.T, script string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "gcloud")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestGcloudTokenSourceTimeout stalls gcloud, as a hung
// `gcloud config config-helper` does, and checks that each run, the first
// and a later one, ends at the source's timeout.
func TestGcloudTokenSourceTimeout(t *testing.T) {
	ts := gcloudTokenSource{ctx: t.Context(), bin: fakeGcloud(t, "exec sleep 60"), timeout: 200 * time.Millisecond}
	for i := range 2 {
		start := time.Now()
		if _, err := ts.Token(); err == nil {
			t.Fatalf("run %d: Token() = nil error, want the timeout", i)
		}
		if took := time.Since(start); took > 5*time.Second {
			t.Errorf("run %d: Token() took %v, past its 200ms timeout", i, took)
		}
	}
}

func TestGcloudTokenSourceToken(t *testing.T) {
	ts := gcloudTokenSource{
		ctx:     t.Context(),
		bin:     fakeGcloud(t, `echo '{"credential":{"access_token":"tok","token_expiry":"2030-01-02T03:04:05Z"}}'`),
		timeout: time.Minute,
	}
	tok, err := ts.Token()
	if err != nil {
		t.Fatalf("Token() = %v", err)
	}
	if tok.AccessToken != "tok" || !tok.Expiry.Equal(time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)) {
		t.Errorf("Token() = %+v, want tok expiring 2030-01-02T03:04:05Z", tok)
	}
}

// TestGoogleKeychainNotGoogle checks that the keychain answers only for
// Google's registries, so providerKeychain falls back to Docker's config
// for every other one.
func TestGoogleKeychainNotGoogle(t *testing.T) {
	g := &googleKeychain{gcloudBin: fakeGcloud(t, "exit 1")}
	for host, google := range map[string]bool{
		"gcr.io": true, "us.gcr.io": true, "us-docker.pkg.dev": true, "registry.google.com": true,
		"cgr.dev": false, "index.docker.io": false, "pkg.dev.example.com": false,
	} {
		if got := isGoogleRegistry(host); got != google {
			t.Errorf("isGoogleRegistry(%q) = %v, want %v", host, got, google)
		}
		if google {
			continue
		}
		reg, err := name.NewRegistry(host)
		if err != nil {
			t.Fatal(err)
		}
		if auth, err := g.Resolve(reg); err != nil || auth != authn.Anonymous {
			t.Errorf("Resolve(%q) = %v, %v, want Anonymous", host, auth, err)
		}
	}
}

// TestStoreKeychainsShareGoogle checks that two provider stores, as two
// provider aliases make, resolve Google's credential once between them:
// gcloud runs once, not once per store.
func TestStoreKeychainsShareGoogle(t *testing.T) {
	// No Application Default Credentials, so the keychain falls back to gcloud.
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", filepath.Join(t.TempDir(), "none.json"))
	runs := filepath.Join(t.TempDir(), "runs")
	old := sharedGoogleKeychain
	sharedGoogleKeychain = &googleKeychain{gcloudBin: fakeGcloud(t,
		`echo run >>`+runs+`; echo '{"credential":{"access_token":"tok","token_expiry":"2030-01-02T03:04:05Z"}}'`)}
	t.Cleanup(func() { sharedGoogleKeychain = old })

	reg, err := name.NewRegistry("gcr.io")
	if err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		if _, err := newStoreKeychain().Resolve(reg); err != nil {
			t.Fatalf("store %d: Resolve() = %v", i, err)
		}
	}
	out, err := os.ReadFile(runs)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(out), "run"); n != 1 {
		t.Errorf("gcloud ran %d times for two stores, want once", n)
	}
}

// TestGoogleKeychainRetriesFailure checks that a first resolve whose gcloud
// run times out, as on a slow token endpoint, isn't kept: the next resolve
// runs gcloud again and gets its credential, which is then kept.
func TestGoogleKeychainRetriesFailure(t *testing.T) {
	// No Application Default Credentials, so the keychain falls back to gcloud.
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", filepath.Join(t.TempDir(), "none.json"))
	runs := filepath.Join(t.TempDir(), "runs")
	// The first run stalls past the timeout; later runs answer.
	g := &googleKeychain{timeout: 200 * time.Millisecond, gcloudBin: fakeGcloud(t,
		`echo run >>`+runs+`
if [ "$(wc -l <`+runs+`)" -eq 1 ]; then exec sleep 60; fi
echo '{"credential":{"access_token":"tok","token_expiry":"2030-01-02T03:04:05Z"}}'`)}
	reg, err := name.NewRegistry("gcr.io")
	if err != nil {
		t.Fatal(err)
	}
	if auth, err := g.Resolve(reg); err != nil || auth != authn.Anonymous {
		t.Fatalf("first Resolve() = %v, %v, want Anonymous after gcloud's timeout", auth, err)
	}
	for i := range 2 {
		auth, err := g.Resolve(reg)
		if err != nil {
			t.Fatalf("Resolve() %d after the timeout = %v", i, err)
		}
		cfg, err := auth.Authorization()
		if err != nil {
			t.Fatalf("Authorization() = %v", err)
		}
		if cfg.Password != "tok" {
			t.Errorf("Resolve() %d after the timeout gave %+v, want gcloud's token", i, cfg)
		}
	}
	out, err := os.ReadFile(runs)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(out), "run"); n != 2 {
		t.Errorf("gcloud ran %d times, want twice: once timing out, once for the credential then kept", n)
	}
}

// TestGoogleKeychainSharesAttempt checks that concurrent resolves, as
// parallel image reads make, wait for one gcloud run, not one each.
func TestGoogleKeychainSharesAttempt(t *testing.T) {
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", filepath.Join(t.TempDir(), "none.json"))
	runs := filepath.Join(t.TempDir(), "runs")
	g := &googleKeychain{gcloudBin: fakeGcloud(t,
		`echo run >>`+runs+`; sleep 0.3; echo '{"credential":{"access_token":"tok","token_expiry":"2030-01-02T03:04:05Z"}}'`)}
	reg, err := name.NewRegistry("gcr.io")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if auth, err := g.Resolve(reg); err != nil || auth == authn.Anonymous {
				t.Errorf("Resolve() = %v, %v, want gcloud's credential", auth, err)
			}
		})
	}
	wg.Wait()
	out, err := os.ReadFile(runs)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(out), "run"); n != 1 {
		t.Errorf("gcloud ran %d times for 4 concurrent resolves, want once", n)
	}
}

// failingTokenSource is a token endpoint in an outage: each Token call
// counts itself, blocks until release is closed, and fails.
type failingTokenSource struct {
	calls   atomic.Int32
	release chan struct{}
}

func (s *failingTokenSource) Token() (*oauth2.Token, error) {
	s.calls.Add(1)
	<-s.release
	return nil, errors.New("token endpoint unavailable")
}

// TestCoalescedAuthCancelledCallers has callers, through detachedAuth as
// the provider's registry reads do, ask for a token whose refresh hangs
// and then fails, and give up when their contexts end. They share one
// token call and start no other after they return; a fresh caller after
// that call failed starts a new one.
func TestCoalescedAuthCancelledCallers(t *testing.T) {
	src := &failingTokenSource{release: make(chan struct{})}
	expired := &oauth2.Token{AccessToken: "expired", Expiry: time.Now().Add(-time.Hour)}
	coalesced := &coalescedAuth{inner: google.NewTokenSourceAuthenticator(oauth2.ReuseTokenSource(expired, src))}
	auth := detachedAuth{coalesced}

	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()
			if _, err := authn.Authorization(ctx, auth); !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("Authorization() = %v, want the context's deadline", err)
			}
		})
	}
	wg.Wait()
	coalesced.mu.Lock()
	call := coalesced.call
	coalesced.mu.Unlock()
	if call == nil {
		t.Fatal("the shared token call should still be under way while its token source blocks")
	}
	close(src.release)
	// Wait for the shared call to finish, so the fresh caller below can't
	// join it (it starts a fresh call, which the assertions below check);
	// then give any token call a cancelled caller left queued time to run.
	select {
	case <-call.done:
	case <-time.After(10 * time.Second):
		t.Fatal("the shared token call never finished after its token source returned")
	}
	time.Sleep(200 * time.Millisecond)
	if n := src.calls.Load(); n != 1 {
		t.Fatalf("the token source ran %d times for cancelled callers, want 1 shared call", n)
	}

	if _, err := authn.Authorization(t.Context(), auth); err == nil {
		t.Fatal("Authorization() succeeded, want the token source's failure")
	}
	if n := src.calls.Load(); n != 2 {
		t.Errorf("the token source ran %d times in all, want a fresh caller to retry once", n)
	}
}
