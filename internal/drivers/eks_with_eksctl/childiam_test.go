package ekswitheksctl

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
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

// fakeAWS is one account. Clusters are region/name with their claim tag, and
// instances are region/ID with their profile.
type fakeAWS struct {
	clusters  map[string]string
	instances map[string]string
	err       error
	onCreate  func()
}

type fakeRegion struct {
	*fakeAWS
	region string
}

func (f fakeRegion) DescribeRegions(context.Context, *ec2.DescribeRegionsInput, ...func(*ec2.Options)) (*ec2.DescribeRegionsOutput, error) {
	return &ec2.DescribeRegionsOutput{Regions: []ec2types.Region{{RegionName: aws.String("us-east-1")}, {RegionName: aws.String("us-west-2")}}}, nil
}

func (f fakeRegion) ListClusters(context.Context, *eks.ListClustersInput, ...func(*eks.Options)) (*eks.ListClustersOutput, error) {
	out := &eks.ListClustersOutput{}
	for key := range f.clusters {
		if name, ok := strings.CutPrefix(key, f.region+"/"); ok {
			out.Clusters = append(out.Clusters, name)
		}
	}
	return out, f.err
}

func (f fakeRegion) DescribeCluster(_ context.Context, in *eks.DescribeClusterInput, _ ...func(*eks.Options)) (*eks.DescribeClusterOutput, error) {
	return &eks.DescribeClusterOutput{Cluster: &ekstypes.Cluster{Tags: map[string]string{nodeRoleTag: f.clusters[f.region+"/"+*in.Name]}}}, nil
}

func (f fakeRegion) DescribeInstances(_ context.Context, in *ec2.DescribeInstancesInput, _ ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
	out := &ec2.DescribeInstancesOutput{}
	for key, profile := range f.instances {
		if id, ok := strings.CutPrefix(key, f.region+"/"); ok && in.Filters[0].Values[0] == profile {
			out.Reservations = append(out.Reservations, ec2types.Reservation{Instances: []ec2types.Instance{{InstanceId: &id}}})
		}
	}
	return out, nil
}

var errNodes = errors.New("stop when the nodes are requested")

// newProcess forgets every lease, as a new provider process does.
func newProcess(t *testing.T) {
	t.Helper()
	old := nodeRoleLeases
	nodeRoleLeases = map[string]*nodeRoleLease{}
	t.Cleanup(func() { nodeRoleLeases = old })
}

// roleDriver returns a driver whose Setup creates its cluster in account and
// stops with errNodes when it asks for nodes. It records the eksctl calls.
func (f *fakeAWS) roleDriver(node string, deleteErr error) (*driver, *[]string) {
	calls := &[]string{}
	k := &driver{region: "us-west-2", nodeType: "m5.large", nodeCount: 1, childRoles: testRoles(node), tags: map[string]string{nodeRoleTag: "overridden"}}
	k.awsClients = func(context.Context) (awsClients, error) {
		return func(region string) (ec2API, eksAPI) {
			r := fakeRegion{fakeAWS: f, region: region}
			return r, r
		}, nil
	}
	k.run = func(_ context.Context, args ...string) error {
		call := args[0] + " " + args[1]
		*calls = append(*calls, call)
		switch call {
		case "create cluster":
			b, err := os.ReadFile(strings.TrimPrefix(args[2], "--config-file="))
			if err != nil {
				return err
			}
			_, claim, _ := strings.Cut(string(b), `"`+nodeRoleTag+`": "`)
			claim, _, _ = strings.Cut(claim, `"`)
			f.clusters[k.region+"/"+k.clusterName] = claim
			if f.onCreate != nil {
				f.onCreate()
			}
			return nil
		case "create nodegroup":
			return errNodes
		case "delete cluster":
			if deleteErr == nil {
				delete(f.clusters, k.region+"/"+k.clusterName)
			}
		}
		return deleteErr
	}
	return k, calls
}

func newFakeAWS() *fakeAWS {
	return &fakeAWS{clusters: map[string]string{}, instances: map[string]string{}}
}

// TestNodeRoleIsNotShared checks that a second cluster in this process cannot
// use a node role until the first cluster is gone.
func TestNodeRoleIsNotShared(t *testing.T) {
	t.Run("waits for the delete", func(t *testing.T) {
		newProcess(t)
		synctest.Test(t, func(t *testing.T) {
			f := newFakeAWS()
			a, _ := f.roleDriver("node", nil)
			b, calls := f.roleDriver("node", nil)
			if err := a.Setup(t.Context()); !errors.Is(err, errNodes) {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- b.Setup(t.Context()) }()
			synctest.Wait()
			if len(*calls) != 0 {
				t.Fatalf("eksctl %q ran while the first cluster held the node role", *calls)
			}
			if err := a.Teardown(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := <-done; !errors.Is(err, errNodes) {
				t.Fatalf("second Setup = %v, want it to proceed", err)
			}
			if err := b.Teardown(t.Context()); err != nil {
				t.Fatal(err)
			}
		})
	})

	t.Run("different roles do not wait", func(t *testing.T) {
		newProcess(t)
		f := newFakeAWS()
		a, _ := f.roleDriver("node-one", nil)
		b, _ := f.roleDriver("node-two", nil)
		for _, k := range []*driver{a, b} {
			if err := k.Setup(t.Context()); !errors.Is(err, errNodes) {
				t.Fatalf("Setup = %v, want it to proceed", err)
			}
		}
	})

	t.Run("a cancelled wait deletes nothing", func(t *testing.T) {
		newProcess(t)
		f := newFakeAWS()
		a, _ := f.roleDriver("node", nil)
		b, calls := f.roleDriver("node", nil)
		if err := a.Setup(t.Context()); !errors.Is(err, errNodes) {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := b.Setup(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("Setup = %v, want context.Canceled", err)
		}
		if err := b.Teardown(t.Context()); err != nil || len(*calls) != 0 {
			t.Fatalf("Teardown = %v after eksctl %q, want nothing to run", err, *calls)
		}
	})

	for name, end := range map[string]func(*testing.T, *driver){
		"a leaked cluster fails the next at once": func(t *testing.T, k *driver) {
			if err := k.Teardown(t.Context()); err == nil {
				t.Fatal("Teardown succeeded, want the delete failure")
			}
		},
		"a retained cluster fails the next at once": func(_ *testing.T, k *driver) { k.Retain() },
	} {
		t.Run(name, func(t *testing.T) {
			newProcess(t)
			f := newFakeAWS()
			a, _ := f.roleDriver("node", errors.New("DELETE_FAILED"))
			b, calls := f.roleDriver("node", nil)
			if err := a.Setup(t.Context()); !errors.Is(err, errNodes) {
				t.Fatal(err)
			}
			end(t, a)
			if err := b.Setup(t.Context()); err == nil || !strings.Contains(err.Error(), "not deleted") || len(*calls) != 0 {
				t.Fatalf("Setup = %v after eksctl %q, want a refusal", err, *calls)
			}
		})
	}
}

// TestNodeRoleUsedByAnotherProcess checks that a new provider process refuses
// a node role that something in the account still uses.
func TestNodeRoleUsedByAnotherProcess(t *testing.T) {
	roles := testRoles("node")

	for name, end := range map[string]func(*testing.T, *driver){
		"after a failed teardown": func(t *testing.T, k *driver) {
			if err := k.Teardown(t.Context()); err == nil {
				t.Fatal("Teardown succeeded, want the delete failure")
			}
		},
		"after IMAGETEST_EKS_SKIP_TEARDOWN": func(t *testing.T, k *driver) {
			t.Setenv("IMAGETEST_EKS_SKIP_TEARDOWN", "true")
			if err := k.Teardown(t.Context()); err != nil {
				t.Fatal(err)
			}
		},
		"after the process died": func(*testing.T, *driver) {},
	} {
		t.Run(name, func(t *testing.T) {
			newProcess(t)
			f := newFakeAWS()
			a, _ := f.roleDriver("node", errors.New("DELETE_FAILED"))
			a.region = "us-east-1" // the role is global
			if err := a.Setup(t.Context()); !errors.Is(err, errNodes) {
				t.Fatal(err)
			}
			end(t, a)

			newProcess(t)
			b, calls := f.roleDriver("node", nil)
			err := b.Setup(t.Context())
			if err == nil || !strings.Contains(err.Error(), "cluster "+a.clusterName+" in us-east-1") {
				t.Fatalf("Setup = %v, want it to name %s", err, a.clusterName)
			}
			if err := b.Teardown(t.Context()); err != nil || len(*calls) != 0 {
				t.Fatalf("Teardown = %v after eksctl %q, want nothing to run", err, *calls)
			}

			c, _ := f.roleDriver("other", nil)
			if err := c.Setup(t.Context()); !errors.Is(err, errNodes) {
				t.Fatalf("Setup with another role = %v, want it to proceed", err)
			}
		})
	}

	t.Run("a node outlives its cluster", func(t *testing.T) {
		newProcess(t)
		f := newFakeAWS()
		f.instances["us-east-1/i-leaked"] = roles.NodeProfileARN
		k, calls := f.roleDriver("node", nil)
		if err := k.Setup(t.Context()); err == nil || !strings.Contains(err.Error(), "instance i-leaked in us-east-1") || len(*calls) != 0 {
			t.Fatalf("Setup = %v after eksctl %q, want a refusal", err, *calls)
		}
	})

	t.Run("a claim made while the cluster is created", func(t *testing.T) {
		newProcess(t)
		f := newFakeAWS()
		f.onCreate = func() { f.clusters["us-east-1/rival"] = nodeRoleTagValue(roles.NodeRoleARN) }
		k, calls := f.roleDriver("node", nil)
		if err := k.Setup(t.Context()); err == nil || !strings.Contains(err.Error(), "cluster rival in us-east-1") {
			t.Fatalf("Setup = %v, want a refusal", err)
		}
		if err := k.Teardown(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(*calls, ", "); got != "create cluster, delete cluster" {
			t.Fatalf("eksctl calls = %q, want the cluster deleted and no nodes", got)
		}
	})

	t.Run("the account cannot be read", func(t *testing.T) {
		newProcess(t)
		f := newFakeAWS()
		f.err = errors.New("AccessDenied")
		k, calls := f.roleDriver("node", nil)
		if err := k.Setup(t.Context()); !errors.Is(err, f.err) || len(*calls) != 0 {
			t.Fatalf("Setup = %v after eksctl %q, want the lookup error", err, *calls)
		}
	})
}
