package metrics

import (
	"errors"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestMetrics(t *testing.T) {
	m := New("test")
	m.SetLeader(true)
	m.SetLeader(false)
	m.SetState(true, false, true)
	m.HealthCheck("http://:9000/ping", true)
	m.HealthCheck("http://:9000/ping", false)
	m.Assignment(time.Second, nil)
	m.Assignment(time.Second, errors.New("failed"))
	m.Reconcile(2, 1, errors.New("failed"))
	m.Reconcile(2, 0, nil)
	m.Failover()
	m.APIRequest("200")
	m.APIRequest("error")
	m.APIRequest("anything else")
	m.RateLimitRemaining(3500)

	checks := map[string]float64{
		"hcloud_fip_ha_leader":                    testutil.ToFloat64(m.leader),
		"hcloud_fip_ha_leader_transitions_total":  testutil.ToFloat64(m.transitions),
		"hcloud_fip_ha_eligible":                  testutil.ToFloat64(m.eligible),
		"hcloud_fip_ha_floating_ips":              testutil.ToFloat64(m.floatingIPs),
		"hcloud_fip_ha_floating_ips_misassigned":  testutil.ToFloat64(m.misassigned),
		"hcloud_fip_ha_assignments_total success": testutil.ToFloat64(m.assignments.WithLabelValues("success")),
		"hcloud_fip_ha_assignments_total error":   testutil.ToFloat64(m.assignments.WithLabelValues("error")),
		"hcloud_fip_ha_api_requests_total 200":    testutil.ToFloat64(m.apiRequests.WithLabelValues("200")),
		"hcloud_fip_ha_api_requests_total error":  testutil.ToFloat64(m.apiRequests.WithLabelValues("error")),
		"hcloud_fip_ha_api_ratelimit_remaining":   testutil.ToFloat64(m.rateLimitRemained),
	}
	want := map[string]float64{
		"hcloud_fip_ha_leader":                    0,
		"hcloud_fip_ha_leader_transitions_total":  1,
		"hcloud_fip_ha_eligible":                  1,
		"hcloud_fip_ha_floating_ips":              2,
		"hcloud_fip_ha_floating_ips_misassigned":  0,
		"hcloud_fip_ha_assignments_total success": 1,
		"hcloud_fip_ha_assignments_total error":   1,
		"hcloud_fip_ha_api_requests_total 200":    1,
		"hcloud_fip_ha_api_requests_total error":  2,
		"hcloud_fip_ha_api_ratelimit_remaining":   3500,
	}
	for name, got := range checks {
		if got != want[name] {
			t.Errorf("%s = %v, want %v", name, got, want[name])
		}
	}
	if testutil.ToFloat64(m.lastFailover) == 0 || testutil.ToFloat64(m.lastReconcile) == 0 {
		t.Error("timestamps not set")
	}

	// A reconcile that could not list the Floating IPs counts as an error and leaves the gauges alone.
	m.SetLeader(true)
	m.Reconcile(2, 1, errors.New("failed"))
	before := testutil.ToFloat64(m.reconciles.WithLabelValues("error"))
	m.ReconcileFailed()
	if testutil.ToFloat64(m.floatingIPs) != 2 || testutil.ToFloat64(m.misassigned) != 1 {
		t.Error("a failed list changed the gauges of the leader")
	}
	if got := testutil.ToFloat64(m.reconciles.WithLabelValues("error")); got != before+1 {
		t.Errorf("a failed list was not counted as an error: %v -> %v", before, got)
	}
	m.SetLeader(false)

	// The end of a term clears what only a leader knows.
	m.SetLeader(true)
	m.Reconcile(2, 2, errors.New("failed"))
	m.SetLeader(false)
	if got := testutil.ToFloat64(m.misassigned) + testutil.ToFloat64(m.floatingIPs); got != 0 {
		t.Errorf("gauges of the leader are not reset at the end of the term: %v", got)
	}

	// Every metric can be gathered, and the names follow the Prometheus conventions.
	problems, err := testutil.GatherAndLint(m.Registry)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range problems {
		t.Errorf("%s: %s", p.Metric, p.Text)
	}
}
