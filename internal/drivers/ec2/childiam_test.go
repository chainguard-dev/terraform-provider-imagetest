package ec2

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
)

func TestChildRole(t *testing.T) {
	for _, id := range []string{"", "123", "123456789012:role/*"} {
		t.Setenv("IMAGETEST_CHILD_ROLE_ACCOUNT", id)
		if configureChildRole(&iam.CreateRoleInput{}) == nil {
			t.Fatal("invalid account accepted")
		}
	}
	t.Setenv("IMAGETEST_CHILD_ROLE_ACCOUNT", "123456789012")
	in := &iam.CreateRoleInput{}
	if err := configureChildRole(in); err != nil {
		t.Fatal(err)
	}
	if aws.ToString(in.Path) != "/credproducer-child/" || aws.ToString(in.PermissionsBoundary) != "arn:aws:iam::123456789012:policy/landing-zone-credproducer-child-boundary" {
		t.Fatal("missing child path or boundary")
	}
}
