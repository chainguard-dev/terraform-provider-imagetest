package provider

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chainguard-dev/terraform-provider-imagetest/internal/drivers/childiam"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"go.opentelemetry.io/otel/trace/noop"
)

// TestRejectedEKSRolesLeaveReusedClusterAlone runs the provider's whole
// attempt, including the teardown that follows a failed setup, against a
// cluster selected for reuse. A request rejected for its role inputs must not
// run eksctl at all: teardown would delete that cluster.
func TestRejectedEKSRolesLeaveReusedClusterAlone(t *testing.T) {
	const role = "arn:aws:iam::123456789012:role/credproducer-child/"
	valid := map[string]string{
		childiam.AccountEnv:     "123456789012",
		childiam.ClusterRoleEnv: role + "cluster-0123456789abcdef",
		childiam.NodeRoleEnv:    role + "node-fedcba9876543210",
		childiam.NodeProfileEnv: "arn:aws:iam::123456789012:instance-profile/node-gen1",
	}
	with := func(k, v string) map[string]string {
		env := map[string]string{k: v}
		for name, value := range valid {
			if name != k {
				env[name] = value
			}
		}
		return env
	}
	podIdentity := &EKSWithEksctlDriverResourceModel{
		PodIdentityAssociations: []*EKSWithEksctlPodIdentityAssociationResourceModule{{
			ServiceAccountName:  types.StringValue("sa"),
			Namespace:           types.StringValue("ns"),
			PermissionPolicyARN: types.StringValue("arn:aws:iam::aws:policy/ReadOnlyAccess"),
		}},
	}

	for _, tc := range []struct {
		name     string
		env      map[string]string
		cfg      *EKSWithEksctlDriverResourceModel
		wantErr  string
		wantRuns bool
	}{
		// The control: without the mode, a failed setup does tear down.
		{name: "mode off", wantErr: "eksctl", wantRuns: true},
		{name: "malformed account", env: with(childiam.AccountEnv, "123"), wantErr: childiam.AccountEnv},
		{name: "malformed node role", env: with(childiam.NodeRoleEnv, role+"*"), wantErr: childiam.NodeRoleEnv},
		{name: "pod identity", env: valid, cfg: podIdentity, wantErr: "pod identity"},
		{name: "reuse", env: valid, wantErr: "IMAGETEST_EKS_CLUSTER"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin, calls := t.TempDir(), filepath.Join(t.TempDir(), "calls")
			script := "#!/bin/sh\necho \"$@\" >> \"$EKSCTL_CALLS\"\nexit 1\n"
			if err := os.WriteFile(filepath.Join(bin, "eksctl"), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("EKSCTL_CALLS", calls)
			t.Setenv("DOCKER_CONFIG", t.TempDir())
			t.Setenv("TMPDIR", t.TempDir())
			t.Setenv("IMAGETEST_EKS_CLUSTER", "long-lived")
			for _, k := range []string{"IMAGETEST_EKS_SKIP_TEARDOWN", "IMAGETEST_SKIP_TEARDOWN", "IMAGETEST_SKIP_TEARDOWN_ON_FAILURE"} {
				t.Setenv(k, "")
			}
			for _, k := range []string{childiam.AccountEnv, childiam.ClusterRoleEnv, childiam.NodeRoleEnv, childiam.NodeProfileEnv} {
				if v, ok := os.LookupEnv(k); ok {
					t.Setenv(k, v) // restores it after the test
					if err := os.Unsetenv(k); err != nil {
						t.Fatal(err)
					}
				}
			}
			for k, v := range tc.env {
				t.Setenv(k, v)
			}

			repo, err := name.NewRepository("registry.example.com/imagetest")
			if err != nil {
				t.Fatal(err)
			}
			cfg := tc.cfg
			if cfg == nil {
				cfg = &EKSWithEksctlDriverResourceModel{}
			}
			tr := &TestsResource{repo: repo}
			ds := tr.doAttempt(t.Context(), &TestsResourceModel{
				Id:      types.StringValue("eks-roles-test"),
				Driver:  DriverEKSWithEksctl,
				Drivers: &TestsDriversResourceModel{EKSWithEksctl: cfg},
			}, nil, noop.NewTracerProvider().Tracer(""), func() bool { return true })

			if !ds.HasError() || !strings.Contains(ds.Errors()[0].Detail(), tc.wantErr) {
				t.Fatalf("doAttempt() = %v, want an error naming %q", ds, tc.wantErr)
			}
			got, err := os.ReadFile(calls)
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if tc.wantRuns {
				if !strings.Contains(string(got), "delete cluster --name long-lived") {
					t.Fatalf("eksctl calls = %q, want the reused cluster's delete", got)
				}
			} else if len(got) != 0 {
				t.Fatalf("eksctl was run for a rejected request:\n%s", got)
			}
		})
	}
}
