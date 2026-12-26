package provider

import (
	"encoding/json"
	"os"
	"slices"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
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

// TestTestImages checks the IMAGES the tests get. With the ssh driver's
// load_images_over_ssh, each ref is the tag the driver loads the image
// under, the one name that resolves on the host's daemon afterwards (see
// sshhost.TestLoadedImageResolvesForTests); digest is still the image's,
// and the driver still reads the image by its registry ref. Otherwise refs
// are as resolved.
func TestTestImages(t *testing.T) {
	const (
		hex = "256c88bb066424045021090932d50be93c8e3f2ce3586707702a401b146f3e43"
		ref = "123456789012.dkr.ecr.us-west-2.amazonaws.com/imagetest@sha256:" + hex
	)
	images := TestsImageResource{"canary": ref}
	ssh := func(load bool) *TestsDriversResourceModel {
		return &TestsDriversResourceModel{SSH: &SSHDriverResourceModel{LoadImagesOverSSH: types.BoolValue(load)}}
	}

	for _, tc := range []struct {
		name    string
		driver  DriverResourceModel
		drivers *TestsDriversResourceModel
		want    string
	}{
		{"ssh loading over ssh", DriverSSH, ssh(true), "123456789012.dkr.ecr.us-west-2.amazonaws.com/imagetest:imagetest-sha256-" + hex},
		{"ssh pulling", DriverSSH, ssh(false), ref},
		{"ssh with no driver config", DriverSSH, nil, ref},
		{"another driver", DriverDockerInDocker, ssh(true), ref},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := &TestsResourceModel{Driver: tc.driver, Drivers: tc.drivers, Images: images}
			raw, err := testImagesData(data)
			if err != nil {
				t.Fatalf("testImagesData() = %v", err)
			}
			var got map[string]TestsImagesParsed
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatal(err)
			}
			if got["canary"].Ref != tc.want {
				t.Errorf("IMAGES canary ref = %s, want %s", got["canary"].Ref, tc.want)
			}
			if got["canary"].Digest != "sha256:"+hex {
				t.Errorf("IMAGES canary digest = %s, want the image's digest", got["canary"].Digest)
			}
			imgs, err := data.Images.Resolve()
			if err != nil {
				t.Fatal(err)
			}
			if refs := prePullRefs(imgs); !slices.Equal(refs, []string{ref}) {
				t.Errorf("the driver reads %v, want the registry ref %s", refs, ref)
			}
		})
	}
}

// TestSSHDriverConfigRegistryOptions checks that the ssh driver gets the
// provider's load options, the very slice, so load_images_over_ssh reads
// images with the keychain that publishes the test sandbox, and not the
// shared options with their puller.
func TestSSHDriverConfigRegistryOptions(t *testing.T) {
	tr := TestsResource{
		ropts:    []remote.Option{remote.WithUserAgent("shared")},
		loadOpts: newRegistryOptions(authn.DefaultKeychain),
	}
	cfg, err := tr.sshDriverConfig(&TestsResourceModel{}, &SSHDriverResourceModel{LoadImagesOverSSH: types.BoolValue(true)})
	if err != nil {
		t.Fatalf("sshDriverConfig() = %v", err)
	}
	if len(cfg.RemoteOptions) != len(tr.loadOpts) || &cfg.RemoteOptions[0] != &tr.loadOpts[0] {
		t.Errorf("ssh driver RemoteOptions is not the provider's load options")
	}
}
