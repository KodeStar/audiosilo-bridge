package app

import (
	"context"
	"net"
	"net/url"
	"sync"
	"time"

	"github.com/kodestar/audiosilo-bridge/internal/netguard"
)

// A public connection proves reachability. A failed one asks for an independent
// check on the next negotiated heartbeat. While offline, these checks continue
// even if the server has paused every feed poll.
type internetConnectivity struct {
	mu        sync.Mutex
	reachable *bool
	pending   bool
	lastCheck time.Time
	// failKick is when a failed dial last asked for a beat: at most one per
	// heartbeat interval, since a success clears pending before the kicked beat
	// can check (and move lastCheck), which would let every later failure kick.
	failKick time.Time
	// successes counts public connections, so a check that ran unlocked can
	// tell that one landed meanwhile.
	successes uint64
	check     func(context.Context) bool
}

// internetCheckAddresses are the metadata API the Bridge is configured with
// and archive.org, which its LibriVox downloads use: services of the Bridge's
// own features, never an unrelated third party. A Bridge that never fetched
// from LibriVox still connects to archive.org here, and only after a failed
// public dial. (A metadata host on the LAN is refused by the check's
// public-only policy, which leaves archive.org.)
func internetCheckAddresses(metadataURL string) []string {
	var addresses []string
	if u, err := url.Parse(metadataURL); err == nil && u.Hostname() != "" {
		port := u.Port()
		if port == "" {
			port = "443"
			if u.Scheme == "http" {
				port = "80"
			}
		}
		addresses = append(addresses, net.JoinHostPort(u.Hostname(), port))
	}
	return append(addresses, "archive.org:443")
}

func internetCheck(metadataURL string) func(context.Context) bool {
	addresses := internetCheckAddresses(metadataURL)
	return func(ctx context.Context) bool { return netguard.CheckInternet(ctx, addresses) }
}

// due reports whether a check should run now: evidence of a failure is
// waiting and the last check is at least a heartbeat old. Called under mu.
func (c *internetConnectivity) due() bool {
	return c.pending && time.Since(c.lastCheck) >= HeartbeatEvery
}

func (b *Bridge) internetDial(connected bool) {
	c := &b.internet
	c.mu.Lock()
	var kick bool
	if connected {
		kick = c.reachable == nil || !*c.reachable
		if kick {
			c.reachable = new(true)
		}
		c.pending = false
		c.successes++
	} else {
		kick = !c.pending && time.Since(c.lastCheck) >= HeartbeatEvery && time.Since(c.failKick) >= HeartbeatEvery
		if kick {
			c.failKick = time.Now()
		}
		c.pending = true
	}
	c.mu.Unlock()
	if kick {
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
	if !c.due() {
		defer c.mu.Unlock()
		return c.reachable
	}
	successes := c.successes
	c.lastCheck = time.Now()
	c.mu.Unlock()
	// Unlocked while it runs (up to two seconds): dials report meanwhile. The
	// lock is taken again only after it returns, so a panic in it never
	// unlocks a mutex that isn't held.
	reachable := c.check(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pending && c.successes == successes && ctx.Err() == nil {
		c.reachable = &reachable
		c.pending = !reachable
	}
	return c.reachable
}
