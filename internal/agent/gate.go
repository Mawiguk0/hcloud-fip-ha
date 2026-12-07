package agent

import (
	"context"
	"sync"
)

// gate holds the conditions under which the agent may compete for the lease, and lets goroutines wait for a
// change of the result.
type gate struct {
	releaseOnCordon bool

	mu        sync.Mutex
	healthy   bool
	nodeFound bool
	cordoned  bool
	// blocked is a reason that keeps the agent out of the election whatever the state of the node is, or "".
	blocked string
	changed chan struct{}
}

func newGate(releaseOnCordon bool) *gate {
	return &gate{releaseOnCordon: releaseOnCordon, changed: make(chan struct{})}
}

func (g *gate) eligibleLocked() bool {
	return g.healthy && g.nodeFound && g.blocked == "" && (!g.cordoned || !g.releaseOnCordon)
}

// update applies a change and wakes up the waiters if the eligibility changed.
func (g *gate) update(change func(g *gate)) (healthy, cordoned, eligible bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	before := g.eligibleLocked()
	change(g)
	after := g.eligibleLocked()
	if before != after {
		close(g.changed)
		g.changed = make(chan struct{})
	}
	return g.healthy, g.cordoned, after
}

func (g *gate) snapshot() (healthy, cordoned, eligible bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.healthy, g.cordoned, g.eligibleLocked()
}

// wait blocks until the eligibility equals want. It returns false if ctx is done first.
func (g *gate) wait(ctx context.Context, want bool) bool {
	for {
		g.mu.Lock()
		eligible, changed := g.eligibleLocked(), g.changed
		g.mu.Unlock()
		if eligible == want {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-changed:
		}
	}
}

// reason describes why the agent does not compete, for logs and events.
func (g *gate) reason() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	switch {
	case !g.nodeFound:
		return "the Node object is gone"
	case g.blocked != "":
		return g.blocked
	case g.cordoned && g.releaseOnCordon:
		return "the node is cordoned"
	case !g.healthy:
		return "the health checks fail"
	default:
		return ""
	}
}
