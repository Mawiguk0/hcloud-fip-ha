// Package hetznerfake is an in-memory hetzner.Client for unit tests.
package hetznerfake

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/Mawiguk0/hcloud-fip-ha/internal/hetzner"
)

// Fake is an in-memory hetzner.Client. The zero value is not usable, use New.
type Fake struct {
	mu      sync.Mutex
	ips     map[int64]hetzner.FloatingIP
	order   []int64
	servers map[string]int64
	// publicNet has an entry only for servers that lack a public address.
	publicNet map[int64]hetzner.PublicNet

	// listErr, assignErr and serverErr are returned by the respective calls while set.
	listErr   error
	assignErr error
	serverErr error
	// AssignDelay simulates the time Hetzner needs for an assignment.
	assignDelay time.Duration
	remaining   int
	hasLimit    bool

	listCalls   int
	assignCalls int
	history     []Assignment
}

// Assignment records one successful Assign call.
type Assignment struct {
	FloatingIPID int64
	ServerID     int64
}

var _ hetzner.Client = (*Fake)(nil)

// New returns an empty Fake.
func New() *Fake {
	return &Fake{ips: map[int64]hetzner.FloatingIP{}, servers: map[string]int64{}, publicNet: map[int64]hetzner.PublicNet{}}
}

// AddFloatingIP adds or replaces a Floating IP.
func (f *Fake) AddFloatingIP(ip hetzner.FloatingIP) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.ips[ip.ID]; !ok {
		f.order = append(f.order, ip.ID)
	}
	f.ips[ip.ID] = ip
}

// AddServer adds a server.
func (f *Fake) AddServer(name string, id int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.servers[name] = id
}

// SetPublicNet sets which public primary addresses a server has. Without it a server has both.
func (f *Fake) SetPublicNet(serverID int64, publicNet hetzner.PublicNet) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.publicNet[serverID] = publicNet
}

// SetServerErr makes ServerPublicNet fail with err until it is reset with nil.
func (f *Fake) SetServerErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.serverErr = err
}

// SetAssignment changes the assignment of a Floating IP directly, like a manual change in the Hetzner console.
func (f *Fake) SetAssignment(floatingIPID, serverID int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ip := f.ips[floatingIPID]
	ip.ServerID = serverID
	f.ips[floatingIPID] = ip
}

// SetListErr makes FloatingIPs fail with err until it is reset with nil.
func (f *Fake) SetListErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listErr = err
}

// SetAssignErr makes Assign fail with err until it is reset with nil.
func (f *Fake) SetAssignErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.assignErr = err
}

// SetAssignDelay makes Assign take d.
func (f *Fake) SetAssignDelay(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.assignDelay = d
}

// SetRateLimitRemaining sets the value reported by RateLimitRemaining.
func (f *Fake) SetRateLimitRemaining(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.remaining, f.hasLimit = n, true
}

// ServerOf returns the server a Floating IP is assigned to.
func (f *Fake) ServerOf(floatingIPID int64) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ips[floatingIPID].ServerID
}

// Calls returns how often FloatingIPs and Assign were called.
func (f *Fake) Calls() (list, assign int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.listCalls, f.assignCalls
}

// History returns all successful assignments in order.
func (f *Fake) History() []Assignment {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Assignment(nil), f.history...)
}

// FloatingIPs implements hetzner.Client.
func (f *Fake) FloatingIPs(ctx context.Context) ([]hetzner.FloatingIP, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listCalls++
	if f.listErr != nil {
		return nil, f.listErr
	}
	ips := make([]hetzner.FloatingIP, 0, len(f.order))
	for _, id := range f.order {
		ips = append(ips, f.ips[id])
	}
	return ips, nil
}

// Assign implements hetzner.Client.
func (f *Fake) Assign(ctx context.Context, floatingIPID, serverID int64) error {
	f.mu.Lock()
	f.assignCalls++
	err, delay := f.assignErr, f.assignDelay
	f.mu.Unlock()
	if err != nil {
		return err
	}
	if delay > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	ip, ok := f.ips[floatingIPID]
	if !ok {
		return fmt.Errorf("floating IP %d: %w", floatingIPID, errors.New("not found"))
	}
	ip.ServerID = serverID
	f.ips[floatingIPID] = ip
	f.history = append(f.history, Assignment{FloatingIPID: floatingIPID, ServerID: serverID})
	return nil
}

// ServerIDByName implements hetzner.Client.
func (f *Fake) ServerIDByName(_ context.Context, name string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id, ok := f.servers[name]
	if !ok {
		return 0, fmt.Errorf("look up server %q: %w", name, hetzner.ErrServerNotFound)
	}
	return id, nil
}

// ServerPublicNet implements hetzner.Client.
func (f *Fake) ServerPublicNet(_ context.Context, serverID int64) (hetzner.PublicNet, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.serverErr != nil {
		return hetzner.PublicNet{}, f.serverErr
	}
	if publicNet, ok := f.publicNet[serverID]; ok {
		return publicNet, nil
	}
	return hetzner.PublicNet{IPv4: true, IPv6: true}, nil
}

// RateLimitRemaining implements hetzner.Client.
func (f *Fake) RateLimitRemaining() (int, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.remaining, f.hasLimit
}
