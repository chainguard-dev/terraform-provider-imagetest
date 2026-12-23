package ec2

import (
	"os"
	"strings"
	"testing"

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
