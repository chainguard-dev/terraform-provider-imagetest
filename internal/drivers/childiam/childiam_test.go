package childiam

import (
	"maps"
	"os"
	"strings"
	"testing"
)

const (
	testAccount = "123456789012"
	clusterRole = "arn:aws:iam::123456789012:role/credproducer-child/cluster-0123456789abcdef"
	nodeRole    = "arn:aws:iam::123456789012:role/credproducer-child/node-fedcba9876543210"
	nodeProfile = "arn:aws:iam::123456789012:instance-profile/node-gen1"

	punctuatedProfile = "arn:aws:iam::123456789012:instance-profile/team:ci/a!b/node-gen1"
)

func TestEKS(t *testing.T) {
	all := map[string]string{AccountEnv: testAccount, ClusterRoleEnv: clusterRole, NodeRoleEnv: nodeRole, NodeProfileEnv: nodeProfile}
	for _, tc := range []struct {
		name    string
		set     map[string]string // overrides all
		drop    []string
		want    *EKSRoles
		wantErr string
	}{
		{name: "off", drop: []string{AccountEnv, ClusterRoleEnv, NodeRoleEnv, NodeProfileEnv}},
		{name: "exact ARNs", want: &EKSRoles{ClusterRoleARN: clusterRole, NodeRoleARN: nodeRole, NodeProfileARN: nodeProfile}},
		{name: "punctuation in the profile path", set: map[string]string{NodeProfileEnv: punctuatedProfile}, want: &EKSRoles{ClusterRoleARN: clusterRole, NodeRoleARN: nodeRole, NodeProfileARN: punctuatedProfile}},
		{name: "space in the profile path", set: map[string]string{NodeProfileEnv: "arn:aws:iam::123456789012:instance-profile/team ci/node"}, wantErr: NodeProfileEnv},
		{name: "punctuation in the profile name", set: map[string]string{NodeProfileEnv: "arn:aws:iam::123456789012:instance-profile/team/node:1"}, wantErr: NodeProfileEnv},
		{name: "ARNs without the account", drop: []string{AccountEnv}, wantErr: ClusterRoleEnv},
		{name: "malformed account", set: map[string]string{AccountEnv: "123"}, wantErr: AccountEnv},
		{name: "missing cluster role", drop: []string{ClusterRoleEnv}, wantErr: ClusterRoleEnv},
		{name: "missing node role", drop: []string{NodeRoleEnv}, wantErr: NodeRoleEnv},
		{name: "missing node profile", drop: []string{NodeProfileEnv}, wantErr: NodeProfileEnv},
		{name: "role in another account", set: map[string]string{NodeRoleEnv: strings.Replace(nodeRole, testAccount, "210987654321", 1)}, wantErr: NodeRoleEnv},
		{name: "role outside the path", set: map[string]string{NodeRoleEnv: "arn:aws:iam::123456789012:role/node"}, wantErr: NodeRoleEnv},
		{name: "wildcard role", set: map[string]string{NodeRoleEnv: "arn:aws:iam::123456789012:role/credproducer-child/*"}, wantErr: NodeRoleEnv},
		{name: "role in place of the profile", set: map[string]string{NodeProfileEnv: nodeRole}, wantErr: NodeProfileEnv},
		{name: "one role for both", set: map[string]string{ClusterRoleEnv: nodeRole}, wantErr: "must differ"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := maps.Clone(all)
			maps.Copy(env, tc.set)
			for _, k := range tc.drop {
				delete(env, k)
			}
			for _, k := range []string{AccountEnv, ClusterRoleEnv, NodeRoleEnv, NodeProfileEnv} {
				if v, ok := os.LookupEnv(k); ok {
					t.Setenv(k, v) // restores it after the test
					if err := os.Unsetenv(k); err != nil {
						t.Fatal(err)
					}
				}
			}
			for k, v := range env {
				t.Setenv(k, v)
			}
			got, err := EKS()
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("EKS() error = %v, want one naming %s", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
				t.Fatalf("EKS() = %+v, want %+v", got, tc.want)
			}
		})
	}
}
