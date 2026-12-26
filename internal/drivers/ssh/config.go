package ssh

import (
	"fmt"
	"path"
	"strings"

	"github.com/chainguard-dev/terraform-provider-imagetest/internal/drivers"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

// Config configures the ssh driver.
type Config struct {
	// Required
	Host   string // address of the host: hostname, IPv4 or IPv6
	SSHKey string // path to the private key file
	// KnownHosts is the path to an OpenSSH known_hosts file holding the
	// host's key. Every SSH connection verifies the host against it and
	// fails on a mismatch.
	KnownHosts string

	// Optional with defaults
	SSHPort int32  // default: 22
	SSHUser string // default: ubuntu
	Shell   string // default: bash

	// Host-side execution
	SetupCommands []string
	Env           map[string]string

	// Container
	VolumeMounts []string
	DeviceMounts []string
	GPUs         string // "all", "0", "1", "2", etc. Empty means no GPUs.

	// PrePullImages are image references the driver pulls into the host's
	// Docker daemon during Setup, before any test container starts.
	PrePullImages []string

	// PullECRWithHostCredentials pulls images in private ECR registries with
	// the docker CLI on the host, through docker-credential-ecr-login and the
	// host's own AWS credentials. Without it every pull sends the caller's
	// registry credentials to the daemon. The host needs the helper on its
	// PATH and credentials that can read the registry.
	PullECRWithHostCredentials bool

	// LoadImagesOverSSH reads each image from its registry with
	// RemoteOptions and loads it into the host's daemon over the Docker
	// tunnel, so no registry credential reaches the host. An image the
	// daemon already has is not sent again. A by-digest image is loaded
	// under sshhost.LoadedName, the name the tests then get as its IMAGES
	// ref. It can't be set with PullECRWithHostCredentials.
	LoadImagesOverSSH bool

	// RemoteOptions are the registry options LoadImagesOverSSH reads
	// images with. The provider passes its own, so the keychain that
	// publishes the test sandbox reads it here too. Empty means
	// authn.DefaultKeychain alone.
	RemoteOptions []remote.Option

	// Commands run on the host on failure, see Diagnose.
	OnFailure []string

	// LockPath, when set, is a file on the host that Setup takes an
	// exclusive flock on, held until Teardown, so runs that share the host
	// run one at a time. The wait is bounded by the setup timeout. It must
	// be absolute: a relative path resolves against each ssh_user's home,
	// so two users would take different locks under the same lock label.
	LockPath string

	// Operational
	SkipTeardown bool // IMAGETEST_SKIP_TEARDOWN: leave the test containers on the host
	Timeouts     drivers.Timeouts
}

func (c *Config) applyDefaults() {
	if c.SSHPort == 0 {
		c.SSHPort = 22
	}
	if c.SSHUser == "" {
		c.SSHUser = "ubuntu"
	}
	// An IPv6 address may be given in brackets, as in a URL. The driver
	// brackets it itself where needed.
	c.Host = strings.TrimSuffix(strings.TrimPrefix(c.Host, "["), "]")
	if c.Shell == "" {
		c.Shell = "bash"
	}
	if c.Env == nil {
		c.Env = make(map[string]string)
	}
}

func (c *Config) validate() error {
	if c.Host == "" {
		return fmt.Errorf("host is required")
	}
	if c.SSHKey == "" {
		return fmt.Errorf("ssh_key is required")
	}
	if c.KnownHosts == "" {
		return fmt.Errorf("known_hosts is required")
	}
	if c.SSHPort < 1 || c.SSHPort > 65535 {
		return fmt.Errorf("ssh_port %d is out of range", c.SSHPort)
	}
	if c.LoadImagesOverSSH && c.PullECRWithHostCredentials {
		return fmt.Errorf("load_images_over_ssh and pull_ecr_with_host_credentials can't both be set: one loads images over the tunnel, the other pulls them on the host")
	}
	if c.LockPath != "" && !path.IsAbs(c.LockPath) {
		return fmt.Errorf("lock_path %q must be an absolute path on the host", c.LockPath)
	}
	for _, ref := range c.PrePullImages {
		if _, err := name.ParseReference(ref); err != nil {
			return fmt.Errorf("pre-pull image %q: %w", ref, err)
		}
	}
	return nil
}
