package assigner

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Mawiguk0/hcloud-fip-ha/internal/hetzner"
	"github.com/Mawiguk0/hcloud-fip-ha/internal/hetzner/hetznerfake"
)

type recorder struct {
	mu      sync.Mutex
	reasons []string
}

func (r *recorder) Event(_, reason, _ string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reasons = append(r.reasons, reason)
}

func (r *recorder) count(reason string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, got := range r.reasons {
		if got == reason {
			n++
		}
	}
	return n
}

type testMetrics struct {
	mu        sync.Mutex
	failovers int
}

func (m *testMetrics) Assignment(time.Duration, error) {}
func (m *testMetrics) Reconcile(int, int, error)       {}
func (m *testMetrics) ReconcileFailed()                {}
func (m *testMetrics) Failover() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.failovers++
}

func newAssigner(fake *hetznerfake.Fake, serverID int64) (*Assigner, *recorder, *testMetrics) {
	rec, met := &recorder{}, &testMetrics{}
	return New(Config{
		Client:            fake,
		ServerID:          serverID,
		ReconcileInterval: 20 * time.Millisecond,
		RetryMin:          2 * time.Millisecond,
		RetryMax:          10 * time.Millisecond,
		RateLimitReserve:  100,
		Logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
		Recorder:          rec,
		Metrics:           met,
	}), rec, met
}

func twoIPs() *hetznerfake.Fake {
	fake := hetznerfake.New()
	fake.AddFloatingIP(hetzner.FloatingIP{ID: 1, Name: "v4", IP: "192.0.2.10", ServerID: 101})
	fake.AddFloatingIP(hetzner.FloatingIP{ID: 2, Name: "v6", IP: "2001:db8:1234::/64", ServerID: hetzner.Unassigned})
	return fake
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for: %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestEnsureAssignsOnlyWhatIsNeeded(t *testing.T) {
	fake := twoIPs()
	a, _, _ := newAssigner(fake, 101)

	moved, err := a.Ensure(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(moved) != 1 || moved[0].ID != 2 {
		t.Fatalf("expected only the unassigned IP to be moved, got %+v", moved)
	}
	if fake.ServerOf(1) != 101 || fake.ServerOf(2) != 101 {
		t.Fatal("not all IPs are on server 101")
	}

	moved, err = a.Ensure(context.Background())
	if err != nil || len(moved) != 0 {
		t.Fatalf("second run: moved %+v, err %v", moved, err)
	}
	if _, assigns := fake.Calls(); assigns != 1 {
		t.Fatalf("expected exactly one assign call, got %d", assigns)
	}
}

func TestEnsureFailsForAnEmptyGroup(t *testing.T) {
	a, _, _ := newAssigner(hetznerfake.New(), 101)
	if _, err := a.Ensure(context.Background()); !errors.Is(err, ErrNoFloatingIPs) {
		t.Fatalf("expected ErrNoFloatingIPs, got %v", err)
	}
}

func TestRunTakesOverRetriesAndCorrectsDrift(t *testing.T) {
	fake := twoIPs()
	fake.SetAssignErr(errors.New("locked"))
	a, rec, met := newAssigner(fake, 102)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		a.Run(ctx)
		close(done)
	}()

	// Errors are retried with backoff, and reported with one event only.
	waitFor(t, "retries", func() bool { _, assigns := fake.Calls(); return assigns >= 6 })
	if got := rec.count("AssignmentFailed"); got != 1 {
		t.Fatalf("expected one AssignmentFailed event for the series of failures, got %d", got)
	}

	fake.SetAssignErr(nil)
	waitFor(t, "takeover", func() bool { return fake.ServerOf(1) == 102 && fake.ServerOf(2) == 102 })
	waitFor(t, "takeover event", func() bool { return rec.count("FloatingIPsAssigned") == 1 })

	// Somebody moves an IP by hand: the next reconcile moves it back.
	fake.SetAssignment(1, 101)
	waitFor(t, "drift correction", func() bool { return fake.ServerOf(1) == 102 })
	waitFor(t, "drift event", func() bool { return rec.count("DriftCorrected") == 1 })

	cancel()
	<-done
	met.mu.Lock()
	defer met.mu.Unlock()
	if met.failovers != 1 {
		t.Fatalf("expected one failover to be counted, got %d", met.failovers)
	}
}

func TestRunDoesNotHammerTheAPI(t *testing.T) {
	// Steady state: one list call per reconcile interval and nothing else.
	fake := twoIPs()
	fake.SetAssignment(2, 101)
	a, _, _ := newAssigner(fake, 101)
	ctx, cancel := context.WithTimeout(context.Background(), 110*time.Millisecond)
	defer cancel()
	a.Run(ctx)
	lists, assigns := fake.Calls()
	if assigns != 0 || lists < 3 || lists > 7 {
		t.Fatalf("expected about 6 list calls and no assign call, got %d and %d", lists, assigns)
	}

	// An empty group is retried at the reconcile interval, not with the fast backoff.
	empty := hetznerfake.New()
	b, rec, _ := newAssigner(empty, 101)
	ctx2, cancel2 := context.WithTimeout(context.Background(), 110*time.Millisecond)
	defer cancel2()
	b.Run(ctx2)
	if lists, _ := empty.Calls(); lists > 7 {
		t.Fatalf("empty group: %d list calls, expected the reconcile interval to be respected", lists)
	}
	if rec.count("NoFloatingIPs") != 1 {
		t.Fatalf("expected one NoFloatingIPs event, got %v", rec.reasons)
	}
}

func TestRunSlowsDownWhenTheRateLimitIsLow(t *testing.T) {
	fake := twoIPs()
	fake.SetAssignment(2, 101)
	fake.SetRateLimitRemaining(5)
	a, _, _ := newAssigner(fake, 101)
	ctx, cancel := context.WithTimeout(context.Background(), 110*time.Millisecond)
	defer cancel()
	a.Run(ctx)
	if lists, _ := fake.Calls(); lists > 3 {
		t.Fatalf("expected at most 3 list calls with a stretched interval, got %d", lists)
	}
}

func TestWaitUntilGone(t *testing.T) {
	fake := twoIPs()
	fake.SetAssignment(2, 101)
	a, _, _ := newAssigner(fake, 101)

	if a.WaitUntilGone(context.Background(), 30*time.Millisecond, 5*time.Millisecond) {
		t.Fatal("reported a handover although the IPs are still here")
	}

	go func() {
		time.Sleep(20 * time.Millisecond)
		fake.SetAssignment(1, 102)
		fake.SetAssignment(2, 102)
	}()
	if !a.WaitUntilGone(context.Background(), 5*time.Second, 5*time.Millisecond) {
		t.Fatal("did not notice the handover")
	}
}

func TestMissingNamedIPsAreReportedOnce(t *testing.T) {
	fake := twoIPs()
	a, rec, _ := newAssigner(fake, 101)
	a.cfg.Selection = hetzner.Selection{Names: []string{"v4", "v6", "typo"}}
	for range 3 {
		if _, err := a.Ensure(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if got := rec.count("FloatingIPNotFound"); got != 1 {
		t.Fatalf("expected one FloatingIPNotFound event, got %d", got)
	}
}

func TestNothingIsAssignedWhileTheLeadershipIsUnconfirmed(t *testing.T) {
	// A leader that was frozen wakes up with an overdue reconcile, while another node holds the lease and the
	// IPs. The context is still alive at that moment, so only the guard keeps it from taking the IPs back.
	fake := twoIPs()
	fake.SetAssignment(2, 101)
	a, rec, _ := newAssigner(fake, 102)
	var allowed atomic.Bool
	var asked atomic.Int64
	a.cfg.Guard = func(context.Context) error {
		asked.Add(1)
		if !allowed.Load() {
			return errors.New("the lease was last renewed long ago")
		}
		return nil
	}

	if _, err := a.Ensure(context.Background()); !errors.Is(err, ErrLeadershipUnconfirmed) {
		t.Fatalf("expected ErrLeadershipUnconfirmed, got %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		a.Run(ctx)
		close(done)
	}()
	waitFor(t, "several attempts", func() bool { return asked.Load() >= 5 })
	if _, assigns := fake.Calls(); assigns != 0 {
		t.Fatalf("%d assign calls although the leadership was not confirmed", assigns)
	}
	if got := rec.count("LeadershipUnconfirmed"); got != 1 {
		t.Fatalf("expected one LeadershipUnconfirmed event, got %d", got)
	}

	allowed.Store(true)
	waitFor(t, "takeover", func() bool { return fake.ServerOf(1) == 102 && fake.ServerOf(2) == 102 })
	cancel()
	<-done
}

func TestTheGuardIsNotAskedWhenNothingHasToMove(t *testing.T) {
	fake := twoIPs()
	fake.SetAssignment(2, 101)
	a, _, _ := newAssigner(fake, 101)
	a.cfg.Guard = func(context.Context) error {
		t.Error("the guard was asked although nothing has to move")
		return nil
	}
	if _, err := a.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestInterruptedAssignmentsAreReported(t *testing.T) {
	// The leadership ends while Hetzner works on the assignment. The request was sent, so it must not go
	// unnoticed.
	fake := twoIPs()
	fake.SetAssignDelay(time.Minute)
	a, rec, _ := newAssigner(fake, 102)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		a.Run(ctx)
		close(done)
	}()
	waitFor(t, "assign calls", func() bool { _, assigns := fake.Calls(); return assigns == 2 })
	cancel()
	<-done
	if got := rec.count("AssignmentInterrupted"); got != 1 {
		t.Fatalf("expected one AssignmentInterrupted event, got %d (%v)", got, rec.reasons)
	}
}
