package ekswitheksctl

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	"github.com/chainguard-dev/clog"
)

// Tag keys identifying the cluster a resource belongs to.
const (
	// cniClusterTag is set by the VPC CNI on the network interfaces it attaches.
	cniClusterTag = "cluster.k8s.amazonaws.com/name"
	// eksctlClusterTag is set by eksctl on its CloudFormation stacks, and from
	// there on the VPC.
	eksctlClusterTag = "alpha.eksctl.io/cluster-name"
	// eksClusterTag is set by EKS on the cluster security group it creates.
	eksClusterTag = "aws:eks:cluster-name"
)

// eniCleanupInterval is how often leftover network interfaces are looked for
// while the nodegroup delete runs. CloudFormation retries deleting the
// nodegroup security group for about 18 minutes before it fails the stack, so
// any interval well below that lets the stack delete succeed on its own.
const eniCleanupInterval = 15 * time.Second

// newEC2Client builds an EC2 client for the region and profile eksctl is run
// with. Throttles are retried with backoff like the ec2 driver does, since the
// request-rate limit is shared with everything else in the account.
func newEC2Client(ctx context.Context, region, profile string) (*ec2.Client, error) {
	opts := []func(*config.LoadOptions) error{
		config.WithRegion(region),
		config.WithRetryer(func() aws.Retryer {
			return retry.NewStandard(func(o *retry.StandardOptions) {
				o.MaxAttempts = 15
				o.MaxBackoff = time.Minute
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
	return ec2.NewFromConfig(cfg), nil
}

// runCleaningENIs runs eksctl with args and, for as long as it runs, deletes
// the cluster's leftover network interfaces every eniCleanupInterval,
// starting right away.
//
// The VPC CNI attaches extra network interfaces to nodes whose pods need more
// IPs than one interface has. When a node shuts down, the CNI sees its pods
// go and detaches the extra interface itself, but the node dies before the
// interface is deleted. An interface that was detached explicitly is not
// covered by DeleteOnTermination, so it stays around, still in the nodegroup
// and cluster security groups. The nodegroup stack then cannot delete its
// security group and ends in DELETE_FAILED.
func (k *driver) runCleaningENIs(ctx context.Context, args ...string) error {
	if k.ec2 == nil {
		return k.run(ctx, args...)
	}

	cleanupCtx, stop := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() {
		t := time.NewTicker(eniCleanupInterval)
		defer t.Stop()
		for {
			k.deleteLeftoverENIs(cleanupCtx)
			select {
			case <-cleanupCtx.Done():
				return
			case <-t.C:
			}
		}
	})

	err := k.run(ctx, args...)
	stop()
	wg.Wait()
	return err
}

// isLeftoverENI reports whether eni is a detached interface the VPC CNI
// attached to one of cluster's nodes.
func isLeftoverENI(cluster string, eni types.NetworkInterface) bool {
	return eni.Status == types.NetworkInterfaceStatusAvailable && hasTag(eni.TagSet, cniClusterTag, cluster)
}

// deleteLeftoverENIs deletes the cluster's leftover network interfaces, see
// runCleaningENIs. Failures are logged and otherwise ignored, the next call
// tries again.
func (k *driver) deleteLeftoverENIs(ctx context.Context) {
	log := clog.FromContext(ctx)

	out, err := k.ec2.DescribeNetworkInterfaces(ctx, &ec2.DescribeNetworkInterfacesInput{
		Filters: []types.Filter{
			{Name: aws.String("status"), Values: []string{string(types.NetworkInterfaceStatusAvailable)}},
			{Name: aws.String("tag:" + cniClusterTag), Values: []string{k.clusterName}},
		},
	})
	if err != nil {
		if ctx.Err() == nil {
			log.Warnf("Listing leftover network interfaces of EKS cluster %s: %v", k.clusterName, err)
		}
		return
	}

	for _, eni := range out.NetworkInterfaces {
		// Checked again although the filters match already, so that an
		// interface in use is never deleted, whatever the API returns.
		if !isLeftoverENI(k.clusterName, eni) {
			continue
		}
		id := aws.ToString(eni.NetworkInterfaceId)
		_, err := k.ec2.DeleteNetworkInterface(ctx, &ec2.DeleteNetworkInterfaceInput{NetworkInterfaceId: eni.NetworkInterfaceId})
		switch {
		case err == nil:
			log.Infof("Deleted leftover network interface %s of EKS cluster %s", id, k.clusterName)
		case ctx.Err() != nil:
			return
		case isGoneOrInUse(err):
			// Deleted by someone else, or attached again since it was listed.
			log.Debugf("Skipping network interface %s of EKS cluster %s: %v", id, k.clusterName, err)
		default:
			log.Warnf("Deleting leftover network interface %s of EKS cluster %s: %v", id, k.clusterName, err)
		}
	}
}

// isGoneOrInUse reports whether err says a network interface does not exist
// or is attached.
func isGoneOrInUse(err error) bool {
	apiErr, ok := errors.AsType[smithy.APIError](err)
	if !ok {
		return false
	}
	return apiErr.ErrorCode() == "InvalidNetworkInterfaceID.NotFound" || strings.Contains(apiErr.ErrorMessage(), "in use")
}

// isClusterSG reports whether sg is the security group EKS created for
// cluster. Only groups in the cluster's own VPC are passed in, so the name
// prefix cannot match another cluster's group.
func isClusterSG(cluster string, sg types.SecurityGroup) bool {
	return hasTag(sg.Tags, eksClusterTag, cluster) || strings.HasPrefix(aws.ToString(sg.GroupName), "eks-cluster-sg-"+cluster+"-")
}

// deleteOrphanedClusterSGs deletes the cluster security group EKS created,
// if it is still in the cluster's VPC with no network interfaces attached,
// and reports whether it deleted one. EKS normally deletes this group with
// the cluster, but it has been seen left behind, which keeps the VPC and so
// the cluster stack from being deleted.
func (k *driver) deleteOrphanedClusterSGs(ctx context.Context) bool {
	if k.ec2 == nil {
		return false
	}
	log := clog.FromContext(ctx)

	vpcs, err := k.ec2.DescribeVpcs(ctx, &ec2.DescribeVpcsInput{
		Filters: []types.Filter{{Name: aws.String("tag:" + eksctlClusterTag), Values: []string{k.clusterName}}},
	})
	if err != nil {
		log.Warnf("Listing the VPC of EKS cluster %s: %v", k.clusterName, err)
		return false
	}

	deleted := false
	for _, vpc := range vpcs.Vpcs {
		sgs, err := k.ec2.DescribeSecurityGroups(ctx, &ec2.DescribeSecurityGroupsInput{
			Filters: []types.Filter{{Name: aws.String("vpc-id"), Values: []string{aws.ToString(vpc.VpcId)}}},
		})
		if err != nil {
			log.Warnf("Listing security groups of EKS cluster %s in %s: %v", k.clusterName, aws.ToString(vpc.VpcId), err)
			continue
		}
		for _, sg := range sgs.SecurityGroups {
			if !isClusterSG(k.clusterName, sg) {
				continue
			}
			id := aws.ToString(sg.GroupId)
			enis, err := k.ec2.DescribeNetworkInterfaces(ctx, &ec2.DescribeNetworkInterfacesInput{
				Filters: []types.Filter{{Name: aws.String("group-id"), Values: []string{id}}},
			})
			if err != nil {
				log.Warnf("Listing network interfaces in security group %s of EKS cluster %s: %v", id, k.clusterName, err)
				continue
			}
			if len(enis.NetworkInterfaces) > 0 {
				log.Infof("Keeping security group %s of EKS cluster %s, %d network interfaces are still in it", id, k.clusterName, len(enis.NetworkInterfaces))
				continue
			}
			if _, err := k.ec2.DeleteSecurityGroup(ctx, &ec2.DeleteSecurityGroupInput{GroupId: sg.GroupId}); err != nil {
				log.Warnf("Deleting orphaned security group %s of EKS cluster %s: %v", id, k.clusterName, err)
				continue
			}
			log.Infof("Deleted orphaned security group %s of EKS cluster %s", id, k.clusterName)
			deleted = true
		}
	}
	return deleted
}

func hasTag(tags []types.Tag, key, value string) bool {
	for _, t := range tags {
		if aws.ToString(t.Key) == key && aws.ToString(t.Value) == value {
			return true
		}
	}
	return false
}
