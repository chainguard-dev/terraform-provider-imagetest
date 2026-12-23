# Terraform Provider Image Test

🚨 **This is a work in progress** 🚨

A terraform provider for authoring and executing tests using terraform primitives. Designed to work in conjunction with the [Chainguard Images](https://github.com/chainguard-dev/images) project. I would strongly recommend against using it for anything else.

See [examples](./examples) for usages, and [design](./design.md) for more information about the providers design.


## Testing the provider

Basic acceptance tests:

```
IMAGETEST_ENTRYPOINT_REF=$(KO_DOCKER_REPO=ttl.sh/imagetest ko build ./cmd/entrypoint) \
    TF_ACC=1 \
    go test ./internal/provider/... -count=1 -v
```

This will build and use the entrypoint image, and use it in the test.

Testing the EKS driver takes a _lot_ longer, and creates resources which might cost money. To run these tests, ensure you have AWS auth set up and `eksctl` installed, then run:

```
IMAGETEST_ENTRYPOINT_REF=$(KO_DOCKER_REPO=ttl.sh/imagetest ko build ./cmd/entrypoint) \
    TF_ACC=1 \
    go test -tags=eks ./internal/provider/... -count=1 -v -run=EKS -timeout=30m
```

This will run the EKS tests using your auth, and `eksctl` to manage the cluster.

The test will look like it's doing nothing for ~15-20 minutes, but you can check the progress by using `eksctl get clusters`.

When the cluster is up, you can find its kubeconfig in `$TMPDIR/imagetest-<uid>`, and `eksctl` populates the file (this takes ~10 minutes), use it to interact with the cluster:

```
KUBECONFIG=$TMPDIR/imagetest-<uid> kubectl get nodes
```

When the test completes, it should delete the cluster, but just in case it doesn't, you can delete it with:

```
eksctl delete cluster --force --name=imagetest-<uid>
```

You can also find the cluster in the AWS Console: https://us-west-2.console.aws.amazon.com/eks/home

To reuse the cluster instead of creating a new one each time, you can run the tests with `IMAGETEST_EKS_SKIP_TEARDOWN=true`.

Then, the next time you run the test, find the cluster that the last test created, and add `IMAGETEST_EKS_CLUSTER=imagetest-<uid>` to reuse the cluster.

### Pre-provisioned AWS test roles

By default the EC2 and EKS drivers create the IAM roles they need. For an
account where the runner may not create roles, set these variables to the exact
values that were deployed. Leave them all unset for existing installations.

| Variable | Value |
| --- | --- |
| `IMAGETEST_CHILD_ROLE_ACCOUNT` | The twelve-digit AWS account ID. Turns the mode on. |
| `IMAGETEST_EKS_CLUSTER_ROLE_ARN` | The EKS cluster role, under `/credproducer-child/`. |
| `IMAGETEST_EKS_NODE_ROLE_ARN` | The EKS node role, under `/credproducer-child/`. |
| `IMAGETEST_EKS_NODE_INSTANCE_PROFILE_ARN` | The instance profile that holds the node role. |

The variables only choose which roles are requested. Enforce the limits in the
runner's IAM policy, and check there or at deployment that an EC2 profile holds
the intended role. The EKS driver checks that the node profile holds the node role.

* Only the commercial `aws` partition is supported.
* The EC2 driver creates no IAM resources. It requires `instance_profile_name`
  to launch an instance. An existing instance keeps the profile it has.
* The EKS driver requires all three ARNs. It creates clusters that use access
  entries only, because `aws-auth` can't name a role by an ARN with a path. It
  rejects pod identity associations, which would create roles, and
  `IMAGETEST_EKS_CLUSTER`.
* A node role identifies a node to every cluster that uses it, so one cluster at
  a time may use it. Within one provider process, clusters that share a node role
  run one after another. Across processes, the driver tags each cluster with the
  role it uses. It refuses a role while an enabled region has a cluster with that
  tag, a cluster with an access entry for the role, or an instance whose profile
  holds the role. After a failed or skipped teardown, delete the old cluster
  before the next run.
* Don't map a supplied node role in the `aws-auth` ConfigMap of any cluster. The
  driver can't read that ConfigMap in other clusters, so it doesn't notice such a
  cluster while it has no nodes.
* A profile in `aws_profile` that needs an MFA code (`mfa_serial`) doesn't work,
  because nothing can ask for the code during a run. Put temporary session
  credentials in the environment instead. The driver turns off eksctl's credential
  cache in this mode, so that eksctl can't use an older session.
* Give tests that do not trust each other different node roles, even if they run
  one after another. Credentials taken from a node stay valid until they expire,
  which can be after the node is gone.

An EKS run also needs the following, because it can't create them:

* The runner may call `eks:ListClusters`, `eks:DescribeCluster`,
  `eks:DescribeAccessEntry` and `ec2:DescribeInstances` in every enabled region,
  `ec2:DescribeRegions`, and `iam:ListInstanceProfilesForRole` on the node role.
  A denied call fails the run.
* The runner may call `eks:CreateAccessEntry` on the test clusters and
  `eks:TagResource` on their access entries, because eksctl tags the entry it
  creates for the node role. Without either, the nodes launch but can't join.
* The runner may pass the cluster role to `eks.amazonaws.com` and the node role to
  `ec2.amazonaws.com`.
* The node role has the permissions the VPC CNI needs. The driver sets up no
  separate role for it, and pods get no network without them.
* The service-linked roles for EKS (`AWSServiceRoleForAmazonEKS`) and EC2 Auto
  Scaling (`AWSServiceRoleForAutoScaling`) exist, if the runner may not create
  them. AWS otherwise creates each on first use, so a new account has neither.

Before using the mode, check it with the runner's own credentials. This creates
a cluster, waits for a node to join with the supplied role, runs a pod on it,
deletes the cluster and checks that nothing using the role is left:

```
IMAGETEST_ENTRYPOINT_REF=$(KO_DOCKER_REPO=ttl.sh/imagetest ko build ./cmd/entrypoint) \
    TF_ACC=1 \
    go test -tags=eks ./internal/provider/... -count=1 -v -run=PreProvisionedRoles -timeout=60m
```
