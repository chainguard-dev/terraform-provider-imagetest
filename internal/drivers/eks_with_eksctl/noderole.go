package ekswitheksctl

import (
	"context"
	"fmt"
	"sync"
)

// nodeRoleLease lets one live cluster at a time use a pre-provisioned node
// role. eksctl registers the role as a node of the cluster, so credentials
// taken from one cluster's node would also be accepted by any other cluster
// that uses the role. The lease queues the clusters of this process.
// checkNodeRoleUnused refuses a role that another process still uses.
type nodeRoleLease struct {
	slot chan struct{}
	// leaked is closed when a cluster that uses the role outlives its driver.
	leaked chan struct{}
	once   sync.Once
}

var (
	nodeRoleLeasesMu sync.Mutex
	nodeRoleLeases   = map[string]*nodeRoleLease{} // by role ARN
)

// acquireNodeRole waits until no other cluster in this process uses arn.
func acquireNodeRole(ctx context.Context, arn string) (*nodeRoleLease, error) {
	nodeRoleLeasesMu.Lock()
	l, ok := nodeRoleLeases[arn]
	if !ok {
		l = &nodeRoleLease{slot: make(chan struct{}, 1), leaked: make(chan struct{})}
		nodeRoleLeases[arn] = l
	}
	nodeRoleLeasesMu.Unlock()

	select {
	case <-l.leaked:
		return nil, fmt.Errorf("node role %s is still used by a cluster that was not deleted", arn)
	default:
	}
	select {
	case l.slot <- struct{}{}:
		return l, nil
	case <-l.leaked:
		return nil, fmt.Errorf("node role %s is still used by a cluster that was not deleted", arn)
	case <-ctx.Done():
		return nil, fmt.Errorf("waiting for node role %s, which another cluster is using: %w", arn, ctx.Err())
	}
}

// release ends the lease. If the cluster still exists, the role stays
// unavailable for the life of the process.
func (l *nodeRoleLease) release(deleted bool) {
	if l == nil {
		return
	}
	if !deleted {
		l.once.Do(func() { close(l.leaked) })
		return
	}
	<-l.slot
}
