package app

import (
	"context"
	"sync"
	"time"
)

// A public connection proves reachability. A failed one asks for an independent
// check on the next negotiated heartbeat. While offline, these checks continue
// even if the server has paused every feed poll.
type internetConnectivity struct {
	mu        sync.Mutex
	reachable *bool
	pending   bool
	lastCheck time.Time
	check     func(context.Context) bool
}

func (b *Bridge) internetDial(connected bool) {
	c := &b.internet
	c.mu.Lock()
	var changed bool
	if connected {
		changed = c.reachable == nil || !*c.reachable
		c.reachable = new(true)
		c.pending = false
	} else {
		changed = !c.pending && time.Since(c.lastCheck) >= HeartbeatEvery
		c.pending = true
	}
	c.mu.Unlock()
	if changed {
		b.mu.Lock()
		negotiated := b.acceptsInternet
		b.mu.Unlock()
		if negotiated {
			b.Kick()
		}
	}
}

// status is called by the serial heartbeat loop. A public connection made
// while the independent check was running takes precedence over its result.
func (c *internetConnectivity) status(ctx context.Context) *bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.pending || time.Since(c.lastCheck) < HeartbeatEvery {
		return c.reachable
	}
	before := c.reachable
	c.lastCheck = time.Now()
	c.mu.Unlock()
	reachable := c.check(ctx)
	c.mu.Lock()
	if c.pending && c.reachable == before && ctx.Err() == nil {
		c.reachable = &reachable
		c.pending = !reachable
	}
	return c.reachable
}
