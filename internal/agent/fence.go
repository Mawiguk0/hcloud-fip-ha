package agent

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
)

// trackedLock wraps the lock of the leader election and remembers when this agent last wrote the lease with
// itself as the holder.
//
// The leader election of client-go notices a lost lease only after the renew deadline, measured from the moment
// it tries again. A process that was frozen for a while (SIGSTOP, a stalled VM) wakes up believing it still
// leads, although another node took over long ago. The age of the last renewal is what tells the two apart.
type trackedLock struct {
	resourcelock.Interface
	now func() time.Time

	mu      sync.Mutex
	renewed time.Time
}

func newTrackedLock(lock resourcelock.Interface) *trackedLock {
	return &trackedLock{Interface: lock, now: time.Now}
}

func (l *trackedLock) Create(ctx context.Context, record resourcelock.LeaderElectionRecord) error {
	return l.write(record, func() error { return l.Interface.Create(ctx, record) })
}

func (l *trackedLock) Update(ctx context.Context, record resourcelock.LeaderElectionRecord) error {
	return l.write(record, func() error { return l.Interface.Update(ctx, record) })
}

func (l *trackedLock) write(record resourcelock.LeaderElectionRecord, do func() error) error {
	// The time before the request counts: the other candidates measure the lease duration from the moment they
	// see the write, which is never earlier than this.
	start := l.now()
	err := do()

	l.mu.Lock()
	defer l.mu.Unlock()
	switch {
	case record.HolderIdentity != l.Identity():
		// The lease is being released.
		l.renewed = time.Time{}
	case err == nil:
		l.renewed = start
	}
	return err
}

// fresh returns an error unless this agent renewed the lease less than maxAge ago. time.Since uses the
// monotonic clock, which keeps running while the process is stopped.
func (l *trackedLock) fresh(maxAge time.Duration) error {
	l.mu.Lock()
	renewed := l.renewed
	l.mu.Unlock()
	if renewed.IsZero() {
		return errors.New("this agent does not hold the lease")
	}
	if age := l.now().Sub(renewed); age >= maxAge {
		return fmt.Errorf("the lease was last renewed %s ago, the limit is %s", age.Round(time.Millisecond), maxAge)
	}
	return nil
}

// confirmLeadership is the fence in front of every assignment (FR-1): the assigner may only move Floating IPs
// while it is certain that no other node can have taken over the lease.
//
// Two checks, because each covers a case the other misses:
//   - The last renewal is younger than the renew deadline. Another node can take over only after the lease
//     duration, which is longer. This catches a process that was frozen.
//   - The Lease still names this agent as the holder. This catches a clock that stood still as well (a paused
//     VM), and a leader that cannot reach the Kubernetes API does not move anything.
func (a *Agent) confirmLeadership(ctx context.Context) error {
	lock := a.lock.Load()
	if lock == nil {
		return errors.New("this agent does not take part in the leader election")
	}
	if err := lock.fresh(a.cfg.RenewDeadline); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, a.cfg.RenewDeadline/2)
	defer cancel()
	lease, err := a.cfg.LeaseKube.CoordinationV1().Leases(a.cfg.LeaseNamespace).Get(ctx, a.cfg.LeaseName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("read the lease: %w", err)
	}
	if holder := lease.Spec.HolderIdentity; holder == nil || *holder != a.identity {
		return errors.New("another agent holds the lease")
	}
	// Reading the lease took time, too.
	return lock.fresh(a.cfg.RenewDeadline)
}
