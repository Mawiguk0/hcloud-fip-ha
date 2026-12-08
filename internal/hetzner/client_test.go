package hetzner_test

import (
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Mawiguk0/hcloud-fip-ha/internal/hetzner"
	"github.com/Mawiguk0/hcloud-fip-ha/internal/hetzner/hetznermock"
)

const testToken = "test-token-not-a-real-one"

type observer struct {
	mu        sync.Mutex
	codes     map[string]int
	remaining int
}

func (o *observer) APIRequest(code string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.codes == nil {
		o.codes = map[string]int{}
	}
	o.codes[code]++
}

func (o *observer) RateLimitRemaining(n int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.remaining = n
}

func setup(t *testing.T, selection hetzner.Selection) (*hetznermock.Server, *hetzner.HCloud, *observer, string) {
	t.Helper()
	mock := hetznermock.New(testToken)
	mock.AddServer("node-1", 101)
	mock.AddServer("node-2", 102)
	mock.AddFloatingIP(1, "ingress-v4", "192.0.2.10", map[string]string{"role": "ingress"}, 101)
	mock.AddFloatingIP(2, "ingress-v6", "2001:db8:1234::/64", map[string]string{"role": "ingress"}, 0)
	mock.AddFloatingIP(3, "other", "192.0.2.20", map[string]string{"role": "mail"}, 102)
	srv := httptest.NewServer(mock)
	t.Cleanup(srv.Close)

	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte(testToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	obs := &observer{}
	client, err := hetzner.New(hetzner.Options{
		TokenFile: tokenFile,
		Endpoint:  srv.URL + "/v1",
		Selection: selection,
		Version:   "test",
		Observer:  obs,
	})
	if err != nil {
		t.Fatal(err)
	}
	return mock, client, obs, tokenFile
}

func TestFloatingIPsByLabelSelector(t *testing.T) {
	_, client, obs, _ := setup(t, hetzner.Selection{LabelSelector: "role=ingress"})
	ips, err := client.FloatingIPs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(ips) != 2 || ips[0].Name != "ingress-v4" || ips[1].Name != "ingress-v6" {
		t.Fatalf("unexpected floating IPs: %+v", ips)
	}
	if ips[0].ServerID != 101 || ips[1].ServerID != hetzner.Unassigned {
		t.Fatalf("unexpected assignment: %+v", ips)
	}
	// IPv6 Floating IPs are networks, and the API returns them in CIDR notation.
	if ips[0].IP != "192.0.2.10" || ips[1].IP != "2001:db8:1234::/64" {
		t.Fatalf("unexpected addresses: %q, %q", ips[0].IP, ips[1].IP)
	}
	if obs.codes["200"] != 1 {
		t.Fatalf("expected one request with status 200, got %v", obs.codes)
	}
	remaining, ok := client.RateLimitRemaining()
	if !ok || remaining != 3599 || obs.remaining != 3599 {
		t.Fatalf("unexpected rate limit: %d %v, observer %d", remaining, ok, obs.remaining)
	}
}

func TestFloatingIPsByNameAndID(t *testing.T) {
	selection := hetzner.Selection{Names: []string{"ingress-v6", "3", "missing"}}
	_, client, _, _ := setup(t, selection)
	ips, err := client.FloatingIPs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(ips) != 2 || ips[0].ID != 2 || ips[1].ID != 3 {
		t.Fatalf("unexpected floating IPs: %+v", ips)
	}
	if missing := selection.Missing(ips); len(missing) != 1 || missing[0] != "missing" {
		t.Fatalf("unexpected missing: %v", missing)
	}
}

func TestAssignWaitsForTheAction(t *testing.T) {
	mock, client, _, _ := setup(t, hetzner.Selection{LabelSelector: "role=ingress"})
	mock.SetActionDelay(300 * time.Millisecond)

	start := time.Now()
	if err := client.Assign(context.Background(), 1, 102); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed < 300*time.Millisecond {
		t.Fatalf("Assign returned after %s, before the action was finished", elapsed)
	}
	if got := mock.ServerOf(1); got != 102 {
		t.Fatalf("floating IP 1 is on server %d, want 102", got)
	}
}

func TestAssignReturnsAPIErrors(t *testing.T) {
	mock, client, obs, _ := setup(t, hetzner.Selection{LabelSelector: "role=ingress"})
	mock.FailNextAssigns(1)
	if err := client.Assign(context.Background(), 1, 102); err == nil {
		t.Fatal("expected an error")
	}
	if got := mock.ServerOf(1); got != 101 {
		t.Fatalf("floating IP 1 moved to server %d although the request failed", got)
	}
	if obs.codes["423"] != 1 {
		t.Fatalf("expected one request with status 423 and no retry, got %v", obs.codes)
	}
	if err := client.Assign(context.Background(), 1, 102); err != nil {
		t.Fatal(err)
	}
}

func TestServerIDByName(t *testing.T) {
	_, client, _, _ := setup(t, hetzner.Selection{LabelSelector: "role=ingress"})
	id, err := client.ServerIDByName(context.Background(), "node-2")
	if err != nil || id != 102 {
		t.Fatalf("got %d, %v", id, err)
	}
	_, err = client.ServerIDByName(context.Background(), "node-9")
	if !errors.Is(err, hetzner.ErrServerNotFound) {
		t.Fatalf("expected ErrServerNotFound, got %v", err)
	}
}

func TestTokenIsReadForEveryRequestAndNeverLeaks(t *testing.T) {
	mock, client, _, tokenFile := setup(t, hetzner.Selection{LabelSelector: "role=ingress"})

	// The token is rotated at Hetzner first: requests fail, and the error must not contain the token.
	mock.SetToken("rotated-token")
	_, err := client.FloatingIPs(context.Background())
	if err == nil {
		t.Fatal("expected an authentication error")
	}
	if strings.Contains(err.Error(), testToken) {
		t.Fatalf("error message contains the token: %v", err)
	}

	// Then the Secret is updated: the next request works without a restart.
	if err := os.WriteFile(tokenFile, []byte("rotated-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := client.FloatingIPs(context.Background()); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(tokenFile, []byte("  \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := client.FloatingIPs(context.Background()); err == nil {
		t.Fatal("expected an error for an empty token file")
	}
}

func TestNewRequiresAToken(t *testing.T) {
	if _, err := hetzner.New(hetzner.Options{}); err == nil {
		t.Fatal("expected an error")
	}
	if _, err := hetzner.New(hetzner.Options{TokenFile: filepath.Join(t.TempDir(), "missing")}); err == nil {
		t.Fatal("expected an error for a missing token file")
	}
}

func TestNewConnectionsGiveUpEarly(t *testing.T) {
	// 192.0.2.0/24 is reserved for documentation and not routed: the connect gets no answer.
	client, err := hetzner.New(hetzner.Options{Token: "test", Endpoint: "http://192.0.2.1:81/v1", RequestTimeout: 30 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err = client.FloatingIPs(context.Background())
	if err == nil {
		t.Fatal("expected an error from an address that does not answer")
	}
	// The connect timeout is 3 s, far below the request timeout of this client.
	if took := time.Since(start); took > 6*time.Second {
		t.Errorf("a connect without an answer took %s, it should give up after about 3s", took)
	}
}

func TestServerPublicNet(t *testing.T) {
	mock, client, _, _ := setup(t, hetzner.Selection{LabelSelector: "role=ingress"})
	mock.SetPublicNet(102, true, false)
	ctx := context.Background()

	for id, want := range map[int64]hetzner.PublicNet{101: {IPv4: true, IPv6: true}, 102: {IPv4: true}} {
		got, err := client.ServerPublicNet(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("server %d: got %+v, want %+v", id, got, want)
		}
	}
	if _, err := client.ServerPublicNet(ctx, 999); !errors.Is(err, hetzner.ErrServerNotFound) {
		t.Errorf("unknown server: got %v, want ErrServerNotFound", err)
	}

	// The mock refuses what the real API refuses: an IPv6 Floating IP on a server without a primary IPv6.
	if err := client.Assign(ctx, 2, 102); err == nil || !strings.Contains(err.Error(), "no public network interface") {
		t.Errorf("assign IPv6 to a server without IPv6: got %v", err)
	}
	if err := client.Assign(ctx, 1, 102); err != nil {
		t.Errorf("assign IPv4: %v", err)
	}
}

func TestFloatingIPFamily(t *testing.T) {
	if (hetzner.FloatingIP{IP: "192.0.2.10"}).IsIPv6() || !(hetzner.FloatingIP{IP: "2001:db8:1234::/64"}).IsIPv6() {
		t.Error("wrong address family")
	}
}

func TestRateLimitOfActionEndpointsIsNotMixedIn(t *testing.T) {
	mock, client, obs, _ := setup(t, hetzner.Selection{LabelSelector: "role=ingress"})
	mock.SetActionDelay(20 * time.Millisecond)
	ctx := context.Background()
	if _, err := client.FloatingIPs(ctx); err != nil {
		t.Fatal(err)
	}
	// The assign request and the polling of its action answer with the limit of the action endpoints (7200).
	if err := client.Assign(ctx, 2, 102); err != nil {
		t.Fatal(err)
	}
	if remaining, ok := client.RateLimitRemaining(); !ok || remaining != 3599 || obs.remaining != 3599 {
		t.Fatalf("rate limit after an assignment: %d %v, observer %d, want the 3599 of the list request", remaining, ok, obs.remaining)
	}
}
