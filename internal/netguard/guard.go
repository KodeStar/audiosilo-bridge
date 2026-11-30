// Package netguard fetches feeds and artwork through an address-checked dialer.
package netguard

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"syscall"
	"time"

	"github.com/kodestar/audiosilo-bridge/internal/timeutil"
)

var ErrBlocked = errors.New("the feed address is not public or explicitly allowed")

var notPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001:db8::/32"), netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("64:ff9b:1::/48"), netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("::/96"), netip.MustParsePrefix("2002::/16"), netip.MustParsePrefix("fec0::/10"),
}
var nat64 = netip.MustParsePrefix("64:ff9b::/96")

type Resolver interface {
	LookupNetIP(context.Context, string, string) ([]netip.Addr, error)
}

type Options struct {
	AllowNetworks []netip.Prefix
	Resolver      Resolver
	Version       string
	// OnInternetDial observes public connections and DNS or connection failures.
	OnInternetDial func(connected bool)
}

type Client struct {
	onInternetDial func(bool)
	connect        func(context.Context, string, string) (net.Conn, error)
	transport      *http.Transport
	resolver       Resolver
	allow          []netip.Prefix
	version        string
	stall          time.Duration
	wait           func(context.Context, time.Duration) error
}

func New(opts Options) *Client {
	if opts.Resolver == nil {
		opts.Resolver = net.DefaultResolver
	}
	if opts.Version == "" {
		opts.Version = "dev"
	}
	c := &Client{onInternetDial: opts.OnInternetDial, resolver: opts.Resolver, allow: append([]netip.Prefix(nil), opts.AllowNetworks...), version: opts.Version, stall: 30 * time.Second, wait: timeutil.SleepCtx}
	c.connect = (&net.Dialer{Control: c.control}).DialContext
	c.transport = &http.Transport{Proxy: nil, DialContext: c.dial, TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: 15 * time.Second, DisableCompression: true, MaxIdleConns: 10, IdleConnTimeout: 30 * time.Second}
	return c
}

func (c *Client) Close() { c.transport.CloseIdleConnections() }

func (c *Client) allowed(ip netip.Addr) bool { return allowedIP(ip, c.allow) }

func allowedIP(ip netip.Addr, allow []netip.Prefix) bool {
	ip = ip.Unmap()
	for _, p := range allow {
		if p.Contains(ip) {
			return true
		}
	}
	if !ip.IsValid() || !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
		return false
	}
	for _, p := range notPublic {
		if p.Contains(ip) {
			return false
		}
	}
	if nat64.Contains(ip) {
		a := ip.As16()
		return allowedIP(netip.AddrFrom4([4]byte{a[12], a[13], a[14], a[15]}), allow)
	}
	return true
}

// control runs after resolution, immediately before the socket connects.
func (c *Client) control(_, address string, _ syscall.RawConn) error {
	a, err := netip.ParseAddrPort(address)
	if err != nil || !c.allowed(a.Addr()) {
		return ErrBlocked
	}
	return nil
}

func (c *Client) dial(ctx context.Context, network, address string) (net.Conn, error) {
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, ErrBlocked
	}
	ips, err := c.resolver.LookupNetIP(ctx, "ip", host)
	if err != nil || len(ips) == 0 {
		if c.onInternetDial != nil && parent.Err() == nil {
			c.onInternetDial(false)
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err == nil {
			return nil, &Error{Code: "dns", Message: "The feed host has no address."}
		}
		return nil, &Error{Code: "dns", Message: "The feed host could not be resolved."}
	}
	// Check the entire answer, then dial those exact addresses: no second DNS lookup.
	for _, ip := range ips {
		if !c.allowed(ip) {
			return nil, ErrBlocked
		}
	}
	deadline, _ := ctx.Deadline()
	publicOnly := true
	for i, ip := range ips {
		// Each address gets its share of the time left (at least 2 s), as
		// net.Dialer does for a host name, so one that drops packets can't use
		// it all and leave a working one untried.
		left := time.Until(deadline)
		dctx, cancel := context.WithTimeout(ctx, min(left, max(left/time.Duration(len(ips)-i), 2*time.Second)))
		conn, e := c.connect(dctx, network, net.JoinHostPort(ip.String(), port))
		cancel()
		public := allowedIP(ip, nil) // the public-only policy, without LAN exceptions
		publicOnly = publicOnly && public
		if e == nil {
			if public && c.onInternetDial != nil {
				c.onInternetDial(true)
			}
			return conn, nil
		}
		err = e
	}
	if publicOnly && c.onInternetDial != nil && parent.Err() == nil {
		c.onInternetDial(false)
	}
	return nil, err
}

// CheckInternet tries two independent public services the Bridge uses. A TCP
// connection suffices. No HTTP request, credentials or feed details are sent.
func CheckInternet(ctx context.Context) bool {
	c := New(Options{})
	defer c.Close()
	for _, address := range []string{"meta.audiosilo.app:443", "archive.org:443"} {
		probe, cancel := context.WithTimeout(ctx, 2*time.Second)
		conn, err := c.dial(probe, "tcp", address)
		cancel()
		if err == nil {
			_ = conn.Close()
			return true
		}
	}
	return false
}

// allowedBy reports whether allow (nil: every URL) admits raw, a request's
// first URL.
func allowedBy(allow func(*url.URL) bool, raw string) bool {
	if allow == nil {
		return true
	}
	u, err := url.Parse(raw)
	return err == nil && allow(u)
}

// allows reports whether allow (nil: every URL) admits u, a redirect's URL.
func allows(allow func(*url.URL) bool, u *url.URL) bool {
	return allow == nil || allow(u)
}

// blockedHost is a request's failure when its Allow refused a URL, the first
// or a redirect's.
func blockedHost() *Error {
	return &Error{Code: "blocked_host", Message: "The address is not on the hosts this request may reach."}
}

func validURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Hostname() != "" && (u.Scheme == "http" || u.Scheme == "https")
}
