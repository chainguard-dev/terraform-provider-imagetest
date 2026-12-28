package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/logs"
	"github.com/google/go-containerregistry/pkg/v1/google"
	"golang.org/x/oauth2"
)

// googleKeychain is google.Keychain with every token request bounded. Like
// google.Keychain, it answers only for Google's registries, and builds its
// authenticator once per process, with the context of the first resolve:
// Application Default Credentials if there are any, otherwise gcloud.
//   - ADC's token requests use the context's oauth2.HTTPClient, which
//     providerKeychain gives a googleTokenTimeout (see detachedKeychain).
//   - google.Keychain's gcloud fallback runs gcloud under the first
//     resolve's context for the whole process, with no limit on any run.
//     Here, each run of gcloud, the first and every refresh, gets
//     googleTokenTimeout of its own (gcloudTokenSource).
type googleKeychain struct {
	once sync.Once
	auth authn.Authenticator

	gcloudBin string        // "gcloud" when empty; tests replace it
	timeout   time.Duration // googleTokenTimeout when zero; tests shorten it
}

func (g *googleKeychain) Resolve(r authn.Resource) (authn.Authenticator, error) {
	return g.ResolveContext(context.Background(), r)
}

func (g *googleKeychain) ResolveContext(ctx context.Context, r authn.Resource) (authn.Authenticator, error) {
	if !isGoogleRegistry(r.RegistryStr()) {
		return authn.Anonymous, nil
	}
	g.once.Do(func() { g.auth = g.resolve(ctx) })
	return g.auth, nil
}

// resolve returns ADC's authenticator, else gcloud's, else Anonymous, as
// google.Keychain does.
func (g *googleKeychain) resolve(ctx context.Context) authn.Authenticator {
	auth, envErr := google.NewEnvAuthenticator(ctx)
	if envErr == nil && auth != authn.Anonymous {
		return auth
	}
	bin := g.gcloudBin
	if bin == "" {
		bin = "gcloud"
	}
	if _, err := exec.LookPath(bin); err != nil {
		logs.Debug.Printf("google keychain: no Application Default Credentials (%v) and no gcloud binary", envErr)
		return authn.Anonymous
	}
	timeout := g.timeout
	if timeout == 0 {
		timeout = googleTokenTimeout
	}
	ts := gcloudTokenSource{ctx: ctx, bin: bin, timeout: timeout}
	token, err := ts.Token()
	if err != nil {
		logs.Debug.Printf("google keychain: no Application Default Credentials (%v), and gcloud failed: %v", envErr, err)
		return authn.Anonymous
	}
	return google.NewTokenSourceAuthenticator(oauth2.ReuseTokenSource(token, ts))
}

// isGoogleRegistry reports whether host is one google.Keychain answers for.
func isGoogleRegistry(host string) bool {
	return host == "gcr.io" ||
		strings.HasSuffix(host, ".gcr.io") ||
		strings.HasSuffix(host, ".pkg.dev") ||
		strings.HasSuffix(host, ".google.com")
}

// gcloudTokenSource gets an access token from gcloud, as google.Keychain's
// gcloud fallback does, but each run under ctx with a timeout of its own.
type gcloudTokenSource struct {
	ctx     context.Context
	bin     string
	timeout time.Duration
}

func (s gcloudTokenSource) Token() (*oauth2.Token, error) {
	ctx, cancel := context.WithTimeout(s.ctx, s.timeout)
	defer cancel()
	// config-helper is what google.Keychain runs: --force-auth-refresh
	// gets a token valid for about an hour, which ReuseTokenSource reuses
	// until it expires.
	cmd := exec.CommandContext(ctx, s.bin, "config", "config-helper", "--force-auth-refresh", "--format=json(credential)")
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = logs.Warn.Writer()
	// Stop waiting for stderr's copy shortly after the kill, should
	// gcloud have left a child holding it open.
	cmd.WaitDelay = time.Second
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("running `gcloud config config-helper`: no answer within %v: %w", s.timeout, ctx.Err())
		}
		return nil, fmt.Errorf("running `gcloud config config-helper`: %w", err)
	}
	var creds struct {
		Credential struct {
			AccessToken string `json:"access_token"`
			TokenExpiry string `json:"token_expiry"`
		} `json:"credential"`
	}
	if err := json.Unmarshal(out.Bytes(), &creds); err != nil {
		return nil, fmt.Errorf("parsing `gcloud config config-helper` output: %w", err)
	}
	expiry, err := time.Parse(time.RFC3339, creds.Credential.TokenExpiry)
	if err != nil {
		return nil, fmt.Errorf("parsing gcloud's token expiry: %w", err)
	}
	return &oauth2.Token{AccessToken: creds.Credential.AccessToken, Expiry: expiry}, nil
}
