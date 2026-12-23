package ekswitheksctl

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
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
}

// awsClients returns the clients for one region.
type awsClients func(region string) (ec2API, eksAPI)

func newAWSClients(ctx context.Context, region, profile string) (awsClients, error) {
	opts := []func(*config.LoadOptions) error{
		config.WithRegion(region),
		config.WithRetryer(func() aws.Retryer {
			return retry.NewStandard(func(o *retry.StandardOptions) {
				o.MaxAttempts = 10
				o.MaxBackoff = 30 * time.Second
			})
		}),
	}
	if profile != "" {
		opts = append(opts, config.WithSharedConfigProfile(profile))
	}
	cfg, err := config.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("loading AWS configuration: %w", err)
	}
	return func(region string) (ec2API, eksAPI) {
		return ec2.NewFromConfig(cfg, func(o *ec2.Options) { o.Region = region }),
			eks.NewFromConfig(cfg, func(o *eks.Options) { o.Region = region })
	}, nil
}

// checkNodeRoleUnused fails if a cluster other than k's own claims the node
// role, or an instance holds its profile. A role is global, so it looks in
// every region the account has enabled. It fails if it cannot look.
//
// Setup calls it before it creates the cluster and again before it creates the
// nodes. The first call avoids a wasted cluster. The second closes the race
// between two processes: both clusters carry their claim by then, so whichever
// process checks last sees the other's. Neither has a node before it passes.
func (k *driver) checkNodeRoleUnused(ctx context.Context) error {
	clients, err := k.awsClients(ctx)
	if err != nil {
		return err
	}
	home, _ := clients(k.region)
	regions, err := home.DescribeRegions(ctx, &ec2.DescribeRegionsInput{})
	if err != nil {
		return fmt.Errorf("listing regions to check for users of node role %s: %w", k.childRoles.NodeRoleARN, err)
	}
	var users []string
	for _, r := range regions.Regions {
		region := aws.ToString(r.RegionName)
		ec2Client, eksClient := clients(region)
		found, err := nodeRoleUsers(ctx, ec2Client, eksClient, k.childRoles, k.clusterName)
		if err != nil {
			return fmt.Errorf("checking %s for users of node role %s: %w", region, k.childRoles.NodeRoleARN, err)
		}
		for _, f := range found {
			users = append(users, f+" in "+region)
		}
	}
	if len(users) > 0 {
		return fmt.Errorf("node role %s is already in use by %s; delete it, or use a different role", k.childRoles.NodeRoleARN, strings.Join(users, ", "))
	}
	return nil
}

func nodeRoleUsers(ctx context.Context, ec2Client ec2API, eksClient eksAPI, roles *childiam.EKSRoles, own string) ([]string, error) {
	var users []string
	claim := nodeRoleTagValue(roles.NodeRoleARN)

	clusters := eks.NewListClustersPaginator(eksClient, &eks.ListClustersInput{})
	for clusters.HasMorePages() {
		page, err := clusters.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("listing clusters: %w", err)
		}
		for _, name := range page.Clusters {
			if name == own {
				continue
			}
			out, err := eksClient.DescribeCluster(ctx, &eks.DescribeClusterInput{Name: aws.String(name)})
			if _, gone := errors.AsType[*ekstypes.ResourceNotFoundException](err); gone {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("describing cluster %s: %w", name, err)
			}
			if out.Cluster != nil && out.Cluster.Tags[nodeRoleTag] == claim {
				users = append(users, "cluster "+name)
			}
		}
	}

	// A node can outlive its cluster, or belong to one without the tag.
	instances := ec2.NewDescribeInstancesPaginator(ec2Client, &ec2.DescribeInstancesInput{
		Filters: []ec2types.Filter{
			{Name: aws.String("iam-instance-profile.arn"), Values: []string{roles.NodeProfileARN}},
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
				users = append(users, "instance "+aws.ToString(i.InstanceId))
			}
		}
	}
	return users, nil
}
