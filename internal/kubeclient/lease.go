// Package kubeclient builds the Kubernetes client configuration for the leader election.
package kubeclient

import (
	"net"
	"net/http"
	"time"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/connrotation"
)

// LeaseConfig returns a copy of base for the client that reads and writes the Lease.
//
// Two things differ from an ordinary client:
//
//   - Every request has a timeout, so a hanging request cannot outlive the lease.
//   - After a request that got no response, all connections of this client are closed, and the next request
//     dials again.
//
// The second point is what makes a failover fast when an API server dies together with its machine. In a cluster
// the client talks to the "kubernetes" Service, the service proxy picks one API server per connection, and
// client-go keeps a single HTTP/2 connection for all requests. A machine that is powered off sends nothing, so
// that connection does not fail. The timeout cancels the request, but cancelling an HTTP/2 stream leaves the
// connection open, and every retry goes into it again until the HTTP/2 health check of client-go gives up after
// 45 seconds. A new connection lets the service proxy choose again. The kubelet does the same for its heartbeat.
func LeaseConfig(base *rest.Config, timeout time.Duration) *rest.Config {
	cfg := rest.CopyConfig(base)
	cfg.Timeout = timeout

	dial := (&net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}).DialContext
	if base.Dial != nil {
		dial = base.Dial
	}
	dialer := connrotation.NewDialer(dial)
	cfg.Dial = dialer.DialContext

	wrapped := cfg.WrapTransport
	cfg.WrapTransport = func(rt http.RoundTripper) http.RoundTripper {
		if wrapped != nil {
			rt = wrapped(rt)
		}
		return &closeOnError{next: rt, closeAll: dialer.CloseAll}
	}
	return cfg
}

// closeOnError closes all connections after a request that failed without a response. A response with an error
// status is a working connection and does not count.
type closeOnError struct {
	next     http.RoundTripper
	closeAll func()
}

func (c *closeOnError) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := c.next.RoundTrip(req)
	if err != nil {
		c.closeAll()
	}
	return resp, err
}

// WrappedRoundTripper lets client-go reach the transport underneath, for example to cancel a request.
func (c *closeOnError) WrappedRoundTripper() http.RoundTripper { return c.next }
