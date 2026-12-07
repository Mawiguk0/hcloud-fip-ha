// Package metrics defines the Prometheus metrics of hcloud-fip-ha (FR-14).
package metrics

import (
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
)

const namespace = "hcloud_fip_ha"

// Metrics holds all collectors. Create it with New.
type Metrics struct {
	Registry *prometheus.Registry

	leader            prometheus.Gauge
	healthy           prometheus.Gauge
	cordoned          prometheus.Gauge
	eligible          prometheus.Gauge
	transitions       prometheus.Counter
	checkResults      *prometheus.CounterVec
	floatingIPs       prometheus.Gauge
	misassigned       prometheus.Gauge
	assignments       *prometheus.CounterVec
	assignDuration    prometheus.Histogram
	reconciles        *prometheus.CounterVec
	lastReconcile     prometheus.Gauge
	lastFailover      prometheus.Gauge
	apiRequests       *prometheus.CounterVec
	rateLimitRemained prometheus.Gauge
}

// New creates the metrics and registers them in a new registry.
func New(version string) *Metrics {
	m := &Metrics{
		Registry: prometheus.NewRegistry(),
		leader: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace, Name: "leader",
			Help: "1 if this agent holds the lease and is responsible for the Floating IPs, otherwise 0.",
		}),
		healthy: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace, Name: "healthy",
			Help: "1 if the local health checks count as passed (after hysteresis), otherwise 0.",
		}),
		cordoned: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace, Name: "node_cordoned",
			Help: "1 if the node is cordoned (spec.unschedulable), otherwise 0.",
		}),
		eligible: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace, Name: "eligible",
			Help: "1 if this agent competes for the lease (healthy and not cordoned), otherwise 0.",
		}),
		transitions: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: namespace, Name: "leader_transitions_total",
			Help: "Number of times this agent became leader.",
		}),
		checkResults: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "health_checks_total",
			Help: "Number of executed health checks by check and result (pass, fail).",
		}, []string{"check", "result"}),
		floatingIPs: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace, Name: "floating_ips",
			Help: "Number of Floating IPs in the group, as seen by the leader in its last reconcile.",
		}),
		misassigned: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace, Name: "floating_ips_misassigned",
			Help: "Number of Floating IPs the leader could not assign to its server in its last reconcile.",
		}),
		assignments: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "assignments_total",
			Help: "Number of Floating IP assignments by result (success, error).",
		}, []string{"result"}),
		assignDuration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Namespace: namespace, Name: "assignment_duration_seconds",
			Help:    "Time from the assign request until Hetzner reports the action as finished.",
			Buckets: []float64{0.25, 0.5, 1, 2, 3, 5, 8, 13, 21, 34},
		}),
		reconciles: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "reconciles_total",
			Help: "Number of reconcile runs of the leader by result (success, error).",
		}, []string{"result"}),
		lastReconcile: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace, Name: "last_successful_reconcile_timestamp_seconds",
			Help: "Unix time of the last reconcile in which all Floating IPs were on the server of the leader.",
		}),
		lastFailover: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace, Name: "last_failover_timestamp_seconds",
			Help: "Unix time at which this agent last took over Floating IPs after becoming leader. 0 if never.",
		}),
		apiRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "api_requests_total",
			Help: "Number of Hetzner Cloud API requests by HTTP status code (\"error\" if there was no response).",
		}, []string{"code"}),
		rateLimitRemained: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace, Name: "api_ratelimit_remaining",
			Help: "Remaining Hetzner Cloud API requests in the current window, from the last response. -1 if unknown.",
		}),
	}
	info := prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: namespace, Name: "build_info",
		Help:        "Build information. The value is always 1.",
		ConstLabels: prometheus.Labels{"version": version},
	})
	info.Set(1)
	m.rateLimitRemained.Set(-1)
	for _, result := range []string{"success", "error"} {
		m.assignments.WithLabelValues(result)
		m.reconciles.WithLabelValues(result)
	}

	m.Registry.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		info, m.leader, m.healthy, m.cordoned, m.eligible, m.transitions, m.checkResults, m.floatingIPs,
		m.misassigned, m.assignments, m.assignDuration, m.reconciles, m.lastReconcile, m.lastFailover,
		m.apiRequests, m.rateLimitRemained,
	)
	return m
}

func boolValue(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// SetLeader records whether this agent is the leader.
//
// The gauges that describe what the leader sees are reset when the term ends. A standby does not look at the
// Floating IPs, so the last values of its term would stay for good, and "misassigned" would keep an alert firing
// although another node has long taken over.
func (m *Metrics) SetLeader(leader bool) {
	m.leader.Set(boolValue(leader))
	if leader {
		m.transitions.Inc()
		return
	}
	m.floatingIPs.Set(0)
	m.misassigned.Set(0)
}

// SetState records the inputs of the decision to compete for the lease.
func (m *Metrics) SetState(healthy, cordoned, eligible bool) {
	m.healthy.Set(boolValue(healthy))
	m.cordoned.Set(boolValue(cordoned))
	m.eligible.Set(boolValue(eligible))
}

// HealthCheck records the result of one health check.
func (m *Metrics) HealthCheck(check string, pass bool) {
	result := "fail"
	if pass {
		result = "pass"
	}
	m.checkResults.WithLabelValues(check, result).Inc()
}

// Assignment records one assign call.
func (m *Metrics) Assignment(duration time.Duration, err error) {
	if err != nil {
		m.assignments.WithLabelValues("error").Inc()
		return
	}
	m.assignments.WithLabelValues("success").Inc()
	m.assignDuration.Observe(duration.Seconds())
}

// ReconcileFailed records a reconcile that could not even list the Floating IPs. The two gauges keep their last
// values: what the leader does not know is not zero.
func (m *Metrics) ReconcileFailed() {
	m.reconciles.WithLabelValues("error").Inc()
}

// Reconcile records a reconcile that got as far as knowing where the Floating IPs are.
func (m *Metrics) Reconcile(total, misassigned int, err error) {
	m.floatingIPs.Set(float64(total))
	m.misassigned.Set(float64(misassigned))
	if err != nil {
		m.reconciles.WithLabelValues("error").Inc()
		return
	}
	m.reconciles.WithLabelValues("success").Inc()
	m.lastReconcile.SetToCurrentTime()
}

// Failover records that this agent took over Floating IPs after becoming leader.
func (m *Metrics) Failover() {
	m.lastFailover.SetToCurrentTime()
}

// APIRequest implements hetzner.Observer.
func (m *Metrics) APIRequest(code string) {
	if _, err := strconv.Atoi(code); err != nil {
		code = "error"
	}
	m.apiRequests.WithLabelValues(code).Inc()
}

// RateLimitRemaining implements hetzner.Observer.
func (m *Metrics) RateLimitRemaining(remaining int) {
	m.rateLimitRemained.Set(float64(remaining))
}
