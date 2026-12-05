// Package health runs the local health checks of a node and applies a hysteresis to the results.
package health

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

// Check is a single health check.
type Check interface {
	// Name identifies the check in logs and metrics.
	Name() string
	// Run returns nil if the check passes. It has to respect the deadline of ctx.
	Run(ctx context.Context) error
}

// HTTPOptions apply to all HTTP checks.
type HTTPOptions struct {
	// ExpectedStatus lists the status codes that count as a pass. Empty means any 2xx.
	ExpectedStatus []int
}

// ParseCheck turns a check specification into a Check.
//
// Supported forms:
//
//	http://[host]:port/path            HTTP GET
//	https://[host]:port/path           HTTPS GET, certificate verified
//	https+insecure://[host]:port/path  HTTPS GET, certificate not verified
//	tcp://[host]:port                  TCP connect
//
// An empty host stands for hostIP, the address of the node the agent runs on.
func ParseCheck(spec, hostIP string, httpOpts HTTPOptions) (Check, error) {
	u, err := url.Parse(spec)
	if err != nil {
		return nil, fmt.Errorf("health check %q: %w", spec, err)
	}
	host, port := u.Hostname(), u.Port()
	if host == "" {
		if hostIP == "" {
			return nil, fmt.Errorf("health check %q has no host and the host IP is not known", spec)
		}
		host = hostIP
	}

	switch u.Scheme {
	case "tcp":
		if port == "" {
			return nil, fmt.Errorf("health check %q: a port is required", spec)
		}
		if u.Path != "" || u.RawQuery != "" {
			return nil, fmt.Errorf("health check %q: a TCP check takes no path", spec)
		}
		return &tcpCheck{name: spec, address: net.JoinHostPort(host, port)}, nil
	case "http", "https", "https+insecure":
		target := *u
		target.Scheme = strings.TrimSuffix(u.Scheme, "+insecure")
		target.Host = host
		if port != "" {
			target.Host = net.JoinHostPort(host, port)
		} else if strings.Contains(host, ":") {
			target.Host = "[" + host + "]"
		}
		transport := &http.Transport{
			// A new connection per check: the check is supposed to notice a listener that is gone.
			DisableKeepAlives: true,
			Proxy:             nil,
		}
		if u.Scheme == "https+insecure" {
			// Requested explicitly by the scheme, for readiness endpoints with a certificate that does not
			// cover the node address.
			transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // opt-in, see above
		}
		return &httpCheck{
			name:     spec,
			url:      target.String(),
			expected: httpOpts.ExpectedStatus,
			client: &http.Client{
				Transport: transport,
				CheckRedirect: func(*http.Request, []*http.Request) error {
					return http.ErrUseLastResponse
				},
			},
		}, nil
	default:
		return nil, fmt.Errorf("health check %q: unsupported scheme %q (use http, https, https+insecure or tcp)", spec, u.Scheme)
	}
}

type tcpCheck struct {
	name    string
	address string
}

func (c *tcpCheck) Name() string { return c.name }

func (c *tcpCheck) Run(ctx context.Context) error {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", c.address)
	if err != nil {
		return err
	}
	return conn.Close()
}

type httpCheck struct {
	name     string
	url      string
	expected []int
	client   *http.Client
}

func (c *httpCheck) Name() string { return c.name }

func (c *httpCheck) Run(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "hcloud-fip-ha")
	resp, err := c.client.Do(req)
	if err != nil {
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			return urlErr.Err
		}
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))

	if len(c.expected) == 0 {
		if resp.StatusCode < 200 || resp.StatusCode > 299 {
			return fmt.Errorf("unexpected status %d, want 2xx", resp.StatusCode)
		}
		return nil
	}
	if !slices.Contains(c.expected, resp.StatusCode) {
		return fmt.Errorf("unexpected status %d, want one of %v", resp.StatusCode, c.expected)
	}
	return nil
}
