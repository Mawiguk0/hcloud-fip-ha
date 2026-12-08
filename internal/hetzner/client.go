package hetzner

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/hetznercloud/hcloud-go/v2/hcloud"
)

// Options configure the real client.
type Options struct {
	// TokenFile is read on every request, so a rotated token is picked up without a restart.
	TokenFile string
	// Token is used if TokenFile is empty.
	Token string
	// Endpoint overrides the API endpoint. Used by tests.
	Endpoint  string
	Selection Selection
	// Version is reported in the User-Agent.
	Version string
	// RequestTimeout bounds a single HTTP request.
	RequestTimeout time.Duration
	// Observer may be nil.
	Observer Observer
}

// HCloud implements Client with the Hetzner Cloud API.
type HCloud struct {
	client    *hcloud.Client
	selection Selection
	transport *transport
}

var _ Client = (*HCloud)(nil)

// New returns a client for the Hetzner Cloud API. It does not make a request.
func New(opts Options) (*HCloud, error) {
	if opts.TokenFile == "" && opts.Token == "" {
		return nil, errors.New("no Hetzner Cloud token configured")
	}
	if opts.RequestTimeout <= 0 {
		opts.RequestTimeout = 10 * time.Second
	}
	t := &transport{
		base:      newBaseTransport(),
		tokenFile: opts.TokenFile,
		token:     strings.TrimSpace(opts.Token),
		observer:  opts.Observer,
	}
	t.remaining.Store(-1)
	if _, err := t.currentToken(); err != nil {
		return nil, err
	}

	clientOpts := []hcloud.ClientOption{
		hcloud.WithApplication("hcloud-fip-ha", opts.Version),
		hcloud.WithHTTPClient(&http.Client{Transport: t, Timeout: opts.RequestTimeout}),
		// Retries are done by the caller, which knows whether a request is urgent (failover) or not (reconcile).
		hcloud.WithRetryOpts(hcloud.RetryOpts{MaxRetries: 0}),
		// An assignment takes Hetzner several seconds, so polling faster only costs requests.
		hcloud.WithPollOpts(hcloud.PollOpts{BackoffFunc: hcloud.ConstantBackoff(500 * time.Millisecond)}),
	}
	if opts.Endpoint != "" {
		clientOpts = append(clientOpts, hcloud.WithEndpoint(opts.Endpoint))
	}
	return &HCloud{client: hcloud.NewClient(clientOpts...), selection: opts.Selection, transport: t}, nil
}

// connectTimeout bounds the name lookup plus the TCP connect, and the TLS handshake, of a new connection. It is
// much shorter than the request timeout on purpose: a new leader usually has no connection to the API yet, and a
// lookup that hangs on a DNS server that died with the old holder must not use up the whole first request.
const connectTimeout = 3 * time.Second

func newBaseTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DialContext = (&net.Dialer{Timeout: connectTimeout, KeepAlive: 30 * time.Second}).DialContext
	t.TLSHandshakeTimeout = connectTimeout
	return t
}

// FloatingIPs implements Client. It costs one request per 50 Floating IPs.
func (h *HCloud) FloatingIPs(ctx context.Context) ([]FloatingIP, error) {
	listOpts := hcloud.FloatingIPListOpts{ListOpts: hcloud.ListOpts{LabelSelector: h.selection.LabelSelector}}
	all, err := h.client.FloatingIP.AllWithOpts(ctx, listOpts)
	if err != nil {
		return nil, fmt.Errorf("list floating IPs: %w", err)
	}
	ips := make([]FloatingIP, 0, len(all))
	for _, f := range all {
		ip := FloatingIP{ID: f.ID, Name: f.Name, IP: address(f)}
		if f.Server != nil {
			ip.ServerID = f.Server.ID
		}
		if h.selection.Matches(ip) {
			ips = append(ips, ip)
		}
	}
	return ips, nil
}

// address returns the address of a Floating IP for logs and events: the address for IPv4, the network for IPv6
// (Hetzner assigns a /64).
func address(f *hcloud.FloatingIP) string {
	switch {
	case f.Network != nil:
		return f.Network.String()
	case f.IP != nil:
		return f.IP.String()
	default:
		return ""
	}
}

// Assign implements Client.
func (h *HCloud) Assign(ctx context.Context, floatingIPID, serverID int64) error {
	action, _, err := h.client.FloatingIP.Assign(ctx, &hcloud.FloatingIP{ID: floatingIPID}, &hcloud.Server{ID: serverID})
	if err != nil {
		return fmt.Errorf("assign floating IP %d to server %d: %w", floatingIPID, serverID, err)
	}
	if err := h.client.Action.WaitFor(ctx, action); err != nil {
		return fmt.Errorf("assign floating IP %d to server %d: %w", floatingIPID, serverID, err)
	}
	return nil
}

// ServerIDByName implements Client.
func (h *HCloud) ServerIDByName(ctx context.Context, name string) (int64, error) {
	server, _, err := h.client.Server.GetByName(ctx, name)
	if err != nil {
		return 0, fmt.Errorf("look up server %q: %w", name, err)
	}
	if server == nil {
		return 0, fmt.Errorf("look up server %q: %w", name, ErrServerNotFound)
	}
	return server.ID, nil
}

// ServerPublicNet implements Client. It costs one request.
func (h *HCloud) ServerPublicNet(ctx context.Context, serverID int64) (PublicNet, error) {
	server, _, err := h.client.Server.GetByID(ctx, serverID)
	if err != nil {
		return PublicNet{}, fmt.Errorf("look up server %d: %w", serverID, err)
	}
	if server == nil {
		return PublicNet{}, fmt.Errorf("look up server %d: %w", serverID, ErrServerNotFound)
	}
	return PublicNet{
		IPv4: !server.PublicNet.IPv4.IsUnspecified(),
		IPv6: !server.PublicNet.IPv6.IsUnspecified(),
	}, nil
}

// ErrServerNotFound is returned if no server has the given name or ID.
var ErrServerNotFound = errors.New("server not found")

// RateLimitRemaining implements Client.
func (h *HCloud) RateLimitRemaining() (int, bool) {
	r := h.transport.remaining.Load()
	return int(r), r >= 0
}

// transport adds the token to every request and reports status codes and the rate limit.
//
// The token is set here and not in the hcloud client, so it can be re-read from the file for every request.
// Nothing in this type logs or returns the token.
type transport struct {
	base      http.RoundTripper
	tokenFile string
	token     string
	observer  Observer
	remaining atomic.Int64
}

func (t *transport) currentToken() (string, error) {
	if t.tokenFile == "" {
		return t.token, nil
	}
	raw, err := os.ReadFile(t.tokenFile)
	if err != nil {
		return "", fmt.Errorf("read token file: %w", err)
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		return "", fmt.Errorf("token file %s is empty", t.tokenFile)
	}
	if strings.ContainsAny(token, "\r\n\t ") {
		return "", fmt.Errorf("token file %s must contain exactly one token", t.tokenFile)
	}
	return token, nil
}

func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	token, err := t.currentToken()
	if err != nil {
		t.observe("error")
		return nil, err
	}
	req = req.Clone(req.Context())
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := t.base.RoundTrip(req)
	if err != nil {
		t.observe("error")
		return nil, err
	}
	t.observe(strconv.Itoa(resp.StatusCode))
	// Hetzner counts the action endpoints (assign, polling an action) against a limit of their own, twice the
	// general one. The value kept here is the general one: it is what the reconcile uses, and mixing the two
	// would make the number jump after every assignment.
	if v := resp.Header.Get("RateLimit-Remaining"); v != "" && !strings.Contains(req.URL.Path, "/actions") {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			t.remaining.Store(int64(n))
			if t.observer != nil {
				t.observer.RateLimitRemaining(n)
			}
		}
	}
	return resp, nil
}

func (t *transport) observe(code string) {
	if t.observer != nil {
		t.observer.APIRequest(code)
	}
}
