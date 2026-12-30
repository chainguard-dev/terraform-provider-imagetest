// Package dockerauth resolves registry credentials from Docker's config
// as authn.DefaultKeychain does, but runs a credential helper under the
// caller's context.
//
// authn.DefaultKeychain ignores the context it is given and holds a mutex
// while the configured helper runs (docker-credential-ecr-login, say). A
// helper that stalls fetching a token then holds up the caller, and every
// later resolve, for as long as it runs. Keychain runs the helper with
// exec.CommandContext, so when the caller's context ends the helper is
// killed and the resolve returns the context's error.
package dockerauth

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/docker/cli/cli/config"
	"github.com/docker/cli/cli/config/configfile"
	"github.com/docker/cli/cli/config/types"
	"github.com/docker/docker-credential-helpers/client"
	"github.com/docker/docker-credential-helpers/credentials"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
)

// Keychain resolves from Docker's config, as authn.DefaultKeychain does,
// with each credential helper bounded by the caller's context.
var Keychain authn.Keychain = keychain{}

// helperWaitDelay bounds the wait for a killed helper's output pipes, in
// case a process it started still holds them (exec.Cmd.WaitDelay).
const helperWaitDelay = time.Second

type keychain struct{}

func (k keychain) Resolve(r authn.Resource) (authn.Authenticator, error) {
	return k.ResolveContext(context.Background(), r)
}

// ResolveContext finds the config and the keys to look up as
// authn.DefaultKeychain does (go-containerregistry pkg/authn/keychain.go),
// and reads each key's credentials as Docker's config does (see
// authConfig).
func (keychain) ResolveContext(ctx context.Context, r authn.Resource) (authn.Authenticator, error) {
	cf, err := loadConfig()
	if err != nil {
		return nil, err
	}
	if cf == nil {
		return authn.Anonymous, nil
	}
	var cfg, empty types.AuthConfig
	for _, key := range []string{r.String(), r.RegistryStr()} {
		if key == name.DefaultRegistry {
			key = authn.DefaultAuthKey
		}
		cfg, err = authConfig(ctx, cf, key)
		if err != nil {
			return nil, err
		}
		// As authn.DefaultKeychain does, so that the empty test holds.
		cfg.ServerAddress = ""
		if cfg != empty {
			break
		}
	}
	if cfg == empty {
		return authn.Anonymous, nil
	}
	return authn.FromConfig(authn.AuthConfig{
		Username:      cfg.Username,
		Password:      cfg.Password,
		Auth:          cfg.Auth,
		IdentityToken: cfg.IdentityToken,
		RegistryToken: cfg.RegistryToken,
	}), nil
}

// loadConfig returns the config authn.DefaultKeychain reads, from the
// first of these that exists, or nil if none does:
// $HOME/.docker/config.json or $DOCKER_CONFIG/config.json (read with
// config.Load), then $REGISTRY_AUTH_FILE, then Podman's
// containers/auth.json under $XDG_RUNTIME_DIR or the XDG config directory.
func loadConfig() (*configfile.ConfigFile, error) {
	foundDockerConfig := false
	home, err := os.UserHomeDir()
	if err == nil {
		foundDockerConfig = fileExists(filepath.Join(home, ".docker/config.json"))
	}
	if !foundDockerConfig && os.Getenv("DOCKER_CONFIG") != "" {
		foundDockerConfig = fileExists(filepath.Join(os.Getenv("DOCKER_CONFIG"), "config.json"))
	}
	configDir := os.Getenv("XDG_CONFIG_HOME")
	if configDir == "" && home != "" {
		configDir = filepath.Join(home, ".config")
	}
	podmanAuth := filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), "containers/auth.json")
	if (os.Getenv("XDG_RUNTIME_DIR") == "" || !fileExists(podmanAuth)) && configDir != "" {
		podmanAuth = filepath.Join(configDir, "containers/auth.json")
	}
	if foundDockerConfig {
		return config.Load(os.Getenv("DOCKER_CONFIG"))
	}
	for _, path := range []string{filepath.Clean(os.Getenv("REGISTRY_AUTH_FILE")), filepath.Clean(podmanAuth)} {
		if !fileExists(path) {
			continue
		}
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		return config.LoadFromReader(f)
	}
	return nil, nil
}

// authConfig returns cf's credentials for key as cf.GetAuthConfig does
// (docker/cli configfile.GetCredentialsStore), except that a credential
// helper runs under ctx (see runHelper):
//   - The helper is the one credHelpers has for key, even empty, else
//     credsStore.
//     With none, the auths entry, read by cf itself, runs nothing.
//   - DOCKER_AUTH_CONFIG's entry for key comes before the helper's.
//   - With a helper, the user, password and identity token are the
//     helper's alone, none when it has none for key; the auths entry
//     gives only its other fields.
func authConfig(ctx context.Context, cf *configfile.ConfigFile, key string) (types.AuthConfig, error) {
	acKey := key
	if key == "docker.io" || key == "index.docker.io" {
		acKey = authn.DefaultAuthKey
	}
	// A credHelpers entry decides, an empty one included, which means no
	// helper (docker/cli configfile.getConfiguredCredentialStore).
	helper, ok := cf.CredentialHelpers[acKey]
	if !ok {
		helper = cf.CredentialsStore
	}
	if helper == "" {
		return cf.GetAuthConfig(key)
	}

	// A config without helpers or entries, so its store holds only what
	// DOCKER_AUTH_CONFIG gives.
	if os.Getenv(configfile.DockerEnvConfigKey) != "" {
		env, err := configfile.New("").GetAuthConfig(key)
		if err != nil {
			return types.AuthConfig{}, err
		}
		if env.Username != "" || env.Password != "" || env.IdentityToken != "" {
			return env, nil
		}
	}

	// cf without its helpers: its auths entry for key, which the helper's
	// store starts from (docker/cli credentials.nativeStore.Get).
	plain := configfile.New(cf.Filename)
	plain.AuthConfigs = cf.AuthConfigs
	auth, err := plain.GetAuthConfig(key)
	if err != nil {
		return types.AuthConfig{}, err
	}

	// The helper's answer replaces the entry's user, password and
	// identity token, with nothing when it has no credentials for key, as
	// docker/cli's nativeStore.Get and getCredentialsFromStore do.
	auth.Username, auth.Password, auth.IdentityToken = "", "", ""
	creds, err := client.Get(helperProgram(ctx, helper), acKey)
	switch {
	case credentials.IsErrCredentialsNotFound(err):
	case err != nil && ctx.Err() != nil:
		return types.AuthConfig{}, fmt.Errorf("docker-credential-%s for %s: %w", helper, acKey, context.Cause(ctx))
	case err != nil:
		// Output withholds a failed helper's output, so name the helper.
		return types.AuthConfig{}, fmt.Errorf("docker-credential-%s for %s: %w", helper, acKey, err)
	case creds.Username == "<token>":
		auth.IdentityToken = creds.Secret
	default:
		auth.Username, auth.Password = creds.Username, creds.Secret
	}
	return auth, nil
}

// helperProgram runs docker-credential-<helper> as docker/cli does
// (client.NewShellProgramFunc), but under ctx: when ctx ends, the helper
// is killed, on Linux and macOS with every process of its process group.
func helperProgram(ctx context.Context, helper string) client.ProgramFunc {
	return func(args ...string) client.Program {
		cmd := exec.CommandContext(ctx, "docker-credential-"+helper, args...)
		cmd.Stderr = os.Stderr
		cmd.WaitDelay = helperWaitDelay
		inProcessGroup(cmd)
		return program{cmd}
	}
}

type program struct{ cmd *exec.Cmd }

// errHelperOutputOpen is the error for a helper whose output stayed open
// after it exited, because a process it started still holds it.
var errHelperOutputOpen = errors.New("credential helper exited but a process it started kept its output open")

// Output runs the helper. client.Get quotes the helper's output in the
// error it returns for a failed run, and the output of a helper that
// printed its credentials before it failed, was killed, or left a process
// holding its stdout, holds those credentials. So on any error, Output
// returns the output only when it is one of the messages client.Get reads
// (credentials not found, missing server URL or username), and otherwise
// none; a helper whose output stayed open past helperWaitDelay gives
// errHelperOutputOpen.
func (p program) Output() ([]byte, error) {
	out, err := p.cmd.Output()
	switch {
	case err == nil:
		return out, nil
	case errors.Is(err, exec.ErrWaitDelay):
		return nil, errHelperOutputOpen
	case isHelperMessage(string(out)):
		return out, err
	default:
		return nil, err
	}
}

// isHelperMessage reports whether out is a message client.Get reads from
// a failed helper.
func isHelperMessage(out string) bool {
	return credentials.IsErrCredentialsNotFoundMessage(out) ||
		credentials.IsCredentialsMissingServerURLMessage(out) ||
		credentials.IsCredentialsMissingUsernameMessage(out)
}

func (p program) Input(in io.Reader) { p.cmd.Stdin = in }

func fileExists(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && !fi.IsDir()
}
