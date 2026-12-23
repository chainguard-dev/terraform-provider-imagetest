package ekswitheksctl

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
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
// instances are region/ID with their profile. profiles are the ones that hold a
// role besides its own, and heldRole is the role they hold if it isn't the usual
// one. entries are region/name with the role that has an access entry, and others
// describe clusters that are not active with the API mode.
type fakeAWS struct {
	entries   map[string]string
	others    map[string]ekstypes.Cluster
	entryErr  error
	clusters  map[string]string
	instances map[string]string
	profiles  []string
	heldRole  string
	account   string
	err       error
	onCreate  func()
}

type fakeRegion struct {
	*fakeAWS
	region string
}

func (f *fakeAWS) ListInstanceProfilesForRole(_ context.Context, in *iam.ListInstanceProfilesForRoleInput, _ ...func(*iam.Options)) (*iam.ListInstanceProfilesForRoleOutput, error) {
	out := &iam.ListInstanceProfilesForRoleOutput{}
	held := "arn:aws:iam::" + f.account + ":role/credproducer-child/" + *in.RoleName
	if f.heldRole != "" {
		held = f.heldRole
	}
	for _, arn := range append([]string{"arn:aws:iam::" + f.account + ":instance-profile/" + *in.RoleName}, f.profiles...) {
		out.InstanceProfiles = append(out.InstanceProfiles, iamtypes.InstanceProfile{Arn: &arn, Roles: []iamtypes.Role{{Arn: &held}}})
	}
	return out, nil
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
	c, ok := f.others[f.region+"/"+*in.Name]
	if !ok {
		c = ekstypes.Cluster{Status: ekstypes.ClusterStatusActive, AccessConfig: &ekstypes.AccessConfigResponse{AuthenticationMode: ekstypes.AuthenticationModeApi}}
	}
	c.Tags = map[string]string{nodeRoleTag: f.clusters[f.region+"/"+*in.Name]}
	return &eks.DescribeClusterOutput{Cluster: &c}, nil
}

func (f fakeRegion) DescribeAccessEntry(_ context.Context, in *eks.DescribeAccessEntryInput, _ ...func(*eks.Options)) (*eks.DescribeAccessEntryOutput, error) {
	key := f.region + "/" + *in.ClusterName
	if f.entryErr != nil {
		return nil, f.entryErr
	}
	if _, ok := f.others[key]; ok {
		return nil, &ekstypes.InvalidRequestException{Message: aws.String("the cluster does not support access entries")}
	}
	if role, ok := f.entries[key]; !ok || role != *in.PrincipalArn {
		return nil, &ekstypes.ResourceNotFoundException{}
	}
	return &eks.DescribeAccessEntryOutput{AccessEntry: &ekstypes.AccessEntry{PrincipalArn: in.PrincipalArn}}, nil
}

func (f fakeRegion) DescribeInstances(_ context.Context, in *ec2.DescribeInstancesInput, _ ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
	out := &ec2.DescribeInstancesOutput{}
	unescape := strings.NewReplacer(`\\`, `\`, `\*`, `*`, `\?`, `?`)
	for key, profile := range f.instances {
		match := func(value string) bool { return unescape.Replace(value) == profile }
		if id, ok := strings.CutPrefix(key, f.region+"/"); ok && slices.ContainsFunc(in.Filters[0].Values, match) {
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
	k.awsClients = func(context.Context) (*awsClients, error) {
		return &awsClients{iam: f, region: func(region string) (ec2API, eksAPI) {
			r := fakeRegion{fakeAWS: f, region: region}
			return r, r
		}}, nil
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
	return &fakeAWS{clusters: map[string]string{}, instances: map[string]string{}, account: "123456789012"}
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

	t.Run("a node with another profile for the role outlives its cluster", func(t *testing.T) {
		newProcess(t)
		f := newFakeAWS()
		f.profiles = []string{"arn:aws:iam::123456789012:instance-profile/replaced"}
		f.instances["us-east-1/i-leaked"] = f.profiles[0]
		k, calls := f.roleDriver("node", nil)
		if err := k.Setup(t.Context()); err == nil || !strings.Contains(err.Error(), "instance i-leaked in us-east-1") || len(*calls) != 0 {
			t.Fatalf("Setup = %v after eksctl %q, want a refusal", err, *calls)
		}
	})

	t.Run("a cluster without the tag or nodes admits the role", func(t *testing.T) {
		newProcess(t)
		f := newFakeAWS()
		f.clusters["us-east-1/untagged"] = ""
		f.entries = map[string]string{"us-east-1/untagged": roles.NodeRoleARN}
		k, calls := f.roleDriver("node", nil)
		if err := k.Setup(t.Context()); err == nil || !strings.Contains(err.Error(), "cluster untagged in us-east-1") || len(*calls) != 0 {
			t.Fatalf("Setup = %v after eksctl %q, want a refusal", err, *calls)
		}
		other, _ := f.roleDriver("other", nil)
		if err := other.Setup(t.Context()); !errors.Is(err, errNodes) {
			t.Fatalf("Setup with another role = %v, want it to proceed", err)
		}
	})

	t.Run("clusters without access entries do not block", func(t *testing.T) {
		newProcess(t)
		f := newFakeAWS()
		f.others = map[string]ekstypes.Cluster{
			"us-east-1/aws-auth": {Status: ekstypes.ClusterStatusActive, AccessConfig: &ekstypes.AccessConfigResponse{AuthenticationMode: ekstypes.AuthenticationModeConfigMap}},
			"us-east-1/pending":  {Status: ekstypes.ClusterStatusPending},
			"us-east-1/creating": {Status: ekstypes.ClusterStatusCreating},
			"us-east-1/failed":   {Status: ekstypes.ClusterStatusFailed},
		}
		for key := range f.others {
			f.clusters[key] = ""
		}
		k, _ := f.roleDriver("node", nil)
		if err := k.Setup(t.Context()); !errors.Is(err, errNodes) {
			t.Fatalf("Setup = %v, want it to proceed", err)
		}
	})

	t.Run("an access entry cannot be read", func(t *testing.T) {
		newProcess(t)
		f := newFakeAWS()
		f.clusters["us-east-1/untagged"] = ""
		f.entryErr = errors.New("AccessDenied")
		k, calls := f.roleDriver("node", nil)
		if err := k.Setup(t.Context()); !errors.Is(err, f.entryErr) || len(*calls) != 0 {
			t.Fatalf("Setup = %v after eksctl %q, want the lookup error", err, *calls)
		}
	})

	t.Run("the credentials are for another account", func(t *testing.T) {
		newProcess(t)
		f := newFakeAWS()
		f.account = "210987654321"
		k, calls := f.roleDriver("node", nil)
		if err := k.Setup(t.Context()); err == nil || !strings.Contains(err.Error(), "does not hold node role") || len(*calls) != 0 {
			t.Fatalf("Setup = %v after eksctl %q, want a refusal", err, *calls)
		}
	})

	t.Run("the profile holds a role with the same name and another path", func(t *testing.T) {
		newProcess(t)
		f := newFakeAWS()
		f.heldRole = "arn:aws:iam::123456789012:role/legacy/node"
		k, calls := f.roleDriver("node", nil)
		if err := k.Setup(t.Context()); err == nil || !strings.Contains(err.Error(), "holds role "+f.heldRole) || len(*calls) != 0 {
			t.Fatalf("Setup = %v after eksctl %q, want a refusal", err, *calls)
		}
	})

	t.Run("an instance whose profile path has filter characters", func(t *testing.T) {
		newProcess(t)
		f := newFakeAWS()
		profile := `arn:aws:iam::123456789012:instance-profile/a\*b?/node`
		f.profiles = []string{profile}
		f.instances["us-east-1/i-1"] = profile
		k, calls := f.roleDriver("node", nil)
		if err := k.Setup(t.Context()); err == nil || !strings.Contains(err.Error(), "instance i-1 in us-east-1") || len(*calls) != 0 {
			t.Fatalf("Setup = %v after eksctl %q, want a refusal", err, *calls)
		}
	})

	t.Run("the new cluster is not visible", func(t *testing.T) {
		newProcess(t)
		f := newFakeAWS()
		f.onCreate = func() { clear(f.clusters) }
		k, calls := f.roleDriver("node", nil)
		if err := k.Setup(t.Context()); err == nil || !strings.Contains(err.Error(), "is not listed in us-west-2") {
			t.Fatalf("Setup = %v, want a refusal", err)
		}
		if got := strings.Join(*calls, ", "); got != "create cluster" {
			t.Fatalf("eksctl calls = %q, want no nodes", got)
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

// TestAWSConfigMatchesEksctl checks that the check for other users of the node
// role gets the credentials eksctl gets: AWS_PROFILE, which is how eksctl is
// given the profile, loses to credentials in the environment but still supplies
// the settings. Setting aws_profile replaces an inherited AWS_PROFILE, which
// otherwise applies to both.
func TestAWSConfigMatchesEksctl(t *testing.T) {
	for _, tc := range []struct {
		name    string
		profile string
		env     map[string]string
		want    aws.CredentialSource
		key     string
	}{
		{name: "only an inherited profile", env: map[string]string{"AWS_PROFILE": "other"}, want: aws.CredentialSourceProfile, key: "profile"},
		{name: "profile only", profile: "other", want: aws.CredentialSourceProfile, key: "profile"},
		{name: "profile and a missing inherited profile", profile: "other", env: map[string]string{"AWS_PROFILE": "missing"}, want: aws.CredentialSourceProfile, key: "profile"},
		{name: "access keys and profile", profile: "other", env: map[string]string{"AWS_ACCESS_KEY_ID": "env", "AWS_SECRET_ACCESS_KEY": "env", "AWS_SESSION_TOKEN": "session"}, want: aws.CredentialSourceEnvVars, key: "env"},
		{name: "access keys and a missing inherited profile", profile: "other", env: map[string]string{"AWS_ACCESS_KEY_ID": "env", "AWS_SECRET_ACCESS_KEY": "env", "AWS_PROFILE": "missing"}, want: aws.CredentialSourceEnvVars, key: "env"},
		{name: "web identity and profile", profile: "other", env: map[string]string{"AWS_WEB_IDENTITY_TOKEN_FILE": "token", "AWS_ROLE_ARN": "arn:aws:iam::123456789012:role/runner"}, want: aws.CredentialSourceEnvVarsSTSWebIDToken},
		{name: "web identity and a missing inherited profile", profile: "other", env: map[string]string{"AWS_WEB_IDENTITY_TOKEN_FILE": "token", "AWS_ROLE_ARN": "arn:aws:iam::123456789012:role/runner", "AWS_PROFILE": "missing"}, want: aws.CredentialSourceEnvVarsSTSWebIDToken},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "aws")
			if err := os.WriteFile(file, []byte("[other]\naws_access_key_id = profile\naws_secret_access_key = profile\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			for _, k := range []string{"AWS_ACCESS_KEY_ID", "AWS_ACCESS_KEY", "AWS_SECRET_ACCESS_KEY", "AWS_SECRET_KEY", "AWS_SESSION_TOKEN", "AWS_WEB_IDENTITY_TOKEN_FILE", "AWS_ROLE_ARN", "AWS_PROFILE", "AWS_DEFAULT_PROFILE"} {
				t.Setenv(k, tc.env[k])
			}
			t.Setenv("AWS_SHARED_CREDENTIALS_FILE", file)
			settings := filepath.Join(t.TempDir(), "config")
			if err := os.WriteFile(settings, []byte("[profile other]\nuse_fips_endpoint = true\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("AWS_CONFIG_FILE", settings)
			t.Setenv("AWS_USE_FIPS_ENDPOINT", "")

			cfg, err := loadAWSConfig(t.Context(), "us-west-2", tc.profile)
			if err != nil {
				t.Fatal(err)
			}
			provider, ok := cfg.Credentials.(aws.CredentialProviderSource)
			if !ok {
				t.Fatalf("%T does not report its source", cfg.Credentials)
			}
			if got := provider.ProviderSources(); !slices.Contains(got, tc.want) {
				t.Fatalf("credential sources = %v, want %v", got, tc.want)
			}
			if got := eks.NewFromConfig(cfg).Options().EndpointOptions.UseFIPSEndpoint; got != aws.FIPSEndpointStateEnabled {
				t.Errorf("FIPS endpoint state = %v, want the profile's setting", got)
			}
			if tc.key == "" {
				return // the token exchange needs AWS
			}
			creds, err := cfg.Credentials.Retrieve(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if creds.AccessKeyID != tc.key || creds.SessionToken != tc.env["AWS_SESSION_TOKEN"] {
				t.Errorf("access key %q with session token %q, want key %q and token %q", creds.AccessKeyID, creds.SessionToken, tc.key, tc.env["AWS_SESSION_TOKEN"])
			}
		})
	}
}

// TestAWSConfigWithMFAProfile checks what the README says about a profile that
// needs an MFA code: it fails, unless the environment supplies the credentials.
func TestAWSConfigWithMFAProfile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(file, []byte(`[profile base]
aws_access_key_id = base
aws_secret_access_key = base
[profile mfa]
role_arn = arn:aws:iam::123456789012:role/runner
source_profile = base
mfa_serial = arn:aws:iam::123456789012:mfa/someone
`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"AWS_ACCESS_KEY_ID", "AWS_ACCESS_KEY", "AWS_SECRET_ACCESS_KEY", "AWS_SECRET_KEY", "AWS_SESSION_TOKEN", "AWS_WEB_IDENTITY_TOKEN_FILE", "AWS_ROLE_ARN", "AWS_PROFILE", "AWS_DEFAULT_PROFILE"} {
		t.Setenv(k, "")
	}
	t.Setenv("AWS_CONFIG_FILE", file)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "none"))

	if _, err := loadAWSConfig(t.Context(), "us-west-2", "mfa"); err == nil || !strings.Contains(err.Error(), "MFA") {
		t.Errorf("loadAWSConfig = %v, want an MFA error", err)
	}

	t.Setenv("AWS_ACCESS_KEY_ID", "env")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "env")
	t.Setenv("AWS_SESSION_TOKEN", "session")
	cfg, err := loadAWSConfig(t.Context(), "us-west-2", "mfa")
	if err != nil {
		t.Fatal(err)
	}
	if creds, err := cfg.Credentials.Retrieve(t.Context()); err != nil || creds.SessionToken != "session" {
		t.Errorf("credentials = %q, %v, want the session from the environment", creds.AccessKeyID, err)
	}
}

// TestEksctlCredentialCache checks that eksctl can't use a cached session in
// place of the credentials the role check uses, and that other runs keep it.
func TestEksctlCredentialCache(t *testing.T) {
	const cache = "EKSCTL_ENABLE_CREDENTIAL_CACHE"
	t.Setenv(cache, "1")
	for _, tc := range []struct {
		name  string
		roles *childiam.EKSRoles
		want  string
	}{
		{name: "pre-provisioned roles", roles: testRoles("node"), want: ""},
		{name: "mode off", want: "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := "unset"
			for _, kv := range (&driver{childRoles: tc.roles}).eksctlEnv() {
				if v, ok := strings.CutPrefix(kv, cache+"="); ok {
					got = v // the last one wins
				}
			}
			if got != tc.want {
				t.Errorf("%s = %q, want %q", cache, got, tc.want)
			}
		})
	}
}
