// Package agent ties everything together: it watches the health of the node and the Node object, competes for
// the lease while the node is eligible, and runs the assigner while it holds the lease.
package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	"k8s.io/client-go/tools/record"

	"github.com/Mawiguk0/hcloud-fip-ha/internal/assigner"
	"github.com/Mawiguk0/hcloud-fip-ha/internal/health"
	"github.com/Mawiguk0/hcloud-fip-ha/internal/hetzner"
	"github.com/Mawiguk0/hcloud-fip-ha/internal/metrics"
	"github.com/Mawiguk0/hcloud-fip-ha/internal/node"
)

// Config configures an Agent.
type Config struct {
	Kube kubernetes.Interface
	// LeaseKube is the client used for the lease. It should have a request timeout below the renew deadline, so
	// a hanging request cannot outlive the lease. Defaults to Kube.
	LeaseKube kubernetes.Interface
	Hetzner   hetzner.Client
	// Selection is only used to warn about configured Floating IPs that do not exist.
	Selection hetzner.Selection

	NodeName       string
	LeaseName      string
	LeaseNamespace string

	LeaseDuration time.Duration
	RenewDeadline time.Duration
	RetryPeriod   time.Duration

	Checks               []health.Check
	HealthInterval       time.Duration
	HealthTimeout        time.Duration
	HealthUnhealthyAfter int
	HealthHealthyAfter   int

	ReconcileInterval time.Duration
	RetryMin          time.Duration
	RetryMax          time.Duration
	RateLimitReserve  int
	HandoverTimeout   time.Duration
	ReleaseOnCordon   bool
	// CheckAddressFamilies keeps the agent out of the election as long as its server has no public primary
	// address of an address family that the group of Floating IPs uses.
	CheckAddressFamilies bool

	Logger  *slog.Logger
	Metrics *metrics.Metrics
}

// Agent is the long-running process on one candidate node.
type Agent struct {
	cfg      Config
	identity string
	gate     *gate
	checker  *health.Checker
	watcher  *node.Watcher
	recorder record.EventRecorder
	leaseRef *corev1.ObjectReference
	assigner *assigner.Assigner
	// lock is the lock of the current leader election, see confirmLeadership.
	lock atomic.Pointer[trackedLock]

	started atomic.Bool
	leader  atomic.Bool
}

// New validates the configuration and creates an Agent. Nothing runs before Run is called.
func New(cfg Config) (*Agent, error) {
	if cfg.Kube == nil || cfg.Hetzner == nil || cfg.Logger == nil || cfg.Metrics == nil {
		return nil, errors.New("agent: incomplete configuration")
	}
	if cfg.LeaseDuration < time.Second || cfg.LeaseDuration%time.Second != 0 {
		return nil, errors.New("agent: the lease duration must be a whole number of seconds")
	}
	if cfg.LeaseKube == nil {
		cfg.LeaseKube = cfg.Kube
	}
	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		return nil, err
	}
	a := &Agent{
		cfg: cfg,
		// The suffix keeps two agents apart that run on the same node for a moment, e.g. during a rollout.
		identity: cfg.NodeName + "_" + hex.EncodeToString(suffix),
		gate:     newGate(cfg.ReleaseOnCordon),
		leaseRef: &corev1.ObjectReference{
			APIVersion: coordinationv1.SchemeGroupVersion.String(),
			Kind:       "Lease",
			Namespace:  cfg.LeaseNamespace,
			Name:       cfg.LeaseName,
		},
	}

	if cfg.CheckAddressFamilies {
		a.gate.blocked = "the public addresses of the server have not been checked yet"
	}

	var err error
	a.checker, err = health.NewChecker(health.Config{
		Checks:         cfg.Checks,
		Interval:       cfg.HealthInterval,
		Timeout:        cfg.HealthTimeout,
		UnhealthyAfter: cfg.HealthUnhealthyAfter,
		HealthyAfter:   cfg.HealthHealthyAfter,
		OnChange:       a.healthChanged,
		OnResult: func(check string, err error) {
			cfg.Metrics.HealthCheck(check, err == nil)
			if err != nil {
				cfg.Logger.Debug("health check failed", "check", check, "error", err)
			}
		},
	})
	if err != nil {
		return nil, err
	}
	a.watcher, err = node.NewWatcher(cfg.Kube, cfg.NodeName, a.nodeChanged)
	if err != nil {
		return nil, err
	}
	return a, nil
}

// Ready reports whether the agent has finished starting: it knows its node, its server and its health state.
// It says nothing about whether the node is healthy; a standby is ready, too.
func (a *Agent) Ready() bool {
	return a.started.Load() && a.checker.Decided()
}

// IsLeader reports whether this agent currently holds the lease.
func (a *Agent) IsLeader() bool {
	return a.leader.Load()
}

func (a *Agent) healthChanged(healthy bool, cause error) {
	if healthy {
		a.cfg.Logger.Info("node is healthy")
	} else {
		a.cfg.Logger.Warn("node is unhealthy", "error", cause)
	}
	a.publish(a.gate.update(func(g *gate) { g.healthy = healthy }))
}

func (a *Agent) nodeChanged(state node.State) {
	_, wasCordoned, _ := a.gate.snapshot()
	if state.Found && state.Unschedulable != wasCordoned {
		a.cfg.Logger.Info("cordon state of the node changed", "cordoned", state.Unschedulable)
	}
	a.publish(a.gate.update(func(g *gate) {
		g.nodeFound = state.Found
		g.cordoned = state.Unschedulable
	}))
}

func (a *Agent) publish(healthy, cordoned, eligible bool) {
	a.cfg.Metrics.SetState(healthy, cordoned, eligible)
}

// Run blocks until ctx is done and the shutdown, including a handover of the Floating IPs, is finished.
func (a *Agent) Run(ctx context.Context) error {
	log := a.cfg.Logger

	// Background work lives a little longer than ctx: events of the shutdown should still be sent.
	background, stopBackground := context.WithCancel(context.Background())
	defer stopBackground()

	broadcaster := record.NewBroadcaster(record.WithContext(background))
	defer broadcaster.Shutdown()
	broadcaster.StartRecordingToSink(&typedcorev1.EventSinkImpl{Interface: a.cfg.Kube.CoreV1().Events("")})
	a.recorder = broadcaster.NewRecorder(eventScheme(), corev1.EventSource{Component: "hcloud-fip-ha", Host: a.cfg.NodeName})

	go a.watcher.Run(background)
	if !a.watcher.WaitForSync(ctx) {
		return nil
	}

	serverID, ok := a.resolveServer(ctx)
	if !ok {
		return nil
	}
	a.assigner = assigner.New(assigner.Config{
		Client:            a.cfg.Hetzner,
		Selection:         a.cfg.Selection,
		ServerID:          serverID,
		ReconcileInterval: a.cfg.ReconcileInterval,
		RetryMin:          a.cfg.RetryMin,
		RetryMax:          a.cfg.RetryMax,
		RateLimitReserve:  a.cfg.RateLimitReserve,
		Guard:             a.confirmLeadership,
		Logger:            log,
		Recorder:          eventAdapter{a},
		Metrics:           a.cfg.Metrics,
	})

	go a.checker.Run(ctx)
	if a.cfg.CheckAddressFamilies {
		go a.checkAddressFamilies(ctx, serverID)
	}
	a.started.Store(true)
	a.publish(a.gate.snapshot())
	log.Info("agent started", "identity", a.identity, "server", serverID,
		"lease", a.cfg.LeaseNamespace+"/"+a.cfg.LeaseName)

	// handover is true if the agent held the lease at the moment it was asked to shut down.
	handover := false
	for ctx.Err() == nil && a.gate.wait(ctx, true) {
		log.Info("node is eligible, competing for the lease")
		// compete also returns when the lease is lost without our doing, e.g. because the Kubernetes API was
		// not reachable. Then the loop competes again; the IPs stay where they are until somebody else
		// assigns them.
		wasLeader := a.compete(ctx)
		handover = wasLeader && ctx.Err() != nil
	}

	if handover && a.cfg.HandoverTimeout > 0 {
		a.handover()
	}
	log.Info("agent stopped")
	return nil
}

// resolveRetryMax caps the wait between attempts to map the node to its server. An agent that restarts during an
// outage of the Hetzner API should be back soon after the API is.
const resolveRetryMax = 10 * time.Second

// resolveServer maps the node to its Hetzner server. It retries until it works, because nothing else can be
// done without the server ID.
func (a *Agent) resolveServer(ctx context.Context) (int64, bool) {
	backoff := time.Second
	for {
		id, source, err := node.ResolveServerID(ctx, a.cfg.NodeName, a.watcher.State(), a.cfg.Hetzner)
		if err == nil {
			a.cfg.Logger.Info("mapped the node to a Hetzner server", "server", id, "source", source)
			return id, true
		}
		if ctx.Err() != nil {
			return 0, false
		}
		a.cfg.Logger.Error("could not map the node to a Hetzner server, retrying", "error", err, "retryIn", backoff.String())
		select {
		case <-ctx.Done():
			return 0, false
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, resolveRetryMax)
	}
}

// addressFamilyRecheck is the time between two checks of the address families while the server lacks one. Adding
// a primary address needs the server to be powered off, so this is rarely what ends the wait.
const addressFamilyRecheck = time.Minute

// checkAddressFamilies keeps the agent out of the election until its server has a public primary address of
// every address family the group uses. Hetzner refuses to assign a Floating IP of a family the server has no
// primary address of; a leader on such a server would hold the lease and never get all the IPs.
//
// It runs once at startup and ends with the first check that passes. A Floating IP of another family that joins
// the group later is not noticed here; the assignment then fails with an event.
func (a *Agent) checkAddressFamilies(ctx context.Context, serverID int64) {
	log := a.cfg.Logger
	backoff := time.Second
	reported := ""
	for {
		missing, err := a.missingAddressFamilies(ctx, serverID)
		var wait time.Duration
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			log.Error("could not check the public addresses of the server, retrying",
				"error", err, "retryIn", backoff.String())
			wait = backoff
			backoff = min(backoff*2, resolveRetryMax)
		case missing == "":
			if reported != "" {
				log.Info("the server has the public addresses the group needs")
			}
			a.publish(a.gate.update(func(g *gate) { g.blocked = "" }))
			return
		default:
			reason := fmt.Sprintf("the server has no public %s address, but the group has a Floating IP of that kind", missing)
			if reason != reported {
				reported = reason
				log.Error("staying out of the election: "+reason, "server", serverID,
					"recheckIn", addressFamilyRecheck.String())
				a.recorder.Eventf(a.leaseRef, corev1.EventTypeWarning, "MissingPublicAddress",
					"%s stays out of the election: %s", a.cfg.NodeName, reason)
			}
			a.publish(a.gate.update(func(g *gate) { g.blocked = reason }))
			wait = addressFamilyRecheck
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// missingAddressFamilies returns the address families ("IPv4", "IPv6" or "IPv4 and IPv6") that the group uses
// and the server has no public primary address of, or "".
func (a *Agent) missingAddressFamilies(ctx context.Context, serverID int64) (string, error) {
	ips, err := a.cfg.Hetzner.FloatingIPs(ctx)
	if err != nil {
		return "", err
	}
	needV4, needV6 := false, false
	for _, ip := range ips {
		if ip.IsIPv6() {
			needV6 = true
		} else {
			needV4 = true
		}
	}
	if !needV4 && !needV6 {
		return "", nil
	}
	publicNet, err := a.cfg.Hetzner.ServerPublicNet(ctx, serverID)
	if err != nil {
		return "", err
	}
	var missing []string
	if needV4 && !publicNet.IPv4 {
		missing = append(missing, "IPv4")
	}
	if needV6 && !publicNet.IPv6 {
		missing = append(missing, "IPv6")
	}
	return strings.Join(missing, " and "), nil
}

// compete takes part in the leader election until the node is no longer eligible or ctx is done. It returns
// whether the agent was the leader at the moment it stopped because of one of these two reasons.
func (a *Agent) compete(ctx context.Context) (wasLeader bool) {
	log := a.cfg.Logger

	// The election gets its own context: on the way out the assigner has to stop before the lease is released,
	// so an assignment that is still in flight cannot overtake the one of the next leader.
	electionCtx, stopElection := context.WithCancel(context.Background())
	defer stopElection()
	workCtx, stopWork := context.WithCancel(context.Background())
	defer stopWork()

	// The work is the assigner, running in the callback of the leader election. client-go starts that callback
	// in a goroutine of its own and does not wait for it, so this is tracked here: compete must not return, and
	// with it a new term must not start, while the assigner of this term is still running.
	var (
		workMu      sync.Mutex
		workStarted bool
		workClosed  bool
		workDone    = make(chan struct{})
	)
	stopAndWait := func() {
		stopWork()
		workMu.Lock()
		workClosed = true
		started := workStarted
		workMu.Unlock()
		if started {
			<-workDone
		}
	}

	lock := newTrackedLock(&resourcelock.LeaseLock{
		LeaseMeta:  metav1.ObjectMeta{Namespace: a.cfg.LeaseNamespace, Name: a.cfg.LeaseName},
		Client:     a.cfg.LeaseKube.CoordinationV1(),
		LockConfig: resourcelock.ResourceLockConfig{Identity: a.identity, EventRecorder: a.recorder},
	})
	a.lock.Store(lock)
	elector, err := leaderelection.NewLeaderElector(leaderelection.LeaderElectionConfig{
		Lock:            lock,
		LeaseDuration:   a.cfg.LeaseDuration,
		RenewDeadline:   a.cfg.RenewDeadline,
		RetryPeriod:     a.cfg.RetryPeriod,
		ReleaseOnCancel: true,
		Name:            a.cfg.LeaseName,
		Callbacks: leaderelection.LeaderCallbacks{
			OnStartedLeading: func(leading context.Context) {
				workMu.Lock()
				if workClosed {
					workMu.Unlock()
					return
				}
				workStarted = true
				workMu.Unlock()
				defer close(workDone)
				// Stop the work as well when the lease is lost without our doing.
				stop := context.AfterFunc(leading, stopWork)
				defer stop()

				a.leader.Store(true)
				a.cfg.Metrics.SetLeader(true)
				log.Info("became leader")
				a.assigner.Run(workCtx)
			},
			OnStoppedLeading: func() {
				if a.leader.Swap(false) {
					a.cfg.Metrics.SetLeader(false)
					log.Info("stopped leading")
				}
			},
		},
	})
	if err != nil {
		// The configuration is validated at startup, so this does not happen in practice.
		log.Error("could not set up the leader election", "error", err)
		select {
		case <-ctx.Done():
		case <-time.After(a.cfg.RetryPeriod):
		}
		return false
	}

	asked := make(chan bool, 1)
	go func() {
		stopped := make(chan struct{})
		go func() {
			a.gate.wait(electionCtx, false)
			close(stopped)
		}()
		select {
		case <-electionCtx.Done():
			// The election ended on its own.
			asked <- false
			return
		case <-ctx.Done():
			log.Info("shutting down, giving up the lease")
			if a.leader.Load() {
				a.recorder.Eventf(a.leaseRef, corev1.EventTypeNormal, "HandingOver",
					"%s shuts down and gives up the lease", a.cfg.NodeName)
			}
		case <-stopped:
			if electionCtx.Err() != nil {
				asked <- false
				return
			}
			reason := a.gate.reason()
			log.Info("node is no longer eligible, giving up the lease", "reason", reason)
			if a.leader.Load() {
				a.recorder.Eventf(a.leaseRef, corev1.EventTypeWarning, "LeaseReleased",
					"%s gives up the lease: %s", a.cfg.NodeName, reason)
			}
		}
		leading := a.leader.Load()
		stopAndWait()
		asked <- leading
		stopElection()
	}()

	elector.Run(electionCtx)
	stopElection()
	wasLeader = <-asked
	// Also when the lease was lost without our doing: wait for the assigner of this term.
	stopAndWait()
	// The callback that sets the flag may have run after the one that clears it. The metrics are reset in any
	// case, and only now: the last reconcile of the assigner may have written them after OnStoppedLeading.
	a.leader.Store(false)
	a.cfg.Metrics.SetLeader(false)
	return wasLeader
}

// handover waits until another node has taken over the Floating IPs (FR-9).
func (a *Agent) handover() {
	log := a.cfg.Logger
	log.Info("waiting for another node to take over the Floating IPs", "timeout", a.cfg.HandoverTimeout.String())
	start := time.Now()
	if a.assigner.WaitUntilGone(context.Background(), a.cfg.HandoverTimeout, time.Second) {
		log.Info("the Floating IPs have moved to another node", "after", time.Since(start).Round(time.Millisecond).String())
		return
	}
	log.Warn("no other node took over the Floating IPs in time, they stay assigned to this server")
	a.recorder.Eventf(a.leaseRef, corev1.EventTypeWarning, "HandoverTimeout",
		"%s shut down, but no other node took over the Floating IPs within %s", a.cfg.NodeName, a.cfg.HandoverTimeout)
}

// eventAdapter lets the assigner create events without knowing about Kubernetes.
type eventAdapter struct{ a *Agent }

func (e eventAdapter) Event(eventType, reason, message string) {
	e.a.recorder.Event(e.a.leaseRef, eventType, reason, fmt.Sprintf("%s: %s", e.a.cfg.NodeName, message))
}

// eventScheme knows just the types events are created for. The full client-go scheme would pull every API
// group into the binary.
func eventScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = coordinationv1.AddToScheme(scheme)
	return scheme
}
