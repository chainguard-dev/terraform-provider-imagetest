// Package ssh provides an imagetest 'drivers.Tester' implementation that runs
// image tests on a host that already exists, reached over SSH.
//
// # Overview
//
// The driver is for a held machine, such as a GPU host that no cloud offers
// on demand. It creates no infrastructure and builds no cloud clients: a
// broken local cloud profile cannot fail it. The host runs Docker, and the
// driver talks to that daemon over an SSH tunnel.
//
// Lifecycle: Setup -> Run -> Teardown
//
// # Phase: Setup
//
//  1. Reads the private key and the known_hosts file. known_hosts is
//     required: the host is reached by address, often over the internet,
//     and image pulls send the caller's registry credentials over the
//     tunnel. With Config.PullECRWithHostCredentials, every image outside
//     a private ECR registry still does. With Config.LoadImagesOverSSH,
//     none does, but the pin still guards the tunnel the images and tests
//     go over. Every SSH connection, the Docker
//     tunnel and the Go client alike, accepts only the keys the file
//     records for the host and fails on a mismatch. The file is in OpenSSH
//     known_hosts format, as written by `ssh-keyscan -p <port> -t ed25519
//     <host>`; the entry must name the host as given, as [host]:port when
//     the port is not 22. A host rebuild changes the key, so a rebuild also
//     updates the pinned file.
//  2. Opens one SSH connection, so a wrong key or a wrong pin fails here
//     with a clear error. The error is a *SSHConnectionError whose message
//     starts with SSHConnectionFailedPrefix. It covers a down host, a
//     wrong address or port, a refused key, and a host-key pin mismatch;
//     in every case nothing ran on the host, so a caller can tell it from
//     a test that failed.
//  3. With lock_path set, takes an exclusive flock on that file in an SSH
//     session that stays open until Teardown, so runs that share the host
//     run one at a time. A failure of that connection is a
//     *SSHConnectionError too. The wait is bounded by the setup timeout
//     and is recorded as the span event ssh.lock.acquired. Then, since no other
//     run on the same lock can have live containers while the lock is
//     held, removes every container left by an earlier run that held this
//     lock (label imagetest:lock): a guest that died mid-run never
//     reached its own teardown. Runs on no lock or on another lock are
//     left alone, so every run on a host must use the same lock_path. A
//     container that will not go is logged and setup goes on. sshd notices
//     a vanished guest only through keepalives, so the host should set
//     ClientAliveInterval 15 and ClientAliveCountMax 4.
//  4. Runs setup_commands, if any, in one session.
//  5. Logs GPU and NVIDIA driver information if nvidia-smi is present.
//     This is non-fatal.
//  6. Pulls the images under test (Config.PrePullImages, filled by the
//     provider from the resource's images map) into the host's Docker
//     daemon. By default each pull carries the caller's registry
//     credentials for that one request; the host never logs in and never
//     stores a token. With Config.PullECRWithHostCredentials, an image in
//     a private ECR registry is instead pulled by the docker CLI on the
//     host with the host's own AWS credentials through
//     docker-credential-ecr-login, which caches the ECR token under the
//     host user's home. With Config.LoadImagesOverSSH, the driver reads
//     each image from its registry with Config.Registry and loads it
//     over the Docker tunnel, in the archive format docker save writes,
//     which both of Docker's image stores read. It loads only an image for
//     exactly the daemon's OS and architecture at its baseline CPU variant
//     (amd64 v1, arm64 v8), since the Docker API reports no variant: from
//     a multi-arch index, the first of the entries listed for that
//     platform, then of those listed with none, whose own config is for it
//     too, skipping artifacts whose config is not an image config. Its
//     config and layers must have SHA-256 digests, the only ones Docker's
//     load resolves; any other is refused before anything is sent, as is
//     a manifest whose descriptors list download URLs, which may carry
//     signed storage tokens the containerd store would keep on the host,
//     one that names a member twice in an object, one whose config is
//     over 8 MiB or of unknown size, and one served as a generic type that
//     names no manifest media type of its own, unless an index lists it
//     and so gives its type. No
//     credential reaches the host. An image whose config or manifest
//     digest the daemon already has under its loaded name is not sent
//     again, and each load logs its bytes and time. A by-digest image is
//     loaded under the tag imagetest-<algorithm>-<hex> in its repository,
//     since neither store finds a loaded image by the digest it was read
//     by. Its test container
//     runs from that tag, and the provider gives the tests that tag as the
//     image's IMAGES ref. Otherwise images are pulled as given, by digest,
//     never with a platform override: the daemon's own platform is
//     selected from a multi-arch index.
//
// # Phase: Run
//
//  1. Connects to Docker on the host via the SSH tunnel
//  2. Pulls the test image, the same way as in Setup step 5
//  3. Runs the container under a unique name, streaming logs and waiting
//     for exit. The container carries the run's label
//     (imagetest:test-name) and the environment variables
//     IMAGETEST_RUN_LABEL and IMAGETEST_RUN name it, so a test that starts
//     containers through the Docker socket can label them with the run.
//
// # Phase: Teardown
//
// The host is shared and persistent, so teardown touches only containers.
// In order: the test containers this run created, then every container on
// the host carrying the run's label (a sibling the test started dies with
// the run even when its exit trap never fired), then the host lock. The
// lock is released even when the teardown timeout cut the steps before it
// short, so a wedged daemon never leaves the host locked until the
// provider exits. Pulled images stay in the daemon's cache for later runs;
// pruning them is the host operator's job.
//
// With IMAGETEST_SKIP_TEARDOWN set the containers are left in place and
// only the lock is released. IMAGETEST_SKIP_TEARDOWN_ON_FAILURE skips
// Teardown as a whole, so the lock is held until the provider exits. In
// both cases the next run that takes the lock removes the kept containers
// in its stale sweep, so inspect them before starting another locked run.
//
// # Shared code
//
// The SSH, Docker and container code is internal/sshhost, shared with the
// ec2 driver, whose existing_instance mode this driver replaces.
package ssh

import "github.com/chainguard-dev/terraform-provider-imagetest/internal/drivers"

var (
	_ drivers.Tester    = (*driver)(nil)
	_ drivers.Diagnoser = (*driver)(nil)
)
