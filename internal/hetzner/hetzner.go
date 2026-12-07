// Package hetzner wraps the part of the Hetzner Cloud API that hcloud-fip-ha needs behind a small interface, so
// the rest of the program can be tested with a fake.
package hetzner

import (
	"context"
	"slices"
	"strconv"
	"strings"
)

// Unassigned is the server ID of a Floating IP that is not assigned to any server.
const Unassigned int64 = 0

// FloatingIP is the subset of a Hetzner Floating IP that matters here.
type FloatingIP struct {
	ID   int64
	Name string
	IP   string
	// ServerID is the server the IP is assigned to, or Unassigned.
	ServerID int64
}

// IsIPv6 reports whether the Floating IP is an IPv6 network. Anything else is an IPv4 address.
func (ip FloatingIP) IsIPv6() bool { return strings.Contains(ip.IP, ":") }

// PublicNet says which public primary addresses a server has.
type PublicNet struct {
	IPv4 bool
	IPv6 bool
}

// Client is what the agent needs from the Hetzner Cloud API.
type Client interface {
	// FloatingIPs returns the Floating IPs of the group, as selected by the configuration.
	FloatingIPs(ctx context.Context) ([]FloatingIP, error)
	// Assign assigns a Floating IP to a server and waits until Hetzner reports the action as finished.
	Assign(ctx context.Context, floatingIPID, serverID int64) error
	// ServerIDByName returns the ID of the server with the given name.
	ServerIDByName(ctx context.Context, name string) (int64, error)
	// ServerPublicNet returns which public primary addresses the server with the given ID has.
	ServerPublicNet(ctx context.Context, serverID int64) (PublicNet, error)
	// RateLimitRemaining returns the number of requests left in the current rate limit window, as reported by
	// the most recent response. ok is false as long as no response has been seen.
	RateLimitRemaining() (remaining int, ok bool)
}

// Selection describes which Floating IPs form the group. Exactly one of the fields is set.
type Selection struct {
	// LabelSelector is a Hetzner label selector, e.g. "role=ingress".
	LabelSelector string
	// Names lists Floating IPs by name or numeric ID.
	Names []string
}

// Matches reports whether a Floating IP is selected by name or ID. It is always true for a label selector,
// because that one is evaluated by the API.
func (s Selection) Matches(ip FloatingIP) bool {
	if len(s.Names) == 0 {
		return true
	}
	return slices.Contains(s.Names, ip.Name) || slices.Contains(s.Names, strconv.FormatInt(ip.ID, 10))
}

// Missing returns the configured names or IDs that have no counterpart in found.
func (s Selection) Missing(found []FloatingIP) []string {
	var missing []string
	for _, name := range s.Names {
		ok := slices.ContainsFunc(found, func(ip FloatingIP) bool {
			return ip.Name == name || strconv.FormatInt(ip.ID, 10) == name
		})
		if !ok {
			missing = append(missing, name)
		}
	}
	return missing
}

// Observer receives information about every API request, for metrics.
type Observer interface {
	// APIRequest is called once per HTTP request with the status code, or "error" if there was no response.
	APIRequest(code string)
	// RateLimitRemaining is called with the value of the RateLimit-Remaining response header.
	RateLimitRemaining(remaining int)
}
