package ekswitheksctl

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/chainguard-dev/terraform-provider-imagetest/internal/drivers/childiam"
)

func testRoles(node string) *childiam.EKSRoles {
	return &childiam.EKSRoles{
		ClusterRoleARN: "arn:aws:iam::123456789012:role/credproducer-child/cluster-0123456789abcdef",
		NodeRoleARN:    "arn:aws:iam::123456789012:role/credproducer-child/" + node,
		NodeProfileARN: "arn:aws:iam::123456789012:instance-profile/" + node,
	}
}

// TestPreProvisionedRoleConfigs checks what eksctl is asked for with and
// without pre-provisioned roles.
func TestPreProvisionedRoleConfigs(t *testing.T) {
	configs := func(t *testing.T, roles *childiam.EKSRoles) (cluster, nodes string) {
		t.Helper()
		k := &driver{clusterName: "imagetest-sample", region: "us-west-2", nodeType: "m5.large", nodeCount: 1, childRoles: roles}
		var got []string
		k.run = func(_ context.Context, args ...string) error {
			for _, arg := range args {
				if path, ok := strings.CutPrefix(arg, "--config-file="); ok {
					b, err := os.ReadFile(path)
					if err != nil {
						return err
					}
					got = append(got, string(b))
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
		if len(got) != 2 {
			t.Fatalf("got %d configs, want 2", len(got))
		}
		return got[0], got[1]
	}

	cluster, nodes := configs(t, testRoles("node-fedcba9876543210"))
	for _, want := range []string{
		"\niam:\n  serviceRoleARN: \"arn:aws:iam::123456789012:role/credproducer-child/cluster-0123456789abcdef\"\n",
		"\n  authenticationMode: API\n",
	} {
		if !strings.Contains(cluster, want) {
			t.Errorf("cluster config lacks %q:\n%s", want, cluster)
		}
	}
	want := "\n  iam:\n    instanceRoleARN: \"arn:aws:iam::123456789012:role/credproducer-child/node-fedcba9876543210\"\n    instanceProfileARN: \"arn:aws:iam::123456789012:instance-profile/node-fedcba9876543210\"\n  disablePodIMDS: true\n"
	if !strings.Contains(nodes, want) {
		t.Errorf("nodegroup config lacks %q:\n%s", want, nodes)
	}

	cluster, nodes = configs(t, nil)
	for _, unwanted := range []string{"iam:", "accessConfig", "disablePodIMDS"} {
		if strings.Contains(cluster+nodes, unwanted) {
			t.Errorf("default configs contain %q", unwanted)
		}
	}
}

// TestNodeRoleIsNotShared checks that a second cluster cannot use a node role
// until the first cluster is gone.
func TestNodeRoleIsNotShared(t *testing.T) {
	errStop := errors.New("stop after the cluster is requested")
	newDriver := func(node string, deleteErr error) (*driver, *int) {
		creates := new(int)
		k := &driver{region: "us-west-2", nodeType: "m5.large", nodeCount: 1, childRoles: testRoles(node)}
		k.run = func(_ context.Context, args ...string) error {
			if args[0] == "create" {
				*creates++
				return errStop
			}
			return deleteErr
		}
		return k, creates
	}

	t.Run("waits for the delete", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a, _ := newDriver("node-wait", nil)
			b, creates := newDriver("node-wait", nil)
			if err := a.Setup(t.Context()); !errors.Is(err, errStop) {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- b.Setup(t.Context()) }()
			synctest.Wait()
			if *creates != 0 {
				t.Fatal("second cluster was requested while the first held the node role")
			}
			if err := a.Teardown(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := <-done; !errors.Is(err, errStop) || *creates != 1 {
				t.Fatalf("second Setup = %v after %d creates, want it to proceed", err, *creates)
			}
			if err := b.Teardown(t.Context()); err != nil {
				t.Fatal(err)
			}
		})
	})

	t.Run("different roles do not wait", func(t *testing.T) {
		a, _ := newDriver("node-one", nil)
		b, creates := newDriver("node-two", nil)
		if err := errors.Join(a.Setup(t.Context()), b.Setup(t.Context())); !errors.Is(err, errStop) || *creates != 1 {
			t.Fatalf("Setup = %v after %d creates", err, *creates)
		}
	})

	t.Run("a cancelled wait deletes nothing", func(t *testing.T) {
		a, _ := newDriver("node-cancel", nil)
		b, _ := newDriver("node-cancel", nil)
		b.run = func(_ context.Context, args ...string) error {
			t.Errorf("unexpected eksctl %q", args)
			return nil
		}
		if err := a.Setup(t.Context()); !errors.Is(err, errStop) {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := b.Setup(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("Setup = %v, want context.Canceled", err)
		}
		if err := b.Teardown(t.Context()); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("a leaked cluster keeps the role", func(t *testing.T) {
		a, _ := newDriver("node-leak", errors.New("DELETE_FAILED"))
		b, creates := newDriver("node-leak", nil)
		if err := a.Setup(t.Context()); !errors.Is(err, errStop) {
			t.Fatal(err)
		}
		if err := a.Teardown(t.Context()); err == nil {
			t.Fatal("Teardown succeeded, want the delete failure")
		}
		if err := b.Setup(t.Context()); err == nil || !strings.Contains(err.Error(), "not deleted") || *creates != 0 {
			t.Fatalf("Setup = %v after %d creates, want a refusal", err, *creates)
		}
	})
}
