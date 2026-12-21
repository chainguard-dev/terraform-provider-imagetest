package ekswitheksctl

import (
	"context"
	"os"
	"strings"
	"testing"
)

func TestChildRoles(t *testing.T) {
	t.Setenv("IMAGETEST_CHILD_ROLE_ACCOUNT", "123456789012")
	k := &driver{clusterName: "imagetest-sample", region: "us-west-2", nodeType: "m5.large", nodeCount: 1}
	var configs []string
	k.run = func(_ context.Context, args ...string) error {
		for _, arg := range args {
			if path, ok := strings.CutPrefix(arg, "--config-file="); ok {
				b, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				configs = append(configs, string(b))
			}
		}
		return nil
	}
	if err := k.createCluster(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := k.createNodeGroup(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(configs) != 2 || !strings.Contains(configs[0], "\niam:\n  serviceRoleARN: \"arn:aws:iam::123456789012:role/credproducer-child/imgtest-eks-cluster\"") || !strings.Contains(configs[1], "\n  iam:\n    instanceRoleARN: \"arn:aws:iam::123456789012:role/credproducer-child/imgtest-eks-node\"\n    instanceProfileARN: \"arn:aws:iam::123456789012:instance-profile/imgtest-eks-node\"") {
		t.Fatalf("unexpected configs: %q", configs)
	}
	k.podIdentityAssociations = []*podIdentityAssociation{{}}
	if err := k.Setup(t.Context()); err == nil || !strings.Contains(err.Error(), "pre-provisioned") {
		t.Fatalf("expected early rejection: %v", err)
	}
}
