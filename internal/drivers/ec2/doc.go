// ec2 provides a standard imagetest 'drivers.Tester' implementation for
// performing image tests on AWS EC2 instances.
//
// # Overview
//
// This driver runs container tests on an EC2 instance using Docker over SSH.
// It requires a pre-provisioned VPC with an internet gateway and public routing.
// The driver connects to the instance by its public DNS name when the VPC has
// DNS hostnames enabled and the name resolves to the instance's public IP,
// so callers whose egress is restricted to hostnames can reach it, and by its
// public IP otherwise (inside the VPC the name resolves to the private IP).
//
// Lifecycle: Setup -> Run -> Teardown
//
// # Phase: Setup
//
// The driver creates the following resources in order:
//  1. Subnet - a /24 subnet within the provided VPC (random CIDR, retry on conflict)
//  2. Security Group - allows SSH (port 22) from the caller's public IP only
//  3. Key Pair - ED25519 key generated locally, public key imported to AWS
//  4. Instance Profile - IAM role with ECR read-only access (unless provided)
//  5. Instance - launched with auto-assigned public IP
//
// After launch, the driver waits for:
//   - Instance to reach "running" state
//   - Instance status checks to pass
//   - SSH port to become reachable
//   - Cloud-init to complete (if user_data provided)
//
// # Phase: Run
//
// The driver:
//  1. Connects to Docker on the instance via SSH tunnel
//  2. Pulls the test image. An image in a private ECR registry is pulled by
//     the docker CLI on the instance with the instance profile, which needs
//     docker-credential-ecr-login on the instance (install it with user_data
//     or setup_commands). Other images are pulled with registry auth from
//     the default keychain.
//  3. Runs the container, streaming logs and waiting for exit
//
// # Phase: Teardown
//
// Resources are torn down in reverse creation order using a stack:
//  1. Container removed
//  2. Instance terminated (waits for full termination so ENI is released)
//  3. Instance profile deleted (role detached, profile deleted, role deleted)
//  4. Key pair deleted (AWS key and local file)
//  5. Security group deleted
//  6. Subnet deleted
//
// # When teardown never runs
//
// A run killed outright (for example by CI that kills steps at CG_DEADLINE
// without a signal) runs no teardown, so the instance ends itself. Setup takes
// the run's deadline: the earlier of CG_DEADLINE and the tests resource's
// timeout plus 15 minutes for diagnostics and teardown. The instance is
// launched with shutdown behavior terminate and a cloud-init boothook, added
// as a part of a multipart user_data next to the caller's own, that powers it
// off at that time, which terminates it and frees its subnet. Shutting the
// instance down from inside, for any reason, therefore terminates it. With no
// deadline known, the instance is launched as before and the deadline is 2h
// from Setup. When IMAGETEST_SKIP_TEARDOWN or
// IMAGETEST_SKIP_TEARDOWN_ON_FAILURE may keep the instance for debugging, it
// is launched as before and the deadline is the later of the run's deadline
// and 2h from Setup.
//
// All resources are tagged with imagetest:expires, the deadline in UTC, for
// fallback cleanup: an expired subnet with no network interfaces is unused.
// In GitHub Actions they are also tagged with imagetest:run-id and
// imagetest:run-attempt.
//
// # Shared host code
//
// Everything after the instance is reachable (SSH with an optional pinned
// host key, Docker over SSH, image pulls, the test container and its
// removal, setup commands, GPU info and on_failure diagnostics) lives in
// internal/sshhost and is shared with the ssh driver. Only this driver, and
// only for instances it launches, pulls ECR images with the host's own
// credentials. The ssh driver and existing instance mode always pull with
// the caller's registry credentials.
//
// # Existing Instance Mode (deprecated)
//
// This mode is deprecated in favor of the ssh driver (internal/drivers/ssh),
// which runs the same host code on a host that already exists without
// building AWS clients and requires a pinned host key. It stays for one
// release and is then removed.
//
//	existing_instance = {
//	  ip          = "1.2.3.4"
//	  ssh_key     = "/path/to/key.pem"
//	  known_hosts = "/path/to/known_hosts" # optional
//	}
//
// In this mode, no AWS resources are created or destroyed. The driver still
// builds its EC2 and IAM clients from the ambient AWS configuration, but
// never calls them. With known_hosts set, every SSH connection verifies the
// instance's host key against that file; without it, host keys are not
// checked. Setup pulls the images under test (Config.PrePullImages) into the
// instance's Docker daemon before any test container starts, and Teardown
// removes the test containers; the instance itself is left untouched.
package ec2

import "github.com/chainguard-dev/terraform-provider-imagetest/internal/drivers"

var (
	_ drivers.Tester    = (*driver)(nil)
	_ drivers.Diagnoser = (*driver)(nil)
)
