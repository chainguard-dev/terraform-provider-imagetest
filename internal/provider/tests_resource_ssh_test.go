package provider

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chainguard-dev/terraform-provider-imagetest/internal/dockerauth"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/uuid"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
	"golang.org/x/crypto/ssh"
)

const (
	// sshHostBase is the SSH host's image before openssh-server is added:
	// dockerd, the docker CLI the tunnel's `docker system dial-stdio`
	// runs, iptables and apk.
	sshHostBase = "cgr.dev/chainguard/docker-dind:latest-dev"
	// sshSandboxBase is the test image's base: it has the docker CLI the
	// test script uses through the host's socket, as the GH200 canary
	// does.
	sshSandboxBase = "cgr.dev/chainguard/docker-dind:latest"
	// sshCanarySource is copied into a registry in this process, and is
	// the image under test.
	sshCanarySource = "cgr.dev/chainguard/busybox:latest"
)

// sshHostScript runs on the SSH host. It shuts off the host's egress
// before its daemon starts: nothing leaves but replies on connections
// made to the host, the SSH sessions. That holds for the daemon (OUTPUT)
// and for its containers (DOCKER-USER, which the daemon keeps and runs
// first for their traffic). It installs the test's host key and the
// caller's key for root, starts a daemon with no registry credentials
// and the image store IMAGE_STORE names, and serves SSH once the daemon
// answers.
const sshHostScript = `set -eu
# One iptables backend for these rules and the daemon's: legacy where the
# kernel has it, nf_tables otherwise. The image's iptables is legacy.
if iptables-legacy -nL >/dev/null 2>&1; then backend=legacy; else backend=nft; fi
mkdir -p /run/iptables-bin
for tool in iptables iptables-save iptables-restore ip6tables ip6tables-save ip6tables-restore; do
	ln -sf "$(command -v "xtables-$backend-multi")" "/run/iptables-bin/$tool"
done
export PATH="/run/iptables-bin:$PATH"
for ipt in iptables ip6tables; do
	if ! "$ipt" -nL >/dev/null 2>&1; then
		[ "$ipt" = ip6tables ] && continue
		echo "$ipt ($backend) does not work here" >&2
		exit 1
	fi
	"$ipt" -A OUTPUT -o lo -j ACCEPT
	"$ipt" -A OUTPUT -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT
	"$ipt" -A OUTPUT -j REJECT
	"$ipt" -N DOCKER-USER
	"$ipt" -A DOCKER-USER -m conntrack --ctstate ESTABLISHED,RELATED -j RETURN
	"$ipt" -A DOCKER-USER -o eth0 -j REJECT
done

rm -f /etc/ssh/ssh_host_*
printf '%s\n' "$HOST_KEY" >/etc/ssh/ssh_host_ed25519_key
chmod 600 /etc/ssh/ssh_host_ed25519_key
mkdir -p -m 700 /root/.ssh
printf '%s\n' "$AUTHORIZED_KEY" >/root/.ssh/authorized_keys
chmod 600 /root/.ssh/authorized_keys
mkdir -p /var/empty /run/sshd

case "$IMAGE_STORE" in
containerd) snapshotter=true ;;
classic) snapshotter=false ;;
*) echo "IMAGE_STORE=$IMAGE_STORE" >&2; exit 1 ;;
esac
DOCKER_TLS_CERTDIR= dockerd-entrypoint.sh dockerd \
	--host=unix:///var/run/docker.sock \
	--feature "containerd-snapshotter=$snapshotter" &
until docker info >/dev/null 2>&1; do sleep 0.2; done
docker info --format 'daemon ready: {{.ServerVersion}}, storage driver {{.Driver}}, {{.DriverStatus}}'

exec /usr/sbin/sshd -D -e \
	-o HostKey=/etc/ssh/ssh_host_ed25519_key \
	-o PasswordAuthentication=no \
	-o PermitRootLogin=prohibit-password
`

// TestAccTestsResourceSSHLoadImages runs the ssh driver with
// load_images_over_ssh end to end, the way the GH200 GPU canary runs: the
// provider builds the sandbox, the driver loads it and the image under
// test into a clean daemon over SSH, and the sandbox reads the image's
// ref from IMAGES and inspects and runs it through the host's mounted
// Docker socket.
//
// The SSH host is a container on the local daemon running its own
// dockerd, of each image store. That daemon has no registry credentials
// and no egress: its host's firewall lets out only replies to the SSH
// sessions. The image under test is served from this process on
// 127.0.0.1, which the daemon couldn't reach anyway, so only a load puts
// it there. That registry requires a credential that only the provider's
// keychain holds (ImageTestProvider.keychain): Docker's config has none
// for it, so the load must read with the provider's keychain, not fall
// back to Docker's. The sandbox also has the daemon try a pull from a listener in
// this process, which must fail and must see no connection.
//
// It needs a Docker daemon that can run privileged containers, and the
// OpenSSH client the driver's tunnel runs.
func TestAccTestsResourceSSHLoadImages(t *testing.T) {
	if os.Getenv("TF_ACC") == "" {
		t.Skip("acceptance test: set TF_ACC=1")
	}
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Fatalf("the ssh driver's tunnel needs the OpenSSH client: %v", err)
	}

	ctx := context.Background() //nolint:usetesting // outlives t.Context for the cleanups
	cli, err := client.New(client.FromEnv)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })

	repo := testRegistry(t, ctx)
	hostImage := buildSSHHostImage(t, ctx, cli)
	canary, canaryAuth := serveCanary(t)
	// Docker's config, which a load falls back to without the provider's
	// keychain, must hold no credential for the canary's registry.
	if err := keychainHoldsNoCredential(dockerauth.Keychain, canary.Context()); err != nil {
		t.Fatal(err)
	}
	egress := listenEgressCanary(t)

	for _, store := range []string{"classic", "containerd"} {
		t.Run(store, func(t *testing.T) {
			host := startSSHHost(t, ctx, cli, hostImage, store)
			egressTarget := net.JoinHostPort(host.gateway.String(), fmt.Sprint(egress.port)) + "/imagetest/egress-canary:latest"
			before := egress.conns.Load()

			resource.Test(t, resource.TestCase{
				PreCheck: func() { testAccPreCheck(t) },
				ProtoV6ProviderFactories: map[string]func() (tfprotov6.ProviderServer, error){
					"imagetest": providerserver.NewProtocol6WithError(&ImageTestProvider{repo: repo, keychain: canaryAuth}),
				},
				Steps: []resource.TestStep{{
					Config: fmt.Sprintf(`
resource "imagetest_tests" "foo" {
  name   = "ssh-load-images-%[1]s"
  driver = "ssh"

  drivers = {
    ssh = {
      host                 = "127.0.0.1"
      ssh_port             = %[2]d
      ssh_user             = "root"
      ssh_key              = %[3]q
      known_hosts          = %[4]q
      shell                = "sh"
      load_images_over_ssh = true
      volume_mounts        = ["/var/run/docker.sock:/var/run/docker.sock"]
    }
  }

  images = {
    canary = %[5]q
  }

  tests = [
    {
      name    = "loaded-image"
      image   = %[6]q
      content = [{ source = "${path.module}/testdata/TestAccTestsResourceSSH" }]
      cmd     = "./load-images.sh"
      envs = {
        EGRESS_CANARY = %[7]q
      }
    }
  ]

  timeout = "10m"
}
`, store, host.port, host.keyPath, host.knownHosts, canary.String(), sshSandboxBase, egressTarget),
					// With IMAGETEST_SKIP_ALL set, the resource skips the
					// run and the step succeeds without the script's
					// inspect or run, so the test asserts the run happened.
					Check: resource.TestCheckResourceAttr("imagetest_tests.foo", "skipped", "false"),
				}},
			})

			if n := egress.conns.Load() - before; n != 0 {
				t.Errorf("the egress canary saw %d connections from the %s host: its daemon has egress", n, store)
			}
		})
	}
}

// buildSSHHostImage commits sshHostBase with openssh-server added, and
// returns the image's ID. apk is the only step that needs egress, and it
// runs here, before any host's firewall goes up.
func buildSSHHostImage(t *testing.T, ctx context.Context, cli *client.Client) string {
	t.Helper()
	pullImage(t, ctx, cli, sshHostBase)

	created, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config: &container.Config{
			Image:      sshHostBase,
			User:       "0:0",
			Entrypoint: []string{"/bin/sh", "-c"},
			Cmd:        []string{"apk add --no-cache openssh-server"},
			Labels:     map[string]string{"dev.chainguard.imagetest": "true"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	removeOnCleanup(t, "container "+created.ID, func(ctx context.Context) error {
		_, err := cli.ContainerRemove(ctx, created.ID, client.ContainerRemoveOptions{Force: true})
		return err
	})
	if code := runToExit(t, ctx, cli, created.ID); code != 0 {
		t.Fatalf("installing openssh-server exited %d:\n%s", code, containerLogs(ctx, cli, created.ID))
	}

	committed, err := cli.ContainerCommit(ctx, created.ID, client.ContainerCommitOptions{
		Reference: "imagetest-ssh-host:" + uuid.NewString()[:8],
	})
	if err != nil {
		t.Fatal(err)
	}
	removeOnCleanup(t, "image "+committed.ID, func(ctx context.Context) error {
		_, err := cli.ImageRemove(ctx, committed.ID, client.ImageRemoveOptions{Force: true})
		return err
	})
	return committed.ID
}

// sshHost is a running SSH host: where to reach it, the files the ssh
// driver needs, and the gateway its container reaches this machine by.
type sshHost struct {
	port       int
	keyPath    string
	knownHosts string
	gateway    netip.Addr
}

// startSSHHost runs hostImage as an SSH host whose daemon runs store, and
// waits until it serves SSH, which it does only once its daemon answers.
func startSSHHost(t *testing.T, ctx context.Context, cli *client.Client, hostImage, store string) sshHost {
	t.Helper()
	dir := t.TempDir()

	hostPub, hostKey := ed25519Key(t)
	userPub, userKey := ed25519Key(t)
	keyPath := filepath.Join(dir, "id_ed25519")
	if err := os.WriteFile(keyPath, userKey, 0o600); err != nil {
		t.Fatal(err)
	}

	sshPort := network.MustParsePort("22/tcp")
	created, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config: &container.Config{
			Image:      hostImage,
			User:       "0:0",
			Entrypoint: []string{"/bin/sh", "-c", sshHostScript},
			Env: []string{
				"HOST_KEY=" + string(hostKey),
				"AUTHORIZED_KEY=" + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(userPub))),
				"IMAGE_STORE=" + store,
			},
			ExposedPorts: network.PortSet{sshPort: {}},
			Labels:       map[string]string{"dev.chainguard.imagetest": "true"},
		},
		HostConfig: &container.HostConfig{
			Privileged: true,
			PortBindings: network.PortMap{
				sshPort: []network.PortBinding{{HostIP: netip.MustParseAddr("127.0.0.1")}},
			},
			// The daemon's data root can't be the container's overlay.
			Mounts: []mount.Mount{{Type: mount.TypeVolume, Target: "/var/lib/docker"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	removeOnCleanup(t, "container "+created.ID, func(ctx context.Context) error {
		_, err := cli.ContainerRemove(ctx, created.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
		return err
	})
	if _, err := cli.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}

	inspected, err := cli.ContainerInspect(ctx, created.ID, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	settings := inspected.Container.NetworkSettings
	bindings := settings.Ports[sshPort]
	if len(bindings) == 0 {
		t.Fatalf("port 22 of the SSH host is not published: %v", settings.Ports)
	}
	port := 0
	if _, err := fmt.Sscan(bindings[0].HostPort, &port); err != nil {
		t.Fatalf("published port %q: %v", bindings[0].HostPort, err)
	}
	var gateway netip.Addr
	for _, ep := range settings.Networks {
		if ep != nil && ep.Gateway.IsValid() {
			gateway = ep.Gateway
			break
		}
	}
	if !gateway.IsValid() {
		t.Fatalf("the SSH host has no network gateway: %v", settings.Networks)
	}

	addr := net.JoinHostPort("127.0.0.1", fmt.Sprint(port))
	knownHosts := filepath.Join(dir, "known_hosts")
	line := fmt.Sprintf("[127.0.0.1]:%d %s", port, ssh.MarshalAuthorizedKey(hostPub))
	if err := os.WriteFile(knownHosts, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := waitForSSH(ctx, addr, 3*time.Minute); err != nil {
		t.Fatalf("the %s SSH host never served SSH at %s: %v\n%s", store, addr, err, containerLogs(ctx, cli, created.ID))
	}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("SSH host logs:\n%s", containerLogs(ctx, cli, created.ID))
		}
	})
	return sshHost{port: port, keyPath: keyPath, knownHosts: knownHosts, gateway: gateway}
}

// serveCanary copies sshCanarySource, all of its platforms, into a
// registry in this process on 127.0.0.1 that requires a basic credential,
// and returns it by digest with a keychain that holds that credential.
func serveCanary(t *testing.T) (name.Digest, authn.Keychain) {
	t.Helper()
	src, err := name.ParseReference(sshCanarySource)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := remote.Index(src)
	if err != nil {
		t.Fatal(err)
	}
	cred := &authn.Basic{Username: "imagetest", Password: uuid.NewString()}
	reg := registry.New()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, ok := r.BasicAuth(); !ok || u != cred.Username || p != cred.Password {
			w.Header().Set("WWW-Authenticate", `Basic realm="imagetest-canary"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		reg.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	dst, err := name.NewRepository(strings.TrimPrefix(srv.URL, "http://") + "/imagetest/canary")
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.WriteIndex(dst.Tag("latest"), idx, remote.WithAuth(cred)); err != nil {
		t.Fatal(err)
	}
	d, err := idx.Digest()
	if err != nil {
		t.Fatal(err)
	}
	return dst.Digest(d.String()), registryKeychain{registry: dst.RegistryStr(), auth: cred}
}

// registryKeychain resolves registry to auth, and anything else to
// anonymous.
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

// egressCanary is a TCP listener on every interface of this machine that
// counts the connections it accepts.
type egressCanary struct {
	port  int
	conns atomic.Int64
}

func listenEgressCanary(t *testing.T) *egressCanary {
	t.Helper()
	l, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	addr, ok := l.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("listener address %v is not TCP", l.Addr())
	}
	c := &egressCanary{port: addr.Port}
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			c.conns.Add(1)
			_ = conn.Close()
		}
	}()
	return c
}

// ed25519Key returns a new key's public half and its private half in
// OpenSSH's PEM format.
func ed25519Key(t *testing.T) (ssh.PublicKey, []byte) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	return sshPub, pem.EncodeToMemory(block)
}

// waitForSSH waits until addr answers with an SSH banner. A published
// port accepts connections before anything listens behind it, so a
// connection alone proves nothing.
func waitForSSH(ctx context.Context, addr string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var lastErr error
	for {
		conn, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", addr)
		if err == nil {
			_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			banner, rerr := bufio.NewReader(conn).ReadString('\n')
			_ = conn.Close()
			if strings.HasPrefix(banner, "SSH-2.0-") {
				return nil
			}
			err = fmt.Errorf("banner %q: %w", banner, rerr)
		}
		lastErr = err
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w (last: %w)", ctx.Err(), lastErr)
		case <-time.After(time.Second):
		}
	}
}

func pullImage(t *testing.T, ctx context.Context, cli *client.Client, ref string) {
	t.Helper()
	res, err := cli.ImagePull(ctx, ref, client.ImagePullOptions{})
	if err != nil {
		t.Fatalf("pulling %s: %v", ref, err)
	}
	defer res.Close()
	if err := res.Wait(ctx); err != nil {
		t.Fatalf("pulling %s: %v", ref, err)
	}
}

// runToExit starts a container and returns its exit code.
func runToExit(t *testing.T, ctx context.Context, cli *client.Client, id string) int64 {
	t.Helper()
	if _, err := cli.ContainerStart(ctx, id, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	wait := cli.ContainerWait(ctx, id, client.ContainerWaitOptions{Condition: container.WaitConditionNotRunning})
	select {
	case res := <-wait.Result:
		return res.StatusCode
	case err := <-wait.Error:
		t.Fatal(err)
		return -1
	}
}

// containerLogs returns a container's output, for a failure message.
func containerLogs(ctx context.Context, cli *client.Client, id string) string {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	logs, err := cli.ContainerLogs(ctx, id, client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true, Tail: "200"})
	if err != nil {
		return fmt.Sprintf("(no logs: %v)", err)
	}
	defer logs.Close()
	var b strings.Builder
	if _, err := stdcopy.StdCopy(&b, &b, logs); err != nil {
		fmt.Fprintf(&b, "(reading logs: %v)", err)
	}
	return b.String()
}

// removeOnCleanup removes a Docker resource when the test ends, with a
// context of its own bounded to 30s, and reports a failure other than the
// resource being gone already.
func removeOnCleanup(t *testing.T, what string, remove func(context.Context) error) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := remove(ctx); err != nil && !cerrdefs.IsNotFound(err) {
			t.Errorf("removing %s: %v", what, err)
		}
	})
}

// keychainHoldsNoCredential returns an error naming repo's registry if kc
// resolves a credential for it. The error never carries the authenticator
// or what it holds: a configured credential helper could answer with a
// real credential.
func keychainHoldsNoCredential(kc authn.Keychain, repo name.Repository) error {
	auth, err := kc.Resolve(repo)
	if err != nil {
		return fmt.Errorf("resolving %s from Docker's config: %w", repo.RegistryStr(), err)
	}
	if auth != authn.Anonymous {
		return fmt.Errorf("Docker's config returned a credential for %s, want none", repo.RegistryStr())
	}
	return nil
}

// TestKeychainHoldsNoCredential checks that the canary's Docker config
// check names the registry a credential was found for, without the
// credential, and passes for a keychain with none.
func TestKeychainHoldsNoCredential(t *testing.T) {
	repo, err := name.NewRepository("canary.example/imagetest/canary")
	if err != nil {
		t.Fatal(err)
	}
	for _, auth := range []authn.Authenticator{
		&authn.Basic{Username: "placeholder-user", Password: "placeholder-secret"},
		&authn.Bearer{Token: "placeholder-secret"},
		authn.FromConfig(authn.AuthConfig{IdentityToken: "placeholder-secret"}),
	} {
		err := keychainHoldsNoCredential(registryKeychain{registry: "canary.example", auth: auth}, repo)
		if err == nil || !strings.Contains(err.Error(), "canary.example") {
			t.Errorf("keychainHoldsNoCredential(%T) = %v, want an error naming the registry", auth, err)
		}
		if err != nil && strings.Contains(err.Error(), "placeholder") {
			t.Errorf("keychainHoldsNoCredential(%T) = %q, which carries the credential", auth, err)
		}
	}
	if err := keychainHoldsNoCredential(authn.NewMultiKeychain(), repo); err != nil {
		t.Errorf("keychainHoldsNoCredential(empty keychain) = %v, want nil", err)
	}
}
