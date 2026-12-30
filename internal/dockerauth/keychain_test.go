package dockerauth

import (
	"context"
	"encoding/base64"
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/chainguard-dev/terraform-provider-imagetest/internal/dockerauth/dockerauthtest"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
)

// TestKeychainMatchesDefault resolves each case's resource with Keychain
// and with authn.DefaultKeychain, under the same config and helpers, and
// wants the same credentials from both.
func TestKeychainMatchesDefault(t *testing.T) {
	basic := func(u, p string) map[string]string {
		return map[string]string{"auth": base64.StdEncoding.EncodeToString([]byte(u + ":" + p))}
	}
	answer := `read url; case "$url" in
  example.com) echo '{"Username":"helper-user","Secret":"helper-secret"}';;
  token.example.com) echo '{"Username":"<token>","Secret":"helper-token"}';;
  *) echo 'credentials not found in native keychain'; exit 1;;
esac`
	for _, tc := range []struct {
		name string
		cfg  map[string]any
		env  string // DOCKER_AUTH_CONFIG
		res  string
	}{
		{name: "no entry", cfg: map[string]any{}, res: "example.com"},
		{name: "auths entry", cfg: map[string]any{"auths": map[string]any{"example.com": basic("u", "p")}}, res: "example.com"},
		{name: "auths entry for Docker Hub", cfg: map[string]any{"auths": map[string]any{authn.DefaultAuthKey: basic("u", "p")}}, res: "index.docker.io"},
		{name: "credHelpers", cfg: map[string]any{"credHelpers": map[string]string{"example.com": "imagetest"}}, res: "example.com"},
		{name: "credHelpers identity token", cfg: map[string]any{"credHelpers": map[string]string{"token.example.com": "imagetest"}}, res: "token.example.com"},
		{name: "credsStore", cfg: map[string]any{"credsStore": "imagetest"}, res: "example.com"},
		{name: "credsStore without credentials falls back to auths", cfg: map[string]any{"credsStore": "imagetest", "auths": map[string]any{"other.example.com": basic("u", "p")}}, res: "other.example.com"},
		{name: "credHelpers for another registry", cfg: map[string]any{"credHelpers": map[string]string{"example.com": "imagetest"}, "auths": map[string]any{"other.example.com": basic("u", "p")}}, res: "other.example.com"},
		{name: "empty credHelpers entry reads auths, not credsStore", cfg: map[string]any{"credsStore": "imagetest", "credHelpers": map[string]string{"example.com": ""}, "auths": map[string]any{"example.com": basic("u", "p")}}, res: "example.com"},
		{name: "DOCKER_AUTH_CONFIG before the helper", cfg: map[string]any{"credsStore": "imagetest"}, env: `{"auths":{"example.com":{"auth":"ZW52OnNlY3JldA=="}}}`, res: "example.com"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dockerauthtest.Config(t, tc.cfg)
			dockerauthtest.Helper(t, "imagetest", answer)
			t.Setenv("DOCKER_AUTH_CONFIG", tc.env)
			reg, err := name.NewRegistry(tc.res)
			if err != nil {
				t.Fatal(err)
			}
			want := authorization(t, authn.DefaultKeychain, reg)
			got := authorization(t, Keychain, reg)
			if *got != *want {
				t.Errorf("Keychain gives %+v, authn.DefaultKeychain %+v", *got, *want)
			}
		})
	}
}

func authorization(t *testing.T, kc authn.Keychain, r authn.Resource) *authn.AuthConfig {
	t.Helper()
	auth, err := authn.Resolve(t.Context(), kc, r)
	if err != nil {
		t.Fatalf("resolving %s: %v", r, err)
	}
	cfg, err := auth.Authorization()
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// TestKeychainNoConfig resolves to anonymous when there is no config.
func TestKeychainNoConfig(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_RUNTIME_DIR", "")
	t.Setenv("REGISTRY_AUTH_FILE", "")
	auth, err := Keychain.Resolve(name.MustParseReference("example.com/repo").Context())
	if err != nil || auth != authn.Anonymous {
		t.Errorf("Resolve() = %v, %v, want anonymous", auth, err)
	}
}

// TestKeychainStalledHelper resolves with a credential helper that never
// answers. The resolve returns the context's error at its deadline, and
// the helper is no longer running.
func TestKeychainStalledHelper(t *testing.T) {
	pid := dockerauthtest.StallingHelper(t, "example.com")
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := authn.Resolve(ctx, Keychain, name.MustParseReference("example.com/repo").Context())
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Resolve() = %v, want the context's deadline", err)
	}
	if d := time.Since(start); d > 500*time.Millisecond+2*helperWaitDelay {
		t.Errorf("Resolve() returned after %s, want soon after the 500ms deadline", d)
	}
	if p, running := dockerauthtest.StillRunning(t, pid); running {
		t.Errorf("the credential helper (pid %d) still runs after the resolve returned", p)
	}
}

// TestKeychainHelperOutputHeldOpen resolves with a credential helper that
// prints its credentials and exits, while a process it started keeps its
// stdout open. The resolve returns within the wait delay, with an error
// that doesn't quote the credentials.
func TestKeychainHelperOutputHeldOpen(t *testing.T) {
	const secret = "synthetic-secret-a1b2c3"
	child := dockerauthtest.PIDFile(t, "IMAGETEST_HOLD_PID")
	dockerauthtest.Helper(t, "imagetest-hold", `cat >/dev/null
printf '{"ServerURL":"example.com","Username":"user","Secret":"`+secret+`"}'
sleep 300 &
echo $! > "$IMAGETEST_HOLD_PID"`)
	dockerauthtest.Config(t, map[string]any{"credHelpers": map[string]string{"example.com": "imagetest-hold"}})

	start := time.Now()
	_, err := authn.Resolve(t.Context(), Keychain, name.MustParseReference("example.com/repo").Context())
	// client.Get formats the helper's error with %v, so match its text.
	if err == nil || !strings.Contains(err.Error(), errHelperOutputOpen.Error()) {
		t.Fatalf("Resolve() = %v, want errHelperOutputOpen", err)
	}
	if strings.Contains(err.Error(), secret) {
		t.Errorf("Resolve() error %q quotes the helper's secret", err)
	}
	if d := time.Since(start); d > 3*helperWaitDelay {
		t.Errorf("Resolve() returned after %s, want soon after the %s wait delay", d, helperWaitDelay)
	}
	if _, ok := child(); !ok {
		t.Error("the helper's child never recorded its process ID")
	}
}

// TestKeychainHelperFailsAfterOutput resolves with a credential helper
// that prints its credentials and then exits non-zero. The resolve fails
// with an error that doesn't quote the credentials.
func TestKeychainHelperFailsAfterOutput(t *testing.T) {
	const secret = "synthetic-secret-d4e5f6"
	dockerauthtest.Helper(t, "imagetest-fail", `cat >/dev/null
printf '{"ServerURL":"example.com","Username":"user","Secret":"`+secret+`"}'
exit 1`)
	dockerauthtest.Config(t, map[string]any{"credHelpers": map[string]string{"example.com": "imagetest-fail"}})

	_, err := authn.Resolve(t.Context(), Keychain, name.MustParseReference("example.com/repo").Context())
	if err == nil {
		t.Fatal("Resolve() = nil, want the helper's failure")
	}
	if strings.Contains(err.Error(), secret) {
		t.Errorf("Resolve() error %q quotes the helper's secret", err)
	}
}

// TestKeychainHelperNotFound resolves with a credential helper that fails
// with credentials-not-found on stdout, which still reads as no
// credentials: anonymous.
func TestKeychainHelperNotFound(t *testing.T) {
	dockerauthtest.Helper(t, "imagetest-none", `cat >/dev/null
echo "credentials not found in native keychain"
exit 1`)
	dockerauthtest.Config(t, map[string]any{"credHelpers": map[string]string{"example.com": "imagetest-none"}})

	auth, err := authn.Resolve(t.Context(), Keychain, name.MustParseReference("example.com/repo").Context())
	if err != nil {
		t.Fatalf("Resolve() = %v, want anonymous", err)
	}
	if auth != authn.Anonymous {
		t.Errorf("Resolve() = %v, want authn.Anonymous", auth)
	}
}

// TestKeychainStalledHelperChild resolves with a credential helper that
// leaves token retrieval to a process it starts, and stalls. When the
// context ends, that process stops too, not only the helper.
func TestKeychainStalledHelperChild(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("the helper's process group is killed on Linux and macOS")
	}
	child := dockerauthtest.PIDFile(t, "IMAGETEST_CHILD_PID")
	dockerauthtest.Helper(t, "imagetest-child", `sleep 300 >/dev/null 2>&1 &
echo $! > "$IMAGETEST_CHILD_PID.tmp" && mv "$IMAGETEST_CHILD_PID.tmp" "$IMAGETEST_CHILD_PID"
wait`)
	dockerauthtest.Config(t, map[string]any{"credHelpers": map[string]string{"example.com": "imagetest-child"}})
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()

	_, err := authn.Resolve(ctx, Keychain, name.MustParseReference("example.com/repo").Context())
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Resolve() = %v, want the context's deadline", err)
	}
	// The killed child is reaped by its new parent, which can take a moment.
	deadline := time.Now().Add(5 * time.Second)
	for {
		p, running := dockerauthtest.StillRunning(t, child)
		if !running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the helper's child (pid %d) still runs after the resolve returned", p)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestKeychainFailedHelperNamed resolves with a credential helper that
// fails with a diagnostic on stdout, which the error withholds, in a config
// with both credsStore and credHelpers. The error names the helper that
// ran and the key it looked up.
func TestKeychainFailedHelperNamed(t *testing.T) {
	dockerauthtest.Helper(t, "imagetest-fail", `cat >/dev/null
echo "token service unavailable"
exit 1`)
	dockerauthtest.Helper(t, "imagetest-other", `exit 1`)
	dockerauthtest.Config(t, map[string]any{
		"credsStore":  "imagetest-fail",
		"credHelpers": map[string]string{"other.example.com": "imagetest-other"},
	})

	_, err := authn.Resolve(t.Context(), Keychain, name.MustParseReference("example.com/repo").Context())
	if err == nil {
		t.Fatal("Resolve() succeeded, want the helper's failure")
	}
	if !strings.Contains(err.Error(), "docker-credential-imagetest-fail for example.com") {
		t.Errorf("Resolve() = %v, want it to name docker-credential-imagetest-fail and example.com", err)
	}
	if strings.Contains(err.Error(), "token service unavailable") {
		t.Errorf("Resolve() = %v, quotes the helper's output", err)
	}
}
