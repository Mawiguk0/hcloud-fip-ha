// Package assigner keeps the Floating IPs of the group on one server. It is the work the leader does.
package assigner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Mawiguk0/hcloud-fip-ha/internal/hetzner"
)

// Event types, as in Kubernetes.
const (
	EventNormal  = "Normal"
	EventWarning = "Warning"
)

// ensureTimeout bounds one attempt to list and assign the Floating IPs.
const ensureTimeout = time.Minute

// ErrNoFloatingIPs is returned if the selection matches no Floating IP.
var ErrNoFloatingIPs = errors.New("the selection matches no Floating IP")

// ErrLeadershipUnconfirmed is returned if Floating IPs would have to be moved, but the guard could not confirm
// that this agent still holds the lease.
var ErrLeadershipUnconfirmed = errors.New("not assigning, leadership could not be confirmed")

// Recorder receives events worth showing to an operator (FR-13).
type Recorder interface {
	Event(eventType, reason, message string)
}

// Metrics receives measurements (FR-14).
type Metrics interface {
	Assignment(duration time.Duration, err error)
	Reconcile(total, misassigned int, err error)
	ReconcileFailed()
	Failover()
}

// Config configures an Assigner.
type Config struct {
	Client    hetzner.Client
	Selection hetzner.Selection
	// ServerID is the Hetzner server of the node this agent runs on.
	ServerID int64
	// ReconcileInterval is the time between two checks of the assignment (FR-8).
	ReconcileInterval time.Duration
	// RetryMin and RetryMax bound the exponential backoff after errors (FR-5).
	RetryMin time.Duration
	RetryMax time.Duration
	// RateLimitReserve: if fewer requests than this remain in the rate limit window, periodic reconciles run
	// four times less often. Assignments after becoming leader are never delayed.
	RateLimitReserve int
	// Guard is asked before Floating IPs are moved. It returns an error unless it is certain that this agent
	// still holds the lease. The context the assigner runs with is not enough for that: it is cancelled late
	// if the process was frozen in between. May be nil.
	Guard    func(ctx context.Context) error
	Logger   *slog.Logger
	Recorder Recorder
	Metrics  Metrics
}

// Assigner assigns the Floating IPs of the group to one server and keeps them there.
type Assigner struct {
	cfg         Config
	lastMissing string
}

// New returns an Assigner.
func New(cfg Config) *Assigner {
	return &Assigner{cfg: cfg}
}

// Run is the loop of the leader. It assigns the Floating IPs right away, retries with backoff on errors and
// checks the assignment periodically afterwards. It returns when ctx is done.
func (a *Assigner) Run(ctx context.Context) {
	first := true
	failing := false
	backoff := a.cfg.RetryMin
	for {
		moved, err := a.Ensure(ctx)
		if ctx.Err() != nil {
			return
		}

		var wait time.Duration
		switch {
		case errors.Is(err, ErrNoFloatingIPs):
			// A configuration problem. Retrying fast would only burn the API budget.
			a.reportError(&failing, "NoFloatingIPs", err)
			wait = a.cfg.ReconcileInterval
		case errors.Is(err, ErrLeadershipUnconfirmed):
			// The leader election ends this loop soon, or the lease is renewed and the next attempt works.
			// This is the designed way out after a freeze, not a malfunction: one warning per series.
			if !failing {
				a.cfg.Logger.Warn("leaving the Floating IPs alone", "error", err)
				a.cfg.Recorder.Event(EventWarning, "LeadershipUnconfirmed", err.Error())
			} else {
				a.cfg.Logger.Debug("leaving the Floating IPs alone", "error", err)
			}
			failing = true
			wait = backoff
			backoff = min(backoff*2, a.cfg.RetryMax)
		case err != nil:
			a.reportError(&failing, "AssignmentFailed", err)
			wait = backoff
			backoff = min(backoff*2, a.cfg.RetryMax)
		default:
			if failing {
				a.cfg.Logger.Info("assignment works again")
			}
			failing = false
			backoff = a.cfg.RetryMin
			wait = a.reconcileInterval()
			a.reportSuccess(first, moved)
			first = false
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func (a *Assigner) reportError(failing *bool, reason string, err error) {
	a.cfg.Logger.Error("could not ensure the assignment of the Floating IPs", "error", err)
	// One event per series of failures is enough, the log has every attempt.
	if !*failing {
		a.cfg.Recorder.Event(EventWarning, reason, err.Error())
	}
	*failing = true
}

func (a *Assigner) reportSuccess(first bool, moved []hetzner.FloatingIP) {
	if len(moved) == 0 {
		if first {
			a.cfg.Logger.Info("all Floating IPs are already assigned to this server", "server", a.cfg.ServerID)
		}
		return
	}
	names := describe(moved)
	if first {
		a.cfg.Metrics.Failover()
		a.cfg.Logger.Info("took over Floating IPs", "server", a.cfg.ServerID, "floatingIPs", names)
		a.cfg.Recorder.Event(EventNormal, "FloatingIPsAssigned",
			fmt.Sprintf("Assigned %s to server %d", names, a.cfg.ServerID))
		return
	}
	a.cfg.Logger.Warn("corrected drift: Floating IPs were assigned elsewhere", "server", a.cfg.ServerID, "floatingIPs", names)
	a.cfg.Recorder.Event(EventWarning, "DriftCorrected",
		fmt.Sprintf("Reassigned %s to server %d after they had been moved away", names, a.cfg.ServerID))
}

// reconcileInterval stretches the interval while the rate limit is nearly used up (NFR-2).
func (a *Assigner) reconcileInterval() time.Duration {
	if remaining, ok := a.cfg.Client.RateLimitRemaining(); ok && remaining < a.cfg.RateLimitReserve {
		a.cfg.Logger.Warn("Hetzner API rate limit is nearly used up, reconciling less often", "remaining", remaining)
		return 4 * a.cfg.ReconcileInterval
	}
	return a.cfg.ReconcileInterval
}

// Ensure assigns every Floating IP of the group that is not on the own server. It returns the Floating IPs it
// moved. IPs that are already assigned correctly cost no request beyond the one list call.
func (a *Assigner) Ensure(parent context.Context) (moved []hetzner.FloatingIP, err error) {
	// An action that never finishes must not block the leader for good; the next attempt starts over.
	ctx, cancel := context.WithTimeout(parent, ensureTimeout)
	defer cancel()

	ips, err := a.cfg.Client.FloatingIPs(ctx)
	if err != nil {
		a.cfg.Metrics.ReconcileFailed()
		return nil, err
	}
	a.warnAboutMissing(ips)
	if len(ips) == 0 {
		a.cfg.Metrics.Reconcile(0, 0, ErrNoFloatingIPs)
		return nil, ErrNoFloatingIPs
	}

	var elsewhere []hetzner.FloatingIP
	for _, ip := range ips {
		if ip.ServerID != a.cfg.ServerID {
			elsewhere = append(elsewhere, ip)
		}
	}
	if len(elsewhere) == 0 {
		a.cfg.Metrics.Reconcile(len(ips), 0, nil)
		return nil, nil
	}
	if a.cfg.Guard != nil {
		if err := a.cfg.Guard(ctx); err != nil {
			err = fmt.Errorf("%w: %w", ErrLeadershipUnconfirmed, err)
			a.cfg.Metrics.Reconcile(len(ips), len(elsewhere), err)
			return nil, err
		}
	}

	var (
		mu     sync.Mutex
		errs   []error
		failed []hetzner.FloatingIP
		wg     sync.WaitGroup
	)
	for _, ip := range elsewhere {
		wg.Go(func() {
			start := time.Now()
			err := a.cfg.Client.Assign(ctx, ip.ID, a.cfg.ServerID)
			a.cfg.Metrics.Assignment(time.Since(start), err)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, err)
				failed = append(failed, ip)
				return
			}
			moved = append(moved, ip)
		})
	}
	wg.Wait()
	byName := func(x, y hetzner.FloatingIP) int { return strings.Compare(x.Name, y.Name) }
	slices.SortFunc(moved, byName)
	slices.SortFunc(failed, byName)

	if parent.Err() != nil {
		a.reportInterrupted(moved, failed)
	}
	err = errors.Join(errs...)
	a.cfg.Metrics.Reconcile(len(ips), len(errs), err)
	return moved, err
}

// reportInterrupted is called when the leadership ended while assignments were in flight. Run reports nothing
// in that case, but the requests were sent: Hetzner carries out an assignment it has accepted, whether or not
// anybody waits for the result. Without this, such a move would show up nowhere on this node.
func (a *Assigner) reportInterrupted(moved, unknown []hetzner.FloatingIP) {
	if len(moved) > 0 {
		a.cfg.Logger.Warn("assigned Floating IPs while the leadership ended", "server", a.cfg.ServerID,
			"floatingIPs", describe(moved))
	}
	if len(unknown) > 0 {
		a.cfg.Logger.Warn("the leadership ended while assignments were in flight, their outcome is unknown",
			"server", a.cfg.ServerID, "floatingIPs", describe(unknown))
	}
	if len(moved)+len(unknown) > 0 {
		a.cfg.Recorder.Event(EventWarning, "AssignmentInterrupted", fmt.Sprintf(
			"Assignments to server %d were sent while the leadership ended: %s finished, the outcome of %s is unknown",
			a.cfg.ServerID, orNone(describe(moved)), orNone(describe(unknown))))
	}
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

func (a *Assigner) warnAboutMissing(found []hetzner.FloatingIP) {
	missing := strings.Join(a.cfg.Selection.Missing(found), ", ")
	if missing != "" && missing != a.lastMissing {
		a.cfg.Logger.Warn("configured Floating IPs do not exist in the Hetzner project", "missing", missing)
		a.cfg.Recorder.Event(EventWarning, "FloatingIPNotFound", "Configured Floating IPs not found: "+missing)
	}
	a.lastMissing = missing
}

// WaitUntilGone waits until no Floating IP of the group is assigned to the own server any more, i.e. until
// another node has taken over (FR-9). It returns false if that did not happen within the timeout.
func (a *Assigner) WaitUntilGone(ctx context.Context, timeout, pollInterval time.Duration) bool {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		ips, err := a.cfg.Client.FloatingIPs(ctx)
		switch {
		case ctx.Err() != nil:
			return false
		case err != nil:
			a.cfg.Logger.Warn("could not check whether the Floating IPs have moved", "error", err)
		case !slices.ContainsFunc(ips, func(ip hetzner.FloatingIP) bool { return ip.ServerID == a.cfg.ServerID }):
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(pollInterval):
		}
	}
}

func describe(ips []hetzner.FloatingIP) string {
	parts := make([]string, 0, len(ips))
	for _, ip := range ips {
		parts = append(parts, fmt.Sprintf("%s (%s)", ip.Name, ip.IP))
	}
	return strings.Join(parts, ", ")
}
