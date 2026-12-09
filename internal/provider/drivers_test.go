package provider

import (
	"os"
	"slices"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// TestLoadDriverK3sInDockerKubeconfigCleanup checks that the temp file
// LoadDriver reserves for the k3s_in_docker kubeconfig does not outlive the
// driver: it is removed by Teardown, and not left behind when LoadDriver
// itself fails. Neither path needs docker: Teardown of a driver that was
// never set up has nothing on its stack.
func TestLoadDriverK3sInDockerKubeconfigCleanup(t *testing.T) {
	tests := []struct {
		name     string
		cfg      *K3sInDockerDriverResourceModel
		wantLoad bool // LoadDriver returns a driver
	}{{
		name:     "teardown removes the kubeconfig file",
		cfg:      &K3sInDockerDriverResourceModel{},
		wantLoad: true,
	}, {
		name: "invalid setup timeout leaves no kubeconfig file",
		cfg: &K3sInDockerDriverResourceModel{
			Timeouts: &DriverTimeoutsResourceModel{Setup: types.StringValue("not-a-duration")},
		},
	}}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			t.Setenv("TMPDIR", tmp)
			ctx := t.Context()

			repo, err := name.NewRepository("registry.example.com/imagetest")
			if err != nil {
				t.Fatalf("parsing repository: %v", err)
			}
			tr := TestsResource{repo: repo}
			dr, err := tr.LoadDriver(ctx, &TestsResourceModel{
				Id:      types.StringValue("k3s-cleanup-test"),
				Driver:  DriverK3sInDocker,
				Drivers: &TestsDriversResourceModel{K3sInDocker: tc.cfg},
			})
			if (err == nil) != tc.wantLoad {
				t.Fatalf("LoadDriver(cfg=%+v): got err=%v, want success=%t", tc.cfg, err, tc.wantLoad)
			}
			if dr != nil {
				if err := dr.Teardown(ctx); err != nil {
					t.Errorf("Teardown: %v", err)
				}
			}

			entries, rerr := os.ReadDir(tmp)
			if rerr != nil {
				t.Fatalf("reading TMPDIR %s: %v", tmp, rerr)
			}
			var left []string
			for _, e := range entries {
				left = append(left, e.Name())
			}
			if len(left) > 0 {
				t.Errorf("cfg=%+v: TMPDIR has leftover entries %v, want none (LoadDriver err=%v)", tc.cfg, left, err)
			}
		})
	}
}

// TestPrePullRefs checks that the driver receives the resolved references
// in a stable order, so logs and pulls are reproducible run to run.
func TestPrePullRefs(t *testing.T) {
	imgs, err := TestsImageResource{
		"b-image": "cgr.dev/chainguard/wolfi-base@sha256:256c88bb066424045021090932d50be93c8e3f2ce3586707702a401b146f3e43",
		"a-image": "cgr.dev/chainguard/busybox:latest@sha256:f7d9063f22547e726221275158930e5033be3c6d8340c6867afb7d0d779fad8d",
	}.Resolve()
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	got := prePullRefs(imgs)
	want := []string{
		"cgr.dev/chainguard/busybox:latest@sha256:f7d9063f22547e726221275158930e5033be3c6d8340c6867afb7d0d779fad8d",
		"cgr.dev/chainguard/wolfi-base@sha256:256c88bb066424045021090932d50be93c8e3f2ce3586707702a401b146f3e43",
	}
	if !slices.Equal(got, want) {
		t.Errorf("prePullRefs() = %v, want %v", got, want)
	}

	if got := prePullRefs(nil); len(got) != 0 {
		t.Errorf("prePullRefs(nil) = %v, want empty", got)
	}
}

// TestEC2DriverModelDecodes checks that an ec2 driver configuration decodes
// into its model, fallback_instance_types included. The schema and the
// model name each attribute separately, and a mismatch between them only
// fails when Terraform decodes a configuration.
func TestEC2DriverModelDecodes(t *testing.T) {
	ctx := t.Context()

	objType := driverResourceSchemaEC2.GetType()
	tfType, ok := objType.TerraformType(ctx).(tftypes.Object)
	if !ok {
		t.Fatalf("ec2 driver schema type is %T, want an object", objType.TerraformType(ctx))
	}

	// Every attribute null, as in a configuration that leaves it out.
	vals := make(map[string]tftypes.Value, len(tfType.AttributeTypes))
	for attr, typ := range tfType.AttributeTypes {
		vals[attr] = tftypes.NewValue(typ, nil)
	}
	vals["instance_type"] = tftypes.NewValue(tftypes.String, "g6f.large")
	vals["fallback_instance_types"] = tftypes.NewValue(tftypes.List{ElementType: tftypes.String}, []tftypes.Value{
		tftypes.NewValue(tftypes.String, "g6.xlarge"),
		tftypes.NewValue(tftypes.String, "g5.xlarge"),
	})

	val, err := objType.ValueFromTerraform(ctx, tftypes.NewValue(tfType, vals))
	if err != nil {
		t.Fatalf("ValueFromTerraform: %v", err)
	}
	obj, ok := val.(types.Object)
	if !ok {
		t.Fatalf("ec2 driver value is %T, want types.Object", val)
	}

	var model EC2DriverResourceModel
	if diags := obj.As(ctx, &model, basetypes.ObjectAsOptions{}); diags.HasError() {
		t.Fatalf("decoding the ec2 driver configuration: %v", diags)
	}

	if got := model.InstanceType.ValueString(); got != "g6f.large" {
		t.Errorf("instance_type = %q, want g6f.large", got)
	}
	var got []string
	for _, v := range model.FallbackTypes {
		got = append(got, v.ValueString())
	}
	if want := []string{"g6.xlarge", "g5.xlarge"}; !slices.Equal(got, want) {
		t.Errorf("fallback_instance_types = %v, want %v", got, want)
	}
}
