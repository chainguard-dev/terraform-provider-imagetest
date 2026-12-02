package ekswitheksctl

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
)

type fakeENI struct {
	id, status string
	tags       map[string]string
}

type fakeSG struct {
	id, name string
	tags     map[string]string
	enis     int // network interfaces in the group
}

// fakeEC2 answers the EC2 query API actions the teardown cleanup uses, from
// the interfaces, VPCs and security groups it is set up with. Listings ignore
// the request filters, except for the per-group interface lookup, so that the
// client-side checks are exercised. Deleted interfaces disappear from later
// listings.
type fakeEC2 struct {
	t    *testing.T
	enis []fakeENI
	vpcs []string
	sgs  []fakeSG

	mu      sync.Mutex
	deleted []string            // IDs of deleted interfaces and groups, in order
	filters []map[string]string // filters of each interface listing
	deletes chan string         // receives each deleted interface ID, if set
}

const ec2NS = `xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"`

func (f *fakeEC2) client() *ec2.Client {
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	f.t.Cleanup(srv.Close)
	return ec2.NewFromConfig(aws.Config{
		Region:           "us-west-2",
		Credentials:      credentials.NewStaticCredentialsProvider("test", "test", ""),
		RetryMaxAttempts: 1,
	}, func(o *ec2.Options) {
		o.BaseEndpoint = aws.String(srv.URL)
	})
}

func (f *fakeEC2) deletedIDs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.deleted)
}

func (f *fakeEC2) serve(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		f.t.Errorf("parsing request form: %v", err)
	}
	filters := map[string]string{}
	for i := 1; r.Form.Has(fmt.Sprintf("Filter.%d.Name", i)); i++ {
		filters[r.Form.Get(fmt.Sprintf("Filter.%d.Name", i))] = r.Form.Get(fmt.Sprintf("Filter.%d.Value.1", i))
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	var b strings.Builder
	switch action := r.Form.Get("Action"); action {
	case "DescribeNetworkInterfaces":
		b.WriteString(`<DescribeNetworkInterfacesResponse ` + ec2NS + `><networkInterfaceSet>`)
		if group, ok := filters["group-id"]; ok {
			for _, sg := range f.sgs {
				if sg.id != group {
					continue
				}
				for i := range sg.enis {
					fmt.Fprintf(&b, `<item><networkInterfaceId>eni-%s-%d</networkInterfaceId><status>in-use</status></item>`, sg.id, i)
				}
			}
		} else {
			f.filters = append(f.filters, filters)
			for _, eni := range f.enis {
				if !slices.Contains(f.deleted, eni.id) {
					fmt.Fprintf(&b, `<item><networkInterfaceId>%s</networkInterfaceId><status>%s</status>%s</item>`, eni.id, eni.status, tagSet(eni.tags))
				}
			}
		}
		b.WriteString(`</networkInterfaceSet></DescribeNetworkInterfacesResponse>`)
	case "DeleteNetworkInterface":
		id := r.Form.Get("NetworkInterfaceId")
		f.deleted = append(f.deleted, id)
		if f.deletes != nil {
			f.deletes <- id
		}
		b.WriteString(`<DeleteNetworkInterfaceResponse ` + ec2NS + `><return>true</return></DeleteNetworkInterfaceResponse>`)
	case "DescribeVpcs":
		b.WriteString(`<DescribeVpcsResponse ` + ec2NS + `><vpcSet>`)
		for _, vpc := range f.vpcs {
			fmt.Fprintf(&b, `<item><vpcId>%s</vpcId></item>`, vpc)
		}
		b.WriteString(`</vpcSet></DescribeVpcsResponse>`)
	case "DescribeSecurityGroups":
		b.WriteString(`<DescribeSecurityGroupsResponse ` + ec2NS + `><securityGroupInfo>`)
		for _, sg := range f.sgs {
			fmt.Fprintf(&b, `<item><groupId>%s</groupId><groupName>%s</groupName>%s</item>`, sg.id, sg.name, tagSet(sg.tags))
		}
		b.WriteString(`</securityGroupInfo></DescribeSecurityGroupsResponse>`)
	case "DeleteSecurityGroup":
		f.deleted = append(f.deleted, r.Form.Get("GroupId"))
		b.WriteString(`<DeleteSecurityGroupResponse ` + ec2NS + `><return>true</return></DeleteSecurityGroupResponse>`)
	default:
		f.t.Errorf("unexpected EC2 action %q", action)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	_, _ = w.Write([]byte(b.String()))
}

func tagSet(tags map[string]string) string {
	var b strings.Builder
	b.WriteString("<tagSet>")
	for k, v := range tags {
		fmt.Fprintf(&b, "<item><key>%s</key><value>%s</value></item>", k, v)
	}
	b.WriteString("</tagSet>")
	return b.String()
}

// TestDeleteLeftoverENIs checks that only detached interfaces tagged with the
// cluster's own name are deleted, and that the listing asks for just those.
func TestDeleteLeftoverENIs(t *testing.T) {
	f := &fakeEC2{t: t, enis: []fakeENI{
		{id: "eni-leftover", status: "available", tags: map[string]string{cniClusterTag: "imagetest-abc"}},
		{id: "eni-attached", status: "in-use", tags: map[string]string{cniClusterTag: "imagetest-abc"}},
		{id: "eni-other-cluster", status: "available", tags: map[string]string{cniClusterTag: "imagetest-other"}},
		{id: "eni-untagged", status: "available"},
	}}
	k := &driver{clusterName: "imagetest-abc", ec2: f.client()}

	k.deleteLeftoverENIs(context.Background())

	if got, want := f.deletedIDs(), []string{"eni-leftover"}; !slices.Equal(got, want) {
		t.Errorf("deleted %q, want %q", got, want)
	}
	wantFilters := map[string]string{"status": "available", "tag:" + cniClusterTag: "imagetest-abc"}
	if len(f.filters) != 1 || !maps.Equal(f.filters[0], wantFilters) {
		t.Errorf("listing filters = %v, want [%v]", f.filters, wantFilters)
	}
}

// TestRunCleaningENIs checks that leftover interfaces are deleted while the
// nodegroup delete runs, which is what lets the nodegroup stack finish.
func TestRunCleaningENIs(t *testing.T) {
	f := &fakeEC2{t: t, deletes: make(chan string, 1), enis: []fakeENI{
		{id: "eni-leftover", status: "available", tags: map[string]string{cniClusterTag: "imagetest-abc"}},
	}}
	k := &driver{clusterName: "imagetest-abc", ec2: f.client()}
	k.run = func(context.Context, ...string) error {
		select {
		case <-f.deletes:
			return nil
		case <-time.After(10 * time.Second):
			return fmt.Errorf("leftover interface not deleted while the nodegroup delete ran")
		}
	}

	if err := k.runCleaningENIs(context.Background(), "delete", "nodegroup"); err != nil {
		t.Error(err)
	}
}

// TestDeleteOrphanedClusterSGs checks that only the EKS cluster security
// group is deleted, and only with nothing attached to it.
func TestDeleteOrphanedClusterSGs(t *testing.T) {
	tests := []struct {
		name        string
		vpcs        []string
		sgs         []fakeSG
		wantDeleted []string
	}{{
		name: "unattached cluster group is deleted, by tag or by name",
		vpcs: []string{"vpc-1"},
		sgs: []fakeSG{
			{id: "sg-tagged", name: "whatever", tags: map[string]string{eksClusterTag: "imagetest-abc"}},
			{id: "sg-named", name: "eks-cluster-sg-imagetest-abc-123"},
		},
		wantDeleted: []string{"sg-tagged", "sg-named"},
	}, {
		name: "attached cluster group and other groups are kept",
		vpcs: []string{"vpc-1"},
		sgs: []fakeSG{
			{id: "sg-attached", name: "eks-cluster-sg-imagetest-abc-123", enis: 1},
			{id: "sg-nodegroup", name: "eksctl-imagetest-abc-nodegroup-ng-1-SG"},
			{id: "sg-other", name: "eks-cluster-sg-imagetest-abcd-123", tags: map[string]string{eksClusterTag: "imagetest-abcd"}},
		},
	}, {
		name: "nothing is deleted without the cluster's VPC",
		sgs:  []fakeSG{{id: "sg-named", name: "eks-cluster-sg-imagetest-abc-123"}},
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeEC2{t: t, vpcs: tt.vpcs, sgs: tt.sgs}
			k := &driver{clusterName: "imagetest-abc", ec2: f.client()}

			got := k.deleteOrphanedClusterSGs(context.Background())
			if deleted := f.deletedIDs(); !slices.Equal(deleted, tt.wantDeleted) {
				t.Errorf("deleted %q, want %q", deleted, tt.wantDeleted)
			}
			if want := len(tt.wantDeleted) > 0; got != want {
				t.Errorf("deleteOrphanedClusterSGs() = %t, want %t", got, want)
			}
		})
	}
}
