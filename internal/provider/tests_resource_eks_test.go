//go:build eks

package provider

import (
	"context"
	"fmt"
	"os"
	"testing"

	"github.com/chainguard-dev/terraform-provider-imagetest/internal/drivers/childiam"
	ekswitheksctl "github.com/chainguard-dev/terraform-provider-imagetest/internal/drivers/eks_with_eksctl"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
)

const eksTestRepo = "ttl.sh/imagetest" // TODO: Don't push to ttl.sh

// basicEKSConfig runs one pod on a cluster with the driver's defaults.
func basicEKSConfig() string {
	return fmt.Sprintf(`
resource "imagetest_tests" "foo" {
  name   = "foo"
  driver = "eks_with_eksctl"

  drivers = {
    eks_with_eksctl = {
      node_ami = %q
    }
  }

  images = {
    foo = "cgr.dev/chainguard/busybox:latest@sha256:c546e746013d75c1fc9bf01b7a645ce7caa1ec46c45cb618c6e28d7b57bccc85"
  }

  tests = [
    {
      name    = "sample"
      image   = "cgr.dev/chainguard/kubectl:latest-dev@sha256:1d8c1f0c437628aafa1bca52c41ff310aea449423cce9b2feae2767ac53c336f"
      content = [{ source = "${path.module}/testdata/TestAccTestsResource" }]
      cmd     = "/imagetest/k3s-in-docker-basic.sh"
    }
  ]

  // Creating the cluster takes ~15m... 🐌
  timeout = "30m"
}
`, os.Getenv("IMAGETEST_EKS_NODE_AMI"))
}

func testEKS(t *testing.T, configs ...string) {
	t.Helper()
	steps := make([]resource.TestStep, 0, len(configs))
	for _, c := range configs {
		steps = append(steps, resource.TestStep{Config: c})
	}
	resource.Test(t, resource.TestCase{
		PreCheck: func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: map[string]func() (tfprotov6.ProviderServer, error){
			"imagetest": providerserver.NewProtocol6WithError(&ImageTestProvider{
				repo: eksTestRepo,
			}),
		},
		Steps: steps,
	})
}

// TestAccTestsResource_PreProvisionedRoles is the live check of the mode: a
// node joins with the supplied role and runs a pod, and nothing that uses the
// role is left. A failed teardown is only a warning, so the test looks for
// itself. Run it with credentials that may not create roles.
func TestAccTestsResource_PreProvisionedRoles(t *testing.T) {
	roles, err := childiam.EKS()
	if err != nil {
		t.Fatal(err)
	}
	if roles == nil {
		t.Skipf("%s is not set", childiam.AccountEnv)
	}
	t.Cleanup(func() {
		if t.Skipped() {
			return
		}
		if err := ekswitheksctl.CheckNodeRoleUnused(context.WithoutCancel(t.Context()), "us-west-2", "", roles); err != nil {
			t.Errorf("after the test: %v", err)
		}
	})
	testEKS(t, basicEKSConfig())
}

func TestAccTestsResource_EKS(t *testing.T) {
	if _, ok := os.LookupEnv(childiam.AccountEnv); ok {
		t.Skipf("%s is set, and it rejects pod identity associations", childiam.AccountEnv)
	}
	nodeAMI := os.Getenv("IMAGETEST_EKS_NODE_AMI")

	// Test with storage configuration and custom tags
	tfWithStorage := fmt.Sprintf(`
resource "imagetest_tests" "foo_with_storage" {
  name   = "foo-with-storage"
  driver = "eks_with_eksctl"

  drivers = {
    eks_with_eksctl = {
      node_ami = %q
      node_type = "m5.4xlarge"
      node_count = 2
      storage = {
        size = "20GB"
        type = "gp3"
      }
      tags = {
        "team"        = "platform"
        "environment" = "test"
      }
    }
  }

  images = {
    foo = "cgr.dev/chainguard/busybox:latest@sha256:c546e746013d75c1fc9bf01b7a645ce7caa1ec46c45cb618c6e28d7b57bccc85"
  }

  tests = [
    {
      name    = "sample"
      image   = "cgr.dev/chainguard/kubectl:latest-dev@sha256:1d8c1f0c437628aafa1bca52c41ff310aea449423cce9b2feae2767ac53c336f"
      content = [{ source = "${path.module}/testdata/TestAccTestsResource" }]
      cmd     = "/imagetest/k3s-in-docker-basic.sh"
    }
  ]

  // Creating the cluster takes ~15m... 🐌
  timeout = "30m"
}
`, nodeAMI)

	tfWithPodIdentityAssociation := fmt.Sprintf(`
resource "imagetest_tests" "foo_with_pod_identity" {
  name   = "foo"
  driver = "eks_with_eksctl"

  drivers = {
    eks_with_eksctl = {
      node_ami = %q
      pod_identity_associations = [
        {
          permission_policy_arn = "arn:aws:iam::aws:policy/AmazonS3ReadOnlyAccess",
          service_account_name = "default",
          namespace = "default",
        },
      ]
    }
  }

  images = {
    foo = "cgr.dev/chainguard/busybox:latest@sha256:c546e746013d75c1fc9bf01b7a645ce7caa1ec46c45cb618c6e28d7b57bccc85"
  }

  tests = [
    {
      name    = "sample"
      image   = "cgr.dev/chainguard/kubectl:latest-dev@sha256:1d8c1f0c437628aafa1bca52c41ff310aea449423cce9b2feae2767ac53c336f"
      content = [{ source = "${path.module}/testdata/TestAccTestsResource" }]
      cmd     = "/imagetest/k3s-in-docker-basic.sh"
    }
  ]

  // Creating the cluster takes ~15m... 🐌
  timeout = "30m"
}
`, nodeAMI)

	testEKS(t, basicEKSConfig(), tfWithStorage, tfWithPodIdentityAssociation)
}
