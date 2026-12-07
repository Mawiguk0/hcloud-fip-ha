package agent

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	typedcoordinationv1 "k8s.io/client-go/kubernetes/typed/coordination/v1"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/leaderelection/resourcelock"

	"github.com/Mawiguk0/hcloud-fip-ha/internal/health"
	"github.com/Mawiguk0/hcloud-fip-ha/internal/hetzner"
	"github.com/Mawiguk0/hcloud-fip-ha/internal/hetzner/hetznerfake"
	"github.com/Mawiguk0/hcloud-fip-ha/internal/metrics"
)

const (
	namespace = "kube-system"
	leaseName = "hcloud-fip-ha"
	fipV4     = int64(1)
	fipV6     = int64(2)
)

// switchCheck is a health check that can be switched to failing.
type switchCheck struct{ failing atomic.Bool }

func (c *switchCheck) Name() string { return "switch" }
func (c *switchCheck) Run(context.Context) error {
	if c.failing.Load() {
		return errors.New("switched off")
	}
	return nil
}

// countingClient counts the calls one agent makes to the Hetzner API.
type countingClient struct {
	hetzner.Client
	calls   atomic.Int64
	assigns atomic.Int64
}

func (c *countingClient) FloatingIPs(ctx context.Context) ([]hetzner.FloatingIP, error) {
	c.calls.Add(1)
	return c.Client.FloatingIPs(ctx)
}

func (c *countingClient) Assign(ctx context.Context, floatingIPID, serverID int64) error {
	c.calls.Add(1)
	c.assigns.Add(1)
	return c.Client.Assign(ctx, floatingIPID, serverID)
}

func (c *countingClient) ServerIDByName(ctx context.Context, name string) (int64, error) {
	c.calls.Add(1)
	return c.Client.ServerIDByName(ctx, name)
}

func (c *countingClient) ServerPublicNet(ctx context.Context, serverID int64) (hetzner.PublicNet, error) {
	c.calls.Add(1)
	return c.Client.ServerPublicNet(ctx, serverID)
}

// cluster is a fake Kubernetes API plus a fake Hetzner project with two Floating IPs.
type cluster struct {
	t       *testing.T
	kube    *fake.Clientset
	hetzner *hetznerfake.Fake

	// partitioned lists node names whose lease updates fail, as if the node could not reach the API server.
	mu          sync.Mutex
	partitioned map[string]bool
	version     int
}

func newCluster(t *testing.T) *cluster {
	t.Helper()
	c := &cluster{t: t, kube: fake.NewClientset(), hetzner: hetznerfake.New(), partitioned: map[string]bool{}}
	c.hetzner.AddFloatingIP(hetzner.FloatingIP{ID: fipV4, Name: "v4", IP: "192.0.2.10"})
	c.hetzner.AddFloatingIP(hetzner.FloatingIP{ID: fipV6, Name: "v6", IP: "2001:db8:1234::/64"})

	// The fake API server does not check resource versions. Leader election relies on that check, so it is
	// added here: an update based on an outdated lease is rejected with a conflict, like the real API does.
	gvr := coordinationv1.SchemeGroupVersion.WithResource("leases")
	c.kube.PrependReactor("update", "leases", func(action k8stesting.Action) (bool, runtime.Object, error) {
		lease := action.(k8stesting.UpdateAction).GetObject().(*coordinationv1.Lease).DeepCopy()
		holder := ""
		if lease.Spec.HolderIdentity != nil {
			holder = *lease.Spec.HolderIdentity
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		for name := range c.partitioned {
			if strings.HasPrefix(holder, name+"_") {
				return true, nil, errors.New("simulated network partition")
			}
		}
		current, err := c.kube.Tracker().Get(gvr, lease.Namespace, lease.Name)
		if err != nil {
			return true, nil, err
		}
		if current.(*coordinationv1.Lease).ResourceVersion != lease.ResourceVersion {
			return true, nil, apierrors.NewConflict(gvr.GroupResource(), lease.Name, errors.New("outdated"))
		}
		c.version++
		lease.ResourceVersion = strconv.Itoa(c.version)
		if err := c.kube.Tracker().Update(gvr, lease, lease.Namespace); err != nil {
			return true, nil, err
		}
		return true, lease, nil
	})
	return c
}

func (c *cluster) partition(nodeName string, on bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if on {
		c.partitioned[nodeName] = true
	} else {
		delete(c.partitioned, nodeName)
	}
}

// hangingKube is a Kubernetes client whose lease updates block while hung is set. To the leader election this
// looks like a process that is frozen: it does not get to notice that time passes. (A reactor of the fake
// clientset cannot do this, the clientset is locked while a reactor runs.)
type hangingKube struct {
	kubernetes.Interface
	mu   sync.Mutex
	hung chan struct{}
}

func (h *hangingKube) hang() (release func()) {
	ch := make(chan struct{})
	h.mu.Lock()
	h.hung = ch
	h.mu.Unlock()
	return sync.OnceFunc(func() {
		h.mu.Lock()
		h.hung = nil
		h.mu.Unlock()
		close(ch)
	})
}

func (h *hangingKube) CoordinationV1() typedcoordinationv1.CoordinationV1Interface {
	return hangingCoordination{h.Interface.CoordinationV1(), h}
}

type hangingCoordination struct {
	typedcoordinationv1.CoordinationV1Interface
	h *hangingKube
}

func (c hangingCoordination) Leases(namespace string) typedcoordinationv1.LeaseInterface {
	return hangingLeases{c.CoordinationV1Interface.Leases(namespace), c.h}
}

type hangingLeases struct {
	typedcoordinationv1.LeaseInterface
	h *hangingKube
}

func (l hangingLeases) Update(ctx context.Context, lease *coordinationv1.Lease, opts metav1.UpdateOptions) (*coordinationv1.Lease, error) {
	l.h.mu.Lock()
	hung := l.h.hung
	l.h.mu.Unlock()
	if hung != nil {
		<-hung
	}
	return l.LeaseInterface.Update(ctx, lease, opts)
}

func (c *cluster) cordon(nodeName string, on bool) {
	c.t.Helper()
	ctx := context.Background()
	n, err := c.kube.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		c.t.Fatal(err)
	}
	n.Spec.Unschedulable = on
	if _, err := c.kube.CoreV1().Nodes().Update(ctx, n, metav1.UpdateOptions{}); err != nil {
		c.t.Fatal(err)
	}
}

// holder returns the node name of the current lease holder, or "".
func (c *cluster) holder() string {
	lease, err := c.kube.CoordinationV1().Leases(namespace).Get(context.Background(), leaseName, metav1.GetOptions{})
	if err != nil || lease.Spec.HolderIdentity == nil {
		return ""
	}
	name, _, _ := strings.Cut(*lease.Spec.HolderIdentity, "_")
	return name
}

func (c *cluster) ipsOn(serverID int64) bool {
	return c.hetzner.ServerOf(fipV4) == serverID && c.hetzner.ServerOf(fipV6) == serverID
}

func (c *cluster) eventReasons() map[string]int {
	reasons := map[string]int{}
	events, err := c.kube.CoreV1().Events(namespace).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		c.t.Fatal(err)
	}
	for _, e := range events.Items {
		reasons[e.Reason]++
	}
	return reasons
}

// member is one agent with its node and server.
type member struct {
	agent    *Agent
	metrics  *metrics.Metrics
	check    *switchCheck
	client   *countingClient
	serverID int64
	stop     context.CancelFunc
	done     chan struct{}
}

type memberOption func(*Config)

func (c *cluster) start(nodeName string, serverID int64, opts ...memberOption) *member {
	c.t.Helper()
	c.hetzner.AddServer(nodeName, serverID)
	_, err := c.kube.CoreV1().Nodes().Create(context.Background(), &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: nodeName},
		Spec:       corev1.NodeSpec{ProviderID: "hcloud://" + strconv.FormatInt(serverID, 10)},
	}, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		c.t.Fatal(err)
	}

	m := &member{check: &switchCheck{}, client: &countingClient{Client: c.hetzner}, serverID: serverID, done: make(chan struct{})}
	cfg := Config{
		Kube:           c.kube,
		Hetzner:        m.client,
		NodeName:       nodeName,
		LeaseName:      leaseName,
		LeaseNamespace: namespace,
		// Kubernetes stores the lease duration in whole seconds, so 1s is the shortest possible value.
		LeaseDuration:        time.Second,
		RenewDeadline:        600 * time.Millisecond,
		RetryPeriod:          40 * time.Millisecond,
		Checks:               []health.Check{m.check},
		HealthInterval:       10 * time.Millisecond,
		HealthTimeout:        time.Second,
		HealthUnhealthyAfter: 2,
		HealthHealthyAfter:   2,
		ReconcileInterval:    50 * time.Millisecond,
		RetryMin:             5 * time.Millisecond,
		RetryMax:             50 * time.Millisecond,
		HandoverTimeout:      300 * time.Millisecond,
		ReleaseOnCordon:      true,
		CheckAddressFamilies: true,
		Logger:               slog.New(slog.NewTextHandler(io.Discard, nil)),
		Metrics:              metrics.New("test"),
	}
	for _, opt := range opts {
		opt(&cfg)
	}
	m.metrics = cfg.Metrics
	m.agent, err = New(cfg)
	if err != nil {
		c.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.stop = cancel
	go func() {
		defer close(m.done)
		if err := m.agent.Run(ctx); err != nil {
			c.t.Errorf("agent %s: %v", nodeName, err)
		}
	}()
	c.t.Cleanup(func() {
		cancel()
		<-m.done
	})
	return m
}

// gauge returns the value of a gauge without labels.
func gauge(t *testing.T, m *metrics.Metrics, name string) float64 {
	t.Helper()
	families, err := m.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() == name {
			return family.GetMetric()[0].GetGauge().GetValue()
		}
	}
	t.Fatalf("metric %s not found", name)
	return 0
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for: %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// never checks that a condition stays false for a while.
func never(t *testing.T, what string, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			t.Fatalf("must not happen: %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestSingleNodeTakesTheIPs(t *testing.T) {
	c := newCluster(t)
	a := c.start("node-1", 101)

	eventually(t, "IPs on node-1", func() bool { return c.ipsOn(101) })
	eventually(t, "ready", a.agent.Ready)
	if !a.agent.IsLeader() || c.holder() != "node-1" {
		t.Fatalf("node-1 is not the leader, holder is %q", c.holder())
	}
	eventually(t, "events", func() bool {
		r := c.eventReasons()
		return r["LeaderElection"] >= 1 && r["FloatingIPsAssigned"] == 1
	})
}

func TestUnhealthyLeaderHandsOverAndThereIsNoFailback(t *testing.T) {
	c := newCluster(t)
	a := c.start("node-1", 101)
	eventually(t, "IPs on node-1", func() bool { return c.ipsOn(101) })
	b := c.start("node-2", 102)
	eventually(t, "node-2 ready", b.agent.Ready)

	// FR-3: the unhealthy holder releases the lease, the standby takes over.
	a.check.failing.Store(true)
	eventually(t, "IPs on node-2", func() bool { return c.ipsOn(102) })
	eventually(t, "node-2 is leader", func() bool { return b.agent.IsLeader() && !a.agent.IsLeader() })

	// FR-11: the old holder recovers, and nothing moves back.
	a.check.failing.Store(false)
	never(t, "failback to node-1", 1500*time.Millisecond, func() bool { return !c.ipsOn(102) || c.holder() != "node-2" })

	eventually(t, "LeaseReleased event", func() bool { return c.eventReasons()["LeaseReleased"] == 1 })
}

func TestCordonMovesTheIPs(t *testing.T) {
	c := newCluster(t)
	a := c.start("node-1", 101)
	eventually(t, "IPs on node-1", func() bool { return c.ipsOn(101) })
	b := c.start("node-2", 102)
	eventually(t, "node-2 ready", b.agent.Ready)

	// FR-10: kubectl cordon or drain moves the IPs away.
	c.cordon("node-1", true)
	eventually(t, "IPs on node-2", func() bool { return c.ipsOn(102) })

	c.cordon("node-1", false)
	never(t, "failback after uncordon", 400*time.Millisecond, func() bool { return !c.ipsOn(102) })

	// A cordoned standby does not take over, even if the leader becomes unhealthy.
	c.cordon("node-1", true)
	b.check.failing.Store(true)
	eventually(t, "nobody leads", func() bool { return !a.agent.IsLeader() && !b.agent.IsLeader() })
	never(t, "cordoned node takes over", 400*time.Millisecond, func() bool { return !c.ipsOn(102) })
	if a.agent.IsLeader() {
		t.Fatal("the cordoned node became leader")
	}
}

func TestCordonIsIgnoredIfConfigured(t *testing.T) {
	c := newCluster(t)
	a := c.start("node-1", 101, func(cfg *Config) { cfg.ReleaseOnCordon = false })
	eventually(t, "IPs on node-1", func() bool { return c.ipsOn(101) })
	b := c.start("node-2", 102, func(cfg *Config) { cfg.ReleaseOnCordon = false })
	eventually(t, "node-2 ready", b.agent.Ready)

	c.cordon("node-1", true)
	never(t, "handover on cordon", 500*time.Millisecond, func() bool { return !c.ipsOn(101) || !a.agent.IsLeader() })
}

func TestShutdownWaitsForTheHandover(t *testing.T) {
	c := newCluster(t)
	a := c.start("node-1", 101, func(cfg *Config) { cfg.HandoverTimeout = 5 * time.Second })
	eventually(t, "IPs on node-1", func() bool { return c.ipsOn(101) })
	b := c.start("node-2", 102)
	eventually(t, "node-2 ready", b.agent.Ready)

	// FR-9: Hetzner needs a moment for the assignment. The old leader must still be running until it is done.
	c.hetzner.SetAssignDelay(300 * time.Millisecond)
	start := time.Now()
	a.stop()
	<-a.done
	if !c.ipsOn(102) {
		t.Fatal("the old leader exited before the IPs had moved")
	}
	if elapsed := time.Since(start); elapsed > 2500*time.Millisecond {
		t.Fatalf("the handover took %s, the lease was probably not released", elapsed)
	}
}

func TestShutdownWithoutASuccessorIsBounded(t *testing.T) {
	c := newCluster(t)
	a := c.start("node-1", 101, func(cfg *Config) { cfg.HandoverTimeout = 200 * time.Millisecond })
	eventually(t, "IPs on node-1", func() bool { return c.ipsOn(101) })

	start := time.Now()
	a.stop()
	<-a.done
	elapsed := time.Since(start)
	if elapsed < 200*time.Millisecond || elapsed > 3*time.Second {
		t.Fatalf("shutdown took %s, expected about the handover timeout", elapsed)
	}
	if !c.ipsOn(101) {
		t.Fatal("the IPs moved although there is no other node")
	}
	if c.holder() != "" {
		t.Fatalf("the lease was not released, holder is %q", c.holder())
	}
	eventually(t, "HandoverTimeout event", func() bool { return c.eventReasons()["HandoverTimeout"] == 1 })
}

func TestStandbyShutdownDoesNotWait(t *testing.T) {
	c := newCluster(t)
	c.start("node-1", 101)
	eventually(t, "IPs on node-1", func() bool { return c.ipsOn(101) })
	b := c.start("node-2", 102)
	eventually(t, "node-2 ready", b.agent.Ready)

	start := time.Now()
	b.stop()
	<-b.done
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("a standby took %s to shut down", elapsed)
	}
	if !c.ipsOn(101) {
		t.Fatal("the IPs moved")
	}
}

func TestLeaderThatLosesTheAPIServerIsReplaced(t *testing.T) {
	// The hard failure: the leader cannot renew its lease. The standby takes over after the lease duration.
	c := newCluster(t)
	a := c.start("node-1", 101)
	eventually(t, "IPs on node-1", func() bool { return c.ipsOn(101) })
	b := c.start("node-2", 102)
	eventually(t, "node-2 ready", b.agent.Ready)

	c.partition("node-1", true)
	eventually(t, "IPs on node-2", func() bool { return c.ipsOn(102) })
	eventually(t, "node-1 stops leading", func() bool { return !a.agent.IsLeader() })

	// The old leader must not fight for the IPs while it is cut off, and not afterwards either.
	c.partition("node-1", false)
	never(t, "old leader takes the IPs back", 1500*time.Millisecond, func() bool { return !c.ipsOn(102) })
	if c.holder() != "node-2" {
		t.Fatalf("holder is %q, want node-2", c.holder())
	}
}

func TestStandbyAndUnhealthyNodesDoNotCallTheHetznerAPI(t *testing.T) {
	// NFR-2. The server ID comes from spec.providerID here, so not even the lookup is needed. What remains are
	// the two requests of the address family check at startup.
	c := newCluster(t)
	c.start("node-1", 101)
	eventually(t, "IPs on node-1", func() bool { return c.ipsOn(101) })

	standby := c.start("node-2", 102)
	eventually(t, "node-2 ready", standby.agent.Ready)
	unhealthy := c.start("node-3", 103, func(cfg *Config) {
		failing := &switchCheck{}
		failing.failing.Store(true)
		cfg.Checks = []health.Check{failing}
	})
	eventually(t, "node-3 ready", unhealthy.agent.Ready)
	eventually(t, "address families of node-2 and node-3 checked", func() bool {
		return standby.client.calls.Load() == 2 && unhealthy.client.calls.Load() == 2
	})

	time.Sleep(300 * time.Millisecond)
	if n := standby.client.calls.Load(); n != 2 {
		t.Fatalf("the standby made %d Hetzner API calls, want the 2 of the startup check", n)
	}
	if n := unhealthy.client.calls.Load(); n != 2 {
		t.Fatalf("the unhealthy node made %d Hetzner API calls, want the 2 of the startup check", n)
	}
}

func TestServerWithoutAPublicAddressOfTheGroupStaysOut(t *testing.T) {
	// The group has an IPv4 and an IPv6 Floating IP, and Hetzner refuses the IPv6 one on node-1.
	c := newCluster(t)
	c.hetzner.SetPublicNet(101, hetzner.PublicNet{IPv4: true})
	a := c.start("node-1", 101)
	eventually(t, "node-1 ready", a.agent.Ready)
	eventually(t, "MissingPublicAddress event", func() bool { return c.eventReasons()["MissingPublicAddress"] == 1 })
	never(t, "node-1 takes the lease", 300*time.Millisecond, func() bool { return c.holder() != "" })
	if gauge(t, a.metrics, "hcloud_fip_ha_eligible") != 0 {
		t.Fatal("node-1 counts as eligible")
	}
	if got := a.agent.gate.reason(); !strings.Contains(got, "no public IPv6 address") {
		t.Fatalf("reason = %q", got)
	}

	// A complete server takes the IPs, whatever joined first.
	c.start("node-2", 102)
	eventually(t, "IPs on node-2", func() bool { return c.ipsOn(102) })
}

func TestAddressFamilyCheckLooksOnlyAtFamiliesOfTheGroup(t *testing.T) {
	c := newCluster(t)
	c.hetzner.AddFloatingIP(hetzner.FloatingIP{ID: fipV6, Name: "second-v4", IP: "192.0.2.11"})
	c.hetzner.SetPublicNet(101, hetzner.PublicNet{IPv4: true})
	c.start("node-1", 101)
	eventually(t, "IPs on node-1", func() bool { return c.ipsOn(101) })
}

func TestAddressFamilyCheckIsRetriedAfterAnError(t *testing.T) {
	c := newCluster(t)
	c.hetzner.SetServerErr(errors.New("simulated outage"))
	a := c.start("node-1", 101)
	eventually(t, "node-1 ready", a.agent.Ready)
	never(t, "node-1 takes the lease", 200*time.Millisecond, func() bool { return c.holder() != "" })
	c.hetzner.SetServerErr(nil)
	eventually(t, "IPs on node-1", func() bool { return c.ipsOn(101) })
}

func TestAddressFamilyCheckCanBeSwitchedOff(t *testing.T) {
	c := newCluster(t)
	c.hetzner.SetPublicNet(101, hetzner.PublicNet{IPv4: true})
	a := c.start("node-1", 101, func(cfg *Config) { cfg.CheckAddressFamilies = false })
	eventually(t, "node-1 leads", a.agent.IsLeader)
}

func TestServerLookupByNameWithoutProviderID(t *testing.T) {
	// FR-7 without the Hetzner CCM: the node has a provider ID that says nothing about Hetzner.
	c := newCluster(t)
	_, err := c.kube.CoreV1().Nodes().Create(context.Background(), &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-1"},
		Spec:       corev1.NodeSpec{ProviderID: "rke2://node-1"},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	a := c.start("node-1", 101)
	eventually(t, "IPs on node-1", func() bool { return c.ipsOn(101) })
	if !a.agent.IsLeader() {
		t.Fatal("not leader")
	}
}

func TestAssignmentErrorsAreRetriedWhileLeading(t *testing.T) {
	c := newCluster(t)
	c.hetzner.SetAssignErr(errors.New("simulated outage of the Hetzner API"))
	a := c.start("node-1", 101)
	eventually(t, "leader", a.agent.IsLeader)
	eventually(t, "AssignmentFailed event", func() bool { return c.eventReasons()["AssignmentFailed"] == 1 })
	if c.ipsOn(101) {
		t.Fatal("IPs assigned despite the error")
	}
	c.hetzner.SetAssignErr(nil)
	eventually(t, "IPs on node-1", func() bool { return c.ipsOn(101) })
}

func TestStaleLeaderDoesNotTakeTheIPsBack(t *testing.T) {
	// The leader election of node-1 is stuck, as after a freeze of the process: it has not noticed yet that it
	// lost the lease, and the context of its assigner is still alive. Its reconcile runs every 50 ms and sees
	// the IPs on node-2. It must not move them back.
	c := newCluster(t)
	kube := &hangingKube{Interface: c.kube}
	a := c.start("node-1", 101, func(cfg *Config) { cfg.LeaseKube = kube })
	eventually(t, "IPs on node-1", func() bool { return c.ipsOn(101) })
	b := c.start("node-2", 102)
	eventually(t, "node-2 ready", b.agent.Ready)

	release := kube.hang()
	defer release()
	eventually(t, "IPs on node-2", func() bool { return c.ipsOn(102) && b.agent.IsLeader() })
	before := a.client.assigns.Load()
	if !a.agent.IsLeader() {
		t.Fatal("the test is pointless: node-1 has already noticed that it lost the lease")
	}
	time.Sleep(500 * time.Millisecond)
	if got := a.client.assigns.Load(); got != before {
		t.Fatalf("the stale leader sent %d assign calls", got-before)
	}
	if !c.ipsOn(102) {
		t.Fatal("the stale leader took the IPs back")
	}

	// While it is stuck, the old leader reports the IPs it would have to move.
	misassigned := func() float64 { return gauge(t, a.metrics, "hcloud_fip_ha_floating_ips_misassigned") }
	eventually(t, "misassigned IPs in the metrics of node-1", func() bool { return misassigned() == 2 })

	release()
	eventually(t, "node-1 stops leading", func() bool { return !a.agent.IsLeader() })
	// As a standby it knows nothing about the IPs, and must not keep an alert firing with the last value.
	eventually(t, "metrics of node-1 are reset", func() bool { return misassigned() == 0 })
	never(t, "stale metrics come back", 200*time.Millisecond, func() bool { return misassigned() != 0 })
	never(t, "old leader takes the IPs back", 500*time.Millisecond, func() bool { return !c.ipsOn(102) })
	for i, assignment := range c.hetzner.History() {
		if i >= 2 && assignment.ServerID != 102 {
			t.Fatalf("assignment %d went to server %d: %+v", i, assignment.ServerID, c.hetzner.History())
		}
	}
}

func TestTrackedLockKnowsTheAgeOfTheLastRenewal(t *testing.T) {
	c := newCluster(t)
	now := time.Now()
	lock := newTrackedLock(&resourcelock.LeaseLock{
		LeaseMeta:  metav1.ObjectMeta{Namespace: namespace, Name: leaseName},
		Client:     c.kube.CoordinationV1(),
		LockConfig: resourcelock.ResourceLockConfig{Identity: "node-1_x"},
	})
	lock.now = func() time.Time { return now }
	ctx := context.Background()

	if err := lock.fresh(time.Second); err == nil {
		t.Fatal("fresh before the lease was ever written")
	}
	if err := lock.Create(ctx, resourcelock.LeaderElectionRecord{HolderIdentity: "node-1_x", LeaseDurationSeconds: 1}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(900 * time.Millisecond)
	if err := lock.fresh(time.Second); err != nil {
		t.Fatalf("not fresh 900ms after the write: %v", err)
	}
	now = now.Add(100 * time.Millisecond)
	if err := lock.fresh(time.Second); err == nil {
		t.Fatal("still fresh although the limit has passed")
	}

	// A failed renewal does not count, a successful one does.
	c.partition("node-1", true)
	if _, _, err := lock.Get(ctx); err != nil {
		t.Fatal(err)
	}
	if err := lock.Update(ctx, resourcelock.LeaderElectionRecord{HolderIdentity: "node-1_x", LeaseDurationSeconds: 1}); err == nil {
		t.Fatal("the update went through the partition")
	}
	if err := lock.fresh(time.Second); err == nil {
		t.Fatal("fresh after a failed renewal")
	}
	c.partition("node-1", false)
	if err := lock.Update(ctx, resourcelock.LeaderElectionRecord{HolderIdentity: "node-1_x", LeaseDurationSeconds: 1}); err != nil {
		t.Fatal(err)
	}
	if err := lock.fresh(time.Second); err != nil {
		t.Fatalf("not fresh after a renewal: %v", err)
	}

	// Releasing the lease ends it.
	if err := lock.Update(ctx, resourcelock.LeaderElectionRecord{LeaseDurationSeconds: 1}); err != nil {
		t.Fatal(err)
	}
	if err := lock.fresh(time.Second); err == nil {
		t.Fatal("fresh after the release")
	}
}
