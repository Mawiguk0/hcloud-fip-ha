package health

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestHysteresis(t *testing.T) {
	h := hysteresis{unhealthyAfter: 3, healthyAfter: 2}
	steps := []struct {
		pass    bool
		healthy bool
		decided bool
		changed bool
	}{
		{true, false, false, false},  // 1 pass: not enough
		{false, false, false, false}, // resets the passes
		{true, false, false, false},
		{true, true, true, true}, // 2 passes in a row
		{false, true, true, false},
		{false, true, true, false},
		{true, true, true, false}, // resets the failures
		{false, true, true, false},
		{false, true, true, false},
		{false, false, true, true}, // 3 failures in a row
		{true, false, true, false},
		{true, true, true, true},
	}
	for i, s := range steps {
		changed := h.observe(s.pass)
		if changed != s.changed || h.healthy != s.healthy || h.decided != s.decided {
			t.Fatalf("step %d: got changed=%v healthy=%v decided=%v, want %+v", i, changed, h.healthy, h.decided, s)
		}
	}
}

func TestHysteresisDecidesUnhealthyAtStart(t *testing.T) {
	h := hysteresis{unhealthyAfter: 2, healthyAfter: 2}
	h.observe(false)
	if h.decided {
		t.Fatal("decided after one failure")
	}
	if changed := h.observe(false); changed || !h.decided || h.healthy {
		t.Fatalf("got changed=%v decided=%v healthy=%v", changed, h.decided, h.healthy)
	}
}

func hostPort(t *testing.T, rawURL string) (string, string) {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	return u.Hostname(), u.Port()
}

func TestHTTPCheck(t *testing.T) {
	var status atomic.Int64
	status.Store(http.StatusOK)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ping" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(int(status.Load()))
	}))
	defer srv.Close()
	host, port := hostPort(t, srv.URL)

	// The host is left out in the specification and filled in from the host IP.
	check, err := ParseCheck("http://:"+port+"/ping", host, HTTPOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := check.Run(context.Background()); err != nil {
		t.Fatalf("expected a pass, got %v", err)
	}
	status.Store(http.StatusServiceUnavailable)
	if err := check.Run(context.Background()); err == nil {
		t.Fatal("expected a failure for status 503")
	}
	status.Store(http.StatusFound)
	if err := check.Run(context.Background()); err == nil {
		t.Fatal("expected a failure for a redirect")
	}

	explicit, err := ParseCheck("http://"+host+":"+port+"/ping", "", HTTPOptions{ExpectedStatus: []int{302, 503}})
	if err != nil {
		t.Fatal(err)
	}
	if err := explicit.Run(context.Background()); err != nil {
		t.Fatalf("expected a pass for an explicitly expected status, got %v", err)
	}
	status.Store(http.StatusOK)
	if err := explicit.Run(context.Background()); err == nil {
		t.Fatal("expected a failure for a status that is not in the list")
	}
}

func TestHTTPSCheck(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	host, port := hostPort(t, srv.URL)

	verified, err := ParseCheck("https://:"+port+"/", host, HTTPOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := verified.Run(context.Background()); err == nil {
		t.Fatal("expected a certificate error")
	}
	insecure, err := ParseCheck("https+insecure://:"+port+"/", host, HTTPOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := insecure.Run(context.Background()); err != nil {
		t.Fatalf("expected a pass, got %v", err)
	}
}

func TestTCPCheck(t *testing.T) {
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	host, port, _ := net.SplitHostPort(ln.Addr().String())
	check, err := ParseCheck("tcp://:"+port, host, HTTPOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := check.Run(context.Background()); err != nil {
		t.Fatalf("expected a pass, got %v", err)
	}
	_ = ln.Close()
	if err := check.Run(context.Background()); err == nil {
		t.Fatal("expected a failure after the listener was closed")
	}
}

func TestParseCheckErrors(t *testing.T) {
	for _, spec := range []string{"udp://:53", "tcp://:443/path", "tcp://192.0.2.1", "://", "ping"} {
		if _, err := ParseCheck(spec, "192.0.2.1", HTTPOptions{}); err == nil {
			t.Errorf("%q: expected an error", spec)
		}
	}
	if _, err := ParseCheck("tcp://:443", "", HTTPOptions{}); err == nil {
		t.Error("expected an error without host and host IP")
	}
	check, err := ParseCheck("http://:8080/ready", "2001:db8::1", HTTPOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := check.(*httpCheck).url; got != "http://[2001:db8::1]:8080/ready" {
		t.Errorf("unexpected URL for an IPv6 host IP: %s", got)
	}
}

type funcCheck struct {
	name string
	fail *atomic.Bool
}

func (c funcCheck) Name() string { return c.name }
func (c funcCheck) Run(context.Context) error {
	if c.fail.Load() {
		return errors.New("failing")
	}
	return nil
}

func TestCheckerReportsChanges(t *testing.T) {
	var fail atomic.Bool
	var mu sync.Mutex
	var changes []bool
	checker, err := NewChecker(Config{
		Checks:         []Check{funcCheck{"a", new(atomic.Bool)}, funcCheck{"b", &fail}},
		Interval:       5 * time.Millisecond,
		Timeout:        time.Second,
		UnhealthyAfter: 2,
		HealthyAfter:   2,
		OnChange: func(healthy bool, cause error) {
			mu.Lock()
			defer mu.Unlock()
			if !healthy && cause == nil {
				t.Error("no cause given for an unhealthy state")
			}
			changes = append(changes, healthy)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if checker.Healthy() || checker.Decided() {
		t.Fatal("a checker with checks must start unhealthy and undecided")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go checker.Run(ctx)

	waitFor(t, func() bool { return checker.Healthy() })
	fail.Store(true)
	waitFor(t, func() bool { return !checker.Healthy() })
	fail.Store(false)
	waitFor(t, func() bool { return checker.Healthy() })

	mu.Lock()
	defer mu.Unlock()
	if len(changes) != 3 || !changes[0] || changes[1] || !changes[2] {
		t.Fatalf("unexpected changes: %v", changes)
	}
}

func TestCheckerWithoutChecksIsHealthy(t *testing.T) {
	checker, err := NewChecker(Config{UnhealthyAfter: 1, HealthyAfter: 1})
	if err != nil {
		t.Fatal(err)
	}
	if !checker.Healthy() || !checker.Decided() {
		t.Fatal("a checker without checks must be healthy")
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(2 * time.Millisecond)
	}
}
