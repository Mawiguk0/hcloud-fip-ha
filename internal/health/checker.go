package health

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// hysteresis turns single check results into a stable state (FR-4).
//
// It starts unhealthy and undecided. It becomes healthy after healthyAfter passes in a row and unhealthy after
// unhealthyAfter failures in a row. It is decided as soon as one of the two has happened once.
type hysteresis struct {
	unhealthyAfter int
	healthyAfter   int

	healthy bool
	decided bool
	passes  int
	fails   int
}

// observe records one result and reports whether the healthy state changed.
func (h *hysteresis) observe(pass bool) (changed bool) {
	if pass {
		h.passes++
		h.fails = 0
		if h.passes >= h.healthyAfter {
			h.decided = true
			if !h.healthy {
				h.healthy = true
				return true
			}
		}
		return false
	}
	h.fails++
	h.passes = 0
	if h.fails >= h.unhealthyAfter {
		h.decided = true
		if h.healthy {
			h.healthy = false
			return true
		}
	}
	return false
}

// Config configures a Checker.
type Config struct {
	Checks []Check
	// Interval between two rounds of checks.
	Interval time.Duration
	// Timeout of a single check.
	Timeout time.Duration
	// UnhealthyAfter is the number of failed rounds in a row after which the node counts as unhealthy.
	UnhealthyAfter int
	// HealthyAfter is the number of passed rounds in a row after which the node counts as healthy.
	HealthyAfter int
	// OnChange is called when the state changes, with the error of the last round if the node became unhealthy.
	// It must not block.
	OnChange func(healthy bool, cause error)
	// OnResult is called for every single check result. May be nil.
	OnResult func(check string, err error)
}

// Checker runs the checks periodically and keeps the resulting state.
type Checker struct {
	cfg Config

	mu    sync.Mutex
	state hysteresis
}

// NewChecker validates the configuration and returns a Checker. Without checks the node is always healthy.
func NewChecker(cfg Config) (*Checker, error) {
	if cfg.UnhealthyAfter < 1 || cfg.HealthyAfter < 1 {
		return nil, errors.New("health thresholds must be at least 1")
	}
	if len(cfg.Checks) > 0 && (cfg.Interval <= 0 || cfg.Timeout <= 0) {
		return nil, errors.New("health check interval and timeout must be positive")
	}
	c := &Checker{cfg: cfg}
	c.state = hysteresis{unhealthyAfter: cfg.UnhealthyAfter, healthyAfter: cfg.HealthyAfter}
	if len(cfg.Checks) == 0 {
		c.state.healthy, c.state.decided = true, true
	}
	return c, nil
}

// Healthy reports whether the node currently counts as healthy.
func (c *Checker) Healthy() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state.healthy
}

// Decided reports whether enough checks have run to know the state. Until then the node counts as unhealthy.
func (c *Checker) Decided() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state.decided
}

// Run executes the checks until ctx is done.
func (c *Checker) Run(ctx context.Context) {
	if len(c.cfg.Checks) == 0 {
		if c.cfg.OnChange != nil {
			c.cfg.OnChange(true, nil)
		}
		<-ctx.Done()
		return
	}
	ticker := time.NewTicker(c.cfg.Interval)
	defer ticker.Stop()
	for {
		err := c.round(ctx)
		if ctx.Err() != nil {
			return
		}
		c.mu.Lock()
		changed := c.state.observe(err == nil)
		healthy := c.state.healthy
		c.mu.Unlock()
		if changed && c.cfg.OnChange != nil {
			c.cfg.OnChange(healthy, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// round runs all checks concurrently. It returns nil only if every check passed.
func (c *Checker) round(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	defer cancel()

	errs := make([]error, len(c.cfg.Checks))
	var wg sync.WaitGroup
	for i, check := range c.cfg.Checks {
		wg.Go(func() {
			err := check.Run(ctx)
			if c.cfg.OnResult != nil {
				c.cfg.OnResult(check.Name(), err)
			}
			if err != nil {
				errs[i] = fmt.Errorf("%s: %w", check.Name(), err)
			}
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}
