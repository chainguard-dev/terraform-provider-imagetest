package ec2

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	"github.com/chainguard-dev/clog"
)

type instance struct {
	client          *ec2.Client
	ami             string
	instanceType    types.InstanceType
	rootVolumeSize  int32
	subnetID        string
	securityGroupID string
	keyName         string
	profileName     string
	userData        string // as cloud-init reads it; base64 encoded at launch
	// terminateOnStop makes a shutdown from inside the instance terminate
	// it, so the deadline boothook frees it rather than stopping it.
	terminateOnStop bool
	sshPort         int32
	tags            []types.Tag

	id       string
	publicIP string
	// publicDNS is the instance's public DNS name, set only when it resolves
	// to publicIP from here (see wait).
	publicDNS string
}

var _ resource = (*instance)(nil)

// addr returns the address to reach the instance at: its public DNS name
// when that resolves to its public IP, so callers whose egress is
// restricted to hostnames can reach it, and its public IP otherwise.
func (i *instance) addr() string {
	if i.publicDNS != "" {
		return i.publicDNS
	}
	return i.publicIP
}

// isAZRetryable reports whether err indicates the availability zone (rather
// than the request itself) is the problem, so the same request is worth
// retrying in a different zone: the AZ is out of capacity for the instance
// type, doesn't offer it, or doesn't exist in this region.
func isAZRetryable(err error) bool {
	apiErr, ok := errors.AsType[smithy.APIError](err)
	if !ok {
		return false
	}
	switch apiErr.ErrorCode() {
	case "InsufficientInstanceCapacity":
		return true
	case "Unsupported":
		// "Your requested instance type (g6.4xlarge) is not supported in
		// your requested Availability Zone (us-west-2d)."
		return strings.Contains(apiErr.ErrorMessage(), "Availability Zone")
	case "InvalidParameterValue":
		// "Value (us-west-2d) for parameter availabilityZone is invalid."
		// (from CreateSubnet in a region without that zone)
		return strings.Contains(apiErr.ErrorMessage(), "availabilityZone")
	}
	return false
}

func (i *instance) runInput() *ec2.RunInstancesInput {
	input := &ec2.RunInstancesInput{
		ImageId:      aws.String(i.ami),
		InstanceType: i.instanceType,
		MinCount:     aws.Int32(1),
		MaxCount:     aws.Int32(1),
		KeyName:      aws.String(i.keyName),
		NetworkInterfaces: []types.InstanceNetworkInterfaceSpecification{{
			DeviceIndex:              aws.Int32(0),
			SubnetId:                 aws.String(i.subnetID),
			AssociatePublicIpAddress: aws.Bool(true),
			Groups:                   []string{i.securityGroupID},
		}},
		BlockDeviceMappings: []types.BlockDeviceMapping{{
			DeviceName: aws.String("/dev/sda1"),
			Ebs: &types.EbsBlockDevice{
				VolumeSize:          aws.Int32(i.rootVolumeSize),
				VolumeType:          types.VolumeTypeGp3,
				DeleteOnTermination: aws.Bool(true),
			},
		}},
		TagSpecifications: []types.TagSpecification{
			{ResourceType: types.ResourceTypeInstance, Tags: i.tags},
			{ResourceType: types.ResourceTypeVolume, Tags: i.tags},
		},
	}

	if i.profileName != "" {
		input.IamInstanceProfile = &types.IamInstanceProfileSpecification{
			Name: aws.String(i.profileName),
		}
	}

	if i.userData != "" {
		input.UserData = aws.String(base64.StdEncoding.EncodeToString([]byte(i.userData)))
	}

	if i.terminateOnStop {
		input.InstanceInitiatedShutdownBehavior = types.ShutdownBehaviorTerminate
	}

	return input
}

func (i *instance) create(ctx context.Context) (Teardown, error) {
	log := clog.FromContext(ctx)

	input := i.runInput()

	// Retry RunInstances to handle IAM eventual consistency.
	// The instance profile may not be immediately available after creation.
	var result *ec2.RunInstancesOutput
	backoff := 2 * time.Second
	for attempt := 1; attempt <= 10; attempt++ {
		var err error
		result, err = i.client.RunInstances(ctx, input)
		if err == nil {
			break
		}

		if apiErr, ok := errors.AsType[smithy.APIError](err); ok {
			code := apiErr.ErrorCode()
			msg := strings.ToLower(apiErr.ErrorMessage())
			isProfileError := strings.Contains(msg, "instance profile") || strings.Contains(msg, "iaminstanceprofile")
			if code == "InvalidParameterValue" && isProfileError {
				log.Debug("instance profile not ready, retrying", "attempt", attempt, "backoff", backoff)
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(backoff):
					backoff = min(backoff*2, 30*time.Second)
					continue
				}
			}
		}
		return nil, fmt.Errorf("launching instance: %w", err)
	}

	if result == nil || len(result.Instances) == 0 || result.Instances[0].InstanceId == nil {
		return nil, fmt.Errorf("no instance returned from launch")
	}

	i.id = *result.Instances[0].InstanceId
	log.Info("launched instance", "id", i.id)

	teardown := func(ctx context.Context) error {
		log := clog.FromContext(ctx)
		log.Info("terminating instance", "id", i.id, "ip", i.publicIP)

		_, err := i.client.TerminateInstances(ctx, &ec2.TerminateInstancesInput{
			InstanceIds:    []string{i.id},
			Force:          aws.Bool(true),
			SkipOsShutdown: aws.Bool(true),
		})
		if err != nil {
			return fmt.Errorf("terminating instance: %w", err)
		}

		// Wait for instance to be fully terminated so ENI is released
		// This allows security group and subnet deletion to succeed
		// Use a large timeout - the parent context controls actual duration
		log.Info("waiting for instance to terminate", "id", i.id)
		waiter := ec2.NewInstanceTerminatedWaiter(i.client)
		if err := waiter.Wait(ctx, &ec2.DescribeInstancesInput{
			InstanceIds: []string{i.id},
		}, time.Hour); err != nil {
			log.Warn("error waiting for instance termination, continuing", "id", i.id, "error", err)
		} else {
			log.Info("instance terminated", "id", i.id)
		}
		return nil
	}

	return teardown, nil
}

func (i *instance) wait(ctx context.Context) error {
	log := clog.FromContext(ctx)

	log.Info("waiting for instance to enter running state", "id", i.id)
	runningWaiter := ec2.NewInstanceRunningWaiter(i.client)
	if err := runningWaiter.Wait(ctx, &ec2.DescribeInstancesInput{
		InstanceIds: []string{i.id},
	}, time.Hour); err != nil {
		return fmt.Errorf("waiting for running state: %w", err)
	}

	log.Info("waiting for instance status checks", "id", i.id)
	statusWaiter := ec2.NewInstanceStatusOkWaiter(i.client)
	if err := statusWaiter.Wait(ctx, &ec2.DescribeInstanceStatusInput{
		InstanceIds: []string{i.id},
	}, time.Hour); err != nil {
		return fmt.Errorf("waiting for status checks: %w", err)
	}

	result, err := i.client.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
		InstanceIds: []string{i.id},
	})
	if err != nil {
		return fmt.Errorf("describing instance: %w", err)
	}

	if len(result.Reservations) == 0 || len(result.Reservations[0].Instances) == 0 {
		return fmt.Errorf("instance not found")
	}

	inst := result.Reservations[0].Instances[0]
	if inst.PublicIpAddress == nil {
		return fmt.Errorf("instance has no public IP")
	}

	i.publicIP = *inst.PublicIpAddress
	name := aws.ToString(inst.PublicDnsName)
	log.Info("instance ready", "id", i.id, "ip", i.publicIP, "dns", name)

	// Inside the instance's VPC, or a peered one, the public DNS name
	// resolves to the private IP, which the security group does not let in.
	// Use the name only where it leads to the public IP.
	if name != "" {
		if resolvesTo(ctx, name, i.publicIP) {
			i.publicDNS = name
		} else {
			log.Info("public DNS name does not resolve to the public IP here, connecting by IP", "dns", name, "ip", i.publicIP)
		}
	}

	log.Info("waiting for SSH to become available", "addr", i.addr())
	if err := waitTCP(ctx, i.addr(), uint16(i.sshPort)); err != nil {
		return fmt.Errorf("waiting for SSH: %w", err)
	}

	return nil
}

// resolvesTo reports whether name resolves to ip from this host. A failed
// lookup counts as not resolving to it.
func resolvesTo(ctx context.Context, name, ip string) bool {
	addrs, err := net.DefaultResolver.LookupHost(ctx, name)
	if err != nil {
		return false
	}
	return slices.Contains(addrs, ip)
}

func waitTCP(ctx context.Context, host string, port uint16) error {
	log := clog.FromContext(ctx)
	target := net.JoinHostPort(host, strconv.Itoa(int(port)))
	dialer := &net.Dialer{Timeout: 3 * time.Second}

	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			conn, err := dialer.DialContext(ctx, "tcp", target)
			if err != nil {
				log.Debug("TCP port not ready", "target", target)
				continue
			}
			_ = conn.Close()
			log.Debug("TCP port ready", "target", target)
			return nil
		}
	}
}
