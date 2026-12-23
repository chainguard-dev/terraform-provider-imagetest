package ekswitheksctl

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/chainguard-dev/terraform-provider-imagetest/internal/drivers/childiam"
)

// nodeRoleTag marks a cluster as the user of a pre-provisioned node role. The
// tag is part of the create request and lasts as long as the cluster, so it
// outlives the process that made it.
const nodeRoleTag = "imagetest:node-role"

// nodeRoleTagValue is a hash because an ARN can be longer than a tag value and
// can hold a comma, which EKS tags do not accept.
func nodeRoleTagValue(arn string) string {
	sum := sha256.Sum256([]byte(arn))
	return hex.EncodeToString(sum[:])
}

type ec2API interface {
	ec2.DescribeInstancesAPIClient
	DescribeRegions(context.Context, *ec2.DescribeRegionsInput, ...func(*ec2.Options)) (*ec2.DescribeRegionsOutput, error)
}

type eksAPI interface {
	eks.ListClustersAPIClient
	DescribeCluster(context.Context, *eks.DescribeClusterInput, ...func(*eks.Options)) (*eks.DescribeClusterOutput, error)
	DescribeAccessEntry(context.Context, *eks.DescribeAccessEntryInput, ...func(*eks.Options)) (*eks.DescribeAccessEntryOutput, error)
}

// awsClients are the clients for one account. IAM is global, the others are
// per region.
type awsClients struct {
	iam    iam.ListInstanceProfilesForRoleAPIClient
	region func(region string) (ec2API, eksAPI)
}

// loadAWSConfig resolves the settings and credentials eksctl resolves. eksctl
// gets the profile as AWS_PROFILE. Its settings always apply, but its credentials
// lose to access keys and to a web identity token in the environment. The
// credentials of a profile passed to the SDK would win over both, and could be
// for another account, so those two are passed explicitly. A profile set here
// replaces an AWS_PROFILE that this process inherited. Without one, eksctl and the
// SDK both use the inherited AWS_PROFILE.
func loadAWSConfig(ctx context.Context, region, profile string) (aws.Config, error) {
	opts := []func(*config.LoadOptions) error{
		config.WithRegion(region),
		config.WithRetryer(func() aws.Retryer {
			return retry.NewStandard(func(o *retry.StandardOptions) {
				o.MaxAttempts = 10
				o.MaxBackoff = 30 * time.Second
			})
		}),
	}
	env, err := config.NewEnvConfig()
	if err != nil {
		return aws.Config{}, fmt.Errorf("reading AWS environment: %w", err)
	}
	webIdentity := false
	if profile != "" {
		opts = append(opts, config.WithSharedConfigProfile(profile))
		switch {
		case env.Credentials.HasKeys():
			opts = append(opts, config.WithCredentialsProvider(credentials.StaticCredentialsProvider{
				Value:  env.Credentials,
				Source: []aws.CredentialSource{aws.CredentialSourceEnvVars},
			}))
		case env.WebIdentityTokenFilePath != "":
			if env.RoleARN == "" {
				return aws.Config{}, errors.New("AWS_WEB_IDENTITY_TOKEN_FILE is set without AWS_ROLE_ARN")
			}
			webIdentity = true
			// The token is exchanged below, in a call that is not signed.
			opts = append(opts, config.WithCredentialsProvider(aws.AnonymousCredentials{}))
		}
	}
	cfg, err := config.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return aws.Config{}, fmt.Errorf("loading AWS configuration: %w", err)
	}
	if webIdentity {
		cfg.Credentials = aws.NewCredentialsCache(stscreds.NewWebIdentityRoleProvider(
			sts.NewFromConfig(cfg), env.RoleARN, stscreds.IdentityTokenFile(env.WebIdentityTokenFilePath),
			func(o *stscreds.WebIdentityRoleOptions) {
				o.RoleSessionName = env.RoleSessionName
				o.CredentialSources = []aws.CredentialSource{aws.CredentialSourceEnvVarsSTSWebIDToken}
			}))
	}
	return cfg, nil
}

func newAWSClients(ctx context.Context, region, profile string) (*awsClients, error) {
	cfg, err := loadAWSConfig(ctx, region, profile)
	if err != nil {
		return nil, err
	}
	return &awsClients{
		iam: iam.NewFromConfig(cfg),
		region: func(region string) (ec2API, eksAPI) {
			return ec2.NewFromConfig(cfg, func(o *ec2.Options) { o.Region = region }),
				eks.NewFromConfig(cfg, func(o *eks.Options) { o.Region = region })
		},
	}, nil
}

// CheckNodeRoleUnused fails if any cluster or instance in the account uses the
// node role, or if it cannot tell.
func CheckNodeRoleUnused(ctx context.Context, region, profile string, roles *childiam.EKSRoles) error {
	clients, err := newAWSClients(ctx, region, profile)
	if err != nil {
		return err
	}
	return clients.checkNodeRoleUnused(ctx, roles, region, "")
}

// checkNodeRoleUnused fails if a cluster other than own uses the node role, or an
// instance could hold its credentials. A role is global, so it looks in every
// region the account has enabled. It fails if it cannot look.
//
// Setup calls it before it creates the cluster and again before it creates the
// nodes. The first call avoids a wasted cluster. The second closes the race
// between two processes: both clusters carry their claim by then, so whichever
// process checks last sees the other's. Neither has a node before it passes.
//
// AWS does not document how soon ListClusters shows a new cluster. The second
// call comes after own became active, minutes after its claim was accepted, so
// two processes can both pass only if AWS hides a cluster for that long. own
// must be visible itself, which also proves that the check and eksctl use the
// same account.
func (c *awsClients) checkNodeRoleUnused(ctx context.Context, roles *childiam.EKSRoles, home, own string) error {
	profiles, err := nodeRoleProfiles(ctx, c.iam, roles)
	if err != nil {
		return err
	}
	ec2Client, _ := c.region(home)
	regions, err := ec2Client.DescribeRegions(ctx, &ec2.DescribeRegionsInput{})
	if err != nil {
		return fmt.Errorf("listing regions to check for users of node role %s: %w", roles.NodeRoleARN, err)
	}
	var users []string
	ownSeen := own == ""
	for _, r := range regions.Regions {
		region := aws.ToString(r.RegionName)
		ec2Client, eksClient := c.region(region)
		clusters, err := nodeRoleClusters(ctx, eksClient, roles)
		if err != nil {
			return fmt.Errorf("checking %s for users of node role %s: %w", region, roles.NodeRoleARN, err)
		}
		for _, name := range clusters {
			if name == own && region == home {
				ownSeen = true
				continue
			}
			users = append(users, "cluster "+name+" in "+region)
		}
		instances, err := profileInstances(ctx, ec2Client, profiles)
		if err != nil {
			return fmt.Errorf("checking %s for users of node role %s: %w", region, roles.NodeRoleARN, err)
		}
		for _, id := range instances {
			users = append(users, "instance "+id+" in "+region)
		}
	}
	if len(users) > 0 {
		return fmt.Errorf("node role %s is already in use by %s; delete it, or use a different role", roles.NodeRoleARN, strings.Join(users, ", "))
	}
	if !ownSeen {
		return fmt.Errorf("cannot tell whether node role %s is in use: the new cluster %s is not listed in %s with its %s tag", roles.NodeRoleARN, own, home, nodeRoleTag)
	}
	return nil
}

// nodeRoleProfiles returns every instance profile that holds the node role. More
// than one can, and an instance with any of them has the role's credentials. The
// configured profile must be one of them. That also fails credentials for an
// account other than the one the roles are in, because the ARNs name it.
//
// IAM looks a role up by name, without its path, so the role in the
// configured profile is compared with the configured ARN.
func nodeRoleProfiles(ctx context.Context, client iam.ListInstanceProfilesForRoleAPIClient, roles *childiam.EKSRoles) ([]string, error) {
	name := roles.NodeRoleARN[strings.LastIndex(roles.NodeRoleARN, "/")+1:]
	var arns, held []string
	found := false
	profiles := iam.NewListInstanceProfilesForRolePaginator(client, &iam.ListInstanceProfilesForRoleInput{RoleName: aws.String(name)})
	for profiles.HasMorePages() {
		page, err := profiles.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("listing instance profiles of node role %s: %w", roles.NodeRoleARN, err)
		}
		for _, p := range page.InstanceProfiles {
			arn := aws.ToString(p.Arn)
			arns = append(arns, arn)
			if arn != roles.NodeProfileARN {
				continue
			}
			found = true
			for _, r := range p.Roles {
				held = append(held, aws.ToString(r.Arn))
			}
		}
	}
	if !found {
		return nil, fmt.Errorf("instance profile %s does not hold node role %s in the account of the AWS credentials", roles.NodeProfileARN, roles.NodeRoleARN)
	}
	if !slices.Contains(held, roles.NodeRoleARN) {
		return nil, fmt.Errorf("instance profile %s holds role %s, not node role %s", roles.NodeProfileARN, strings.Join(held, ", "), roles.NodeRoleARN)
	}
	return arns, nil
}

// nodeRoleClusters returns the clusters in a region that claim the node role with
// the tag, or that have an access entry for it. The entry finds a cluster made
// without the tag, even while it has no nodes.
func nodeRoleClusters(ctx context.Context, client eksAPI, roles *childiam.EKSRoles) ([]string, error) {
	var names []string
	claim := nodeRoleTagValue(roles.NodeRoleARN)
	clusters := eks.NewListClustersPaginator(client, &eks.ListClustersInput{})
	for clusters.HasMorePages() {
		page, err := clusters.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("listing clusters: %w", err)
		}
		for _, name := range page.Clusters {
			out, err := client.DescribeCluster(ctx, &eks.DescribeClusterInput{Name: aws.String(name)})
			if _, gone := errors.AsType[*ekstypes.ResourceNotFoundException](err); gone {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("describing cluster %s: %w", name, err)
			}
			if out.Cluster == nil {
				return nil, fmt.Errorf("describing cluster %s: empty response", name)
			}
			used := out.Cluster.Tags[nodeRoleTag] == claim
			if !used {
				if used, err = hasAccessEntry(ctx, client, out.Cluster, name, roles.NodeRoleARN); err != nil {
					return nil, err
				}
			}
			if used {
				names = append(names, name)
			}
		}
	}
	return names, nil
}

// hasAccessEntry reports whether a cluster admits the role through an access
// entry. A cluster that never became active, or that uses only aws-auth, has no
// entries and rejects the call.
//
// It can't see a role that someone mapped in aws-auth. Reading that ConfigMap
// needs access inside every cluster, so the README rules the mapping out instead.
func hasAccessEntry(ctx context.Context, client eksAPI, cluster *ekstypes.Cluster, name, role string) (bool, error) {
	switch cluster.Status {
	case ekstypes.ClusterStatusPending, ekstypes.ClusterStatusCreating, ekstypes.ClusterStatusFailed:
		return false, nil
	}
	if cluster.AccessConfig != nil && cluster.AccessConfig.AuthenticationMode == ekstypes.AuthenticationModeConfigMap {
		return false, nil
	}
	_, err := client.DescribeAccessEntry(ctx, &eks.DescribeAccessEntryInput{ClusterName: aws.String(name), PrincipalArn: aws.String(role)})
	if _, none := errors.AsType[*ekstypes.ResourceNotFoundException](err); none {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("reading the access entry for the node role in cluster %s: %w", name, err)
	}
	return true, nil
}

// filterEscaper escapes the characters that are special in an EC2 filter value. An
// IAM path can hold all of them.
var filterEscaper = strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`)

// profileInstances returns the instances in a region that have one of the
// profiles. A node can outlive its cluster, or belong to one without the tag.
func profileInstances(ctx context.Context, client ec2API, profiles []string) ([]string, error) {
	var ids, values []string
	for _, p := range profiles {
		values = append(values, filterEscaper.Replace(p))
	}
	instances := ec2.NewDescribeInstancesPaginator(client, &ec2.DescribeInstancesInput{
		Filters: []ec2types.Filter{
			{Name: aws.String("iam-instance-profile.arn"), Values: values},
			{Name: aws.String("instance-state-name"), Values: []string{"pending", "running", "shutting-down", "stopping", "stopped"}},
		},
	})
	for instances.HasMorePages() {
		page, err := instances.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("listing instances: %w", err)
		}
		for _, r := range page.Reservations {
			for _, i := range r.Instances {
				ids = append(ids, aws.ToString(i.InstanceId))
			}
		}
	}
	return ids, nil
}
