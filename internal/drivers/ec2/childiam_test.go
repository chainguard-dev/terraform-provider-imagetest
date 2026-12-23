package ec2

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/smithy-go/middleware"
	"github.com/chainguard-dev/terraform-provider-imagetest/internal/drivers/childiam"
)

// TestNewDriverPreProvisionedRoles checks that a runner limited to existing
// roles never reaches the path that creates one.
func TestNewDriverPreProvisionedRoles(t *testing.T) {
	launch := Config{VPCID: "vpc-1", AMI: "ami-1"}
	withProfile := launch
	withProfile.InstanceProfileName = "runner-0123456789abcdef"
	existing := Config{ExistingInstance: &ExistingInstance{IP: "192.0.2.1", SSHKey: "/tmp/key"}}

	for _, tc := range []struct {
		name    string
		account string
		unset   bool
		cfg     Config
		wantErr string
	}{
		{name: "mode off still creates a profile", unset: true, cfg: launch},
		{name: "profile supplied", account: "123456789012", cfg: withProfile},
		{name: "existing instance needs no profile", account: "123456789012", cfg: existing},
		{name: "profile missing", account: "123456789012", cfg: launch, wantErr: "instance_profile_name"},
		{name: "empty account", account: "", cfg: withProfile, wantErr: childiam.AccountEnv},
		{name: "malformed account", account: "123456789012:role/*", cfg: withProfile, wantErr: childiam.AccountEnv},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(childiam.AccountEnv, tc.account)
			if tc.unset {
				if err := os.Unsetenv(childiam.AccountEnv); err != nil {
					t.Fatal(err)
				}
			}
			d, err := NewDriver("", tc.cfg, nil, nil)
			if tc.wantErr == "" {
				if err != nil || d == nil {
					t.Fatalf("NewDriver() = %v, %v, want a driver", d, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("NewDriver() error = %v, want one naming %s", err, tc.wantErr)
			}
		})
	}
}

// fakeCalls answers SDK calls before they leave the process.
func fakeCalls(answer func(input any) (any, error)) []func(*middleware.Stack) error {
	return []func(*middleware.Stack) error{func(stack *middleware.Stack) error {
		return stack.Initialize.Add(middleware.InitializeMiddlewareFunc("fake", func(_ context.Context, in middleware.InitializeInput, _ middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
			out, err := answer(in.Parameters)
			return middleware.InitializeOutput{Result: out}, middleware.Metadata{}, err
		}), middleware.Before)
	}}
}

type callerIP struct{}

func (callerIP) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("203.0.113.10")), Header: http.Header{}, Request: req}, nil
}

// TestLaunchWithSuppliedProfile runs Setup up to the launch and checks that EC2
// is asked for the supplied profile, and that IAM is not called at all.
func TestLaunchWithSuppliedProfile(t *testing.T) {
	old := http.DefaultClient.Transport
	http.DefaultClient.Transport = callerIP{}
	t.Cleanup(func() { http.DefaultClient.Transport = old })

	errLaunch := errors.New("stop at the launch")
	errIAM := errors.New("no IAM calls allowed")

	// setup returns the profiles EC2 was asked for, and the error from Setup.
	setup := func(t *testing.T, profile string) ([]string, error) {
		t.Helper()
		var launched []string
		ec2Client := ec2.New(ec2.Options{Region: "us-west-2", APIOptions: fakeCalls(func(input any) (any, error) {
			switch in := input.(type) {
			case *ec2.CreateSecurityGroupInput:
				return &ec2.CreateSecurityGroupOutput{GroupId: aws.String("sg-1")}, nil
			case *ec2.AuthorizeSecurityGroupIngressInput:
				return &ec2.AuthorizeSecurityGroupIngressOutput{}, nil
			case *ec2.DeleteSecurityGroupInput:
				return &ec2.DeleteSecurityGroupOutput{}, nil
			case *ec2.ImportKeyPairInput:
				return &ec2.ImportKeyPairOutput{KeyPairId: aws.String("key-1"), KeyName: in.KeyName}, nil
			case *ec2.DeleteKeyPairInput:
				return &ec2.DeleteKeyPairOutput{}, nil
			case *ec2.CreateSubnetInput:
				return &ec2.CreateSubnetOutput{Subnet: &types.Subnet{SubnetId: aws.String("subnet-1")}}, nil
			case *ec2.ModifySubnetAttributeInput:
				return &ec2.ModifySubnetAttributeOutput{}, nil
			case *ec2.DeleteSubnetInput:
				return &ec2.DeleteSubnetOutput{}, nil
			case *ec2.RunInstancesInput:
				name := ""
				if in.IamInstanceProfile != nil {
					name = aws.ToString(in.IamInstanceProfile.Name)
				}
				launched = append(launched, name)
				return nil, errLaunch
			}
			t.Errorf("unexpected EC2 call %T", input)
			return nil, errors.ErrUnsupported
		})})
		iamClient := iam.New(iam.Options{Region: "us-west-2", APIOptions: fakeCalls(func(input any) (any, error) {
			if profile != "" {
				t.Errorf("unexpected IAM call %T", input)
			}
			return nil, errIAM
		})})

		d, err := NewDriver("", Config{VPCID: "vpc-1", AMI: "ami-1", Region: "us-west-2", SubnetCIDR: "10.0.0.0/24", InstanceProfileName: profile}, ec2Client, iamClient)
		if err != nil {
			t.Fatal(err)
		}
		err = d.Setup(t.Context())
		if err := d.Teardown(t.Context()); err != nil {
			t.Errorf("Teardown = %v", err)
		}
		return launched, err
	}

	t.Run("supplied", func(t *testing.T) {
		t.Setenv(childiam.AccountEnv, "123456789012")
		launched, err := setup(t, "runner-0123456789abcdef")
		if !errors.Is(err, errLaunch) || !slices.Equal(launched, []string{"runner-0123456789abcdef"}) {
			t.Fatalf("Setup = %v after launches with profiles %q, want one with the supplied profile and no IAM call", err, launched)
		}
	})

	// Without the mode the driver does call IAM, so the check above can fail.
	t.Run("mode off", func(t *testing.T) {
		t.Setenv(childiam.AccountEnv, "")
		if err := os.Unsetenv(childiam.AccountEnv); err != nil {
			t.Fatal(err)
		}
		launched, err := setup(t, "")
		if !errors.Is(err, errIAM) || len(launched) != 0 {
			t.Fatalf("Setup = %v after launches with profiles %q, want it to stop at IAM", err, launched)
		}
	})
}
