# Local testing

To run the acceptance test, have `eksctl` installed and AWS auth set up, then run:

```
TF_ACC=1 go test -tags=eks ./internal/provider/... -count=1 -v -run=EKS -timeout=30m
```

This will use your credentials to spin up an EKS cluster in `us-west-2`, run an image on that cluster, then delete the cluster.

To test with a custom AMI:

```
IMAGETEST_EKS_NODE_AMI=<some AMI you like> \
TF_ACC=1 go test -tags=eks ./internal/provider/... -count=1 -v -run=EKS -timeout=30m
```

To test with custom instance type:

```
IMAGETEST_EKS_NODE_TYPE=m5.2xlarge \
TF_ACC=1 go test -tags=eks ./internal/provider/... -count=1 -v -run=EKS -timeout=30m
```

To test with custom node count:

```
IMAGETEST_EKS_NODE_COUNT=3 \
TF_ACC=1 go test -tags=eks ./internal/provider/... -count=1 -v -run=EKS -timeout=30m
```

To test with custom storage configuration:

```
IMAGETEST_EKS_STORAGE_SIZE=50GB \
IMAGETEST_EKS_STORAGE_TYPE=gp3 \
TF_ACC=1 go test -tags=eks ./internal/provider/... -count=1 -v -run=EKS -timeout=30m
```

To test with multiple custom parameters:

```
IMAGETEST_EKS_NODE_AMI=<some AMI you like> \
IMAGETEST_EKS_NODE_TYPE=m5.4xlarge \
IMAGETEST_EKS_NODE_COUNT=2 \
IMAGETEST_EKS_STORAGE_SIZE=20GB \
IMAGETEST_EKS_STORAGE_TYPE=gp3 \
TF_ACC=1 go test -tags=eks ./internal/provider/... -count=1 -v -run=EKS -timeout=30m
```

## Teardown

Teardown does not drain nodes. It deletes the nodegroup with
`eksctl delete nodegroup --drain=false --wait`, then the cluster with
`eksctl delete cluster --force --wait`. Both are bounded by the driver's
`timeouts.teardown` (default 20m): it is the Teardown context deadline, and
each delete gets the time left before its deadline as eksctl `--timeout`. The
nodegroup delete, including its retry, gets half of the timeout, so the
cluster delete always has at least the other half.

The VPC CNI adds network interfaces to nodes that run many pods. When such a
node shuts down, the CNI detaches the extra interface but the node dies
before deleting it, and a detached interface is not deleted with the
instance. It stays `available`, still in the nodegroup security group, and
the nodegroup stack ends in `DELETE_FAILED` on that security group. So while
the nodegroup delete runs, Teardown deletes the cluster's `available`
interfaces tagged `cluster.k8s.amazonaws.com/name=<cluster>` every 15
seconds, and logs each one it deletes. If the nodegroup delete fails anyway,
it is retried one time.

Only the cluster delete decides the outcome. `delete cluster --wait` removes
any nodegroup stack still present, so a failed nodegroup delete (typically
because Setup failed before the nodegroup stack existed) is logged as a
warning, not a teardown failure. If the cluster delete fails while the
EKS-created cluster security group (`eks-cluster-sg-<cluster>-*`) is still in
the cluster's VPC with nothing attached, Teardown deletes that group and
retries the cluster delete one time. If the cluster delete still fails the
error names the cluster and includes the manual cleanup commands below.

To keep the cluster around after a test run, set `IMAGETEST_EKS_SKIP_TEARDOWN=true`.
Clean it up manually in the same order, so the nodegroup goes without a drain:

```
eksctl delete nodegroup --cluster <cluster> --region us-west-2 --name <ng-...> --drain=false --wait && \
eksctl delete cluster --name <cluster> --region us-west-2 --force --wait
```

The nodegroup name is in the driver's "Created nodegroup" log line, or
`eksctl get nodegroup --cluster <cluster> --region us-west-2`.

If the nodegroup delete fails on its security group ("has a dependent
object"), delete the leftover interfaces and rerun the nodegroup delete:

```
for eni in $(aws ec2 describe-network-interfaces --region us-west-2 \
    --filters Name=status,Values=available Name=tag:cluster.k8s.amazonaws.com/name,Values=<cluster> \
    --query 'NetworkInterfaces[].NetworkInterfaceId' --output text); do
  aws ec2 delete-network-interface --region us-west-2 --network-interface-id $eni
done
```

If the cluster delete fails on the VPC, look for the cluster security group
that EKS left behind, and delete it if it has no network interfaces:

```
aws ec2 describe-security-groups --region us-west-2 \
  --filters Name=group-name,Values=eks-cluster-sg-<cluster>-* \
  --query 'SecurityGroups[].GroupId' --output text
aws ec2 describe-network-interfaces --region us-west-2 --filters Name=group-id,Values=<sg-...>
aws ec2 delete-security-group --region us-west-2 --group-id <sg-...>
```

Then rerun the cluster delete.
