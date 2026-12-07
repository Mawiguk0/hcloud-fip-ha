package kubeclient

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

const leaseJSON = `{"apiVersion":"coordination.k8s.io/v1","kind":"Lease","metadata":{"name":"hcloud-fip-ha","namespace":"kube-system"}}`

// apiServers stands in for the "kubernetes" Service with several API servers behind it. Each connection is one
// API server. A dead one accepts requests and never answers, like a machine that was powered off.
type apiServers struct {
	mu          sync.Mutex
	dead        map[string]bool
	connections map[string]bool
	release     chan struct{}
}

func (a *apiServers) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	a.connections[r.RemoteAddr] = true
	dead := a.dead[r.RemoteAddr]
	a.mu.Unlock()
	if dead {
		select {
		case <-r.Context().Done():
		case <-a.release:
		}
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(leaseJSON))
}

// killAll marks the API servers behind all current connections as dead.
func (a *apiServers) killAll() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for addr := range a.connections {
		a.dead[addr] = true
	}
}

func (a *apiServers) count() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.connections)
}

func start(t *testing.T) (*apiServers, *rest.Config) {
	t.Helper()
	api := &apiServers{dead: map[string]bool{}, connections: map[string]bool{}, release: make(chan struct{})}
	server := httptest.NewUnstartedServer(api)
	// HTTP/2, as between client-go and a real API server.
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(func() {
		close(api.release)
		server.Close()
	})
	return api, &rest.Config{Host: server.URL, TLSClientConfig: rest.TLSClientConfig{Insecure: true}}
}

func getLease(client kubernetes.Interface) error {
	_, err := client.CoordinationV1().Leases("kube-system").Get(context.Background(), "hcloud-fip-ha", metav1.GetOptions{})
	return err
}

func TestLeaseClientLeavesADeadAPIServer(t *testing.T) {
	api, base := start(t)
	client, err := kubernetes.NewForConfig(LeaseConfig(base, 300*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}

	if err := getLease(client); err != nil {
		t.Fatalf("first request: %v", err)
	}
	if err := getLease(client); err != nil {
		t.Fatalf("second request: %v", err)
	}
	if got := api.count(); got != 1 {
		t.Fatalf("expected the requests to share one connection, got %d", got)
	}

	// The API server behind the connection dies without closing it.
	api.killAll()
	if err := getLease(client); err == nil {
		t.Fatal("a request to a dead API server succeeded")
	}
	// The next attempt must not go into the same connection again.
	if err := getLease(client); err != nil {
		t.Fatalf("the client did not leave the dead API server: %v", err)
	}
	if got := api.count(); got != 2 {
		t.Fatalf("expected a second connection, got %d", got)
	}
}

func TestOrdinaryClientStaysOnADeadAPIServer(t *testing.T) {
	// The control: without LeaseConfig the retry goes into the dead connection. If this ever fails, client-go
	// has changed and LeaseConfig may no longer be needed.
	api, base := start(t)
	base.Timeout = 300 * time.Millisecond
	client, err := kubernetes.NewForConfig(base)
	if err != nil {
		t.Fatal(err)
	}
	if err := getLease(client); err != nil {
		t.Fatalf("first request: %v", err)
	}
	api.killAll()
	for range 2 {
		if err := getLease(client); err == nil {
			t.Fatal("a request to a dead API server succeeded")
		}
	}
	if got := api.count(); got != 1 {
		t.Fatalf("expected the ordinary client to stay on its connection, got %d connections", got)
	}
}

func TestCloseOnErrorCanBeUnwrapped(t *testing.T) {
	inner := http.DefaultTransport
	var rt http.RoundTripper = &closeOnError{next: inner, closeAll: func() {}}

	wrapper, ok := rt.(utilnet.RoundTripperWrapper)
	if !ok {
		t.Fatal("closeOnError does not implement RoundTripperWrapper, so client-go cannot cancel requests through it")
	}
	if wrapper.WrappedRoundTripper() != inner {
		t.Error("WrappedRoundTripper did not return the transport underneath")
	}
}
