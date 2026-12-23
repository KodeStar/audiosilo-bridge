// Package netguard fetches feeds and artwork through an address-checked dialer.
package netguard

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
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
	// patient is transport waiting patientHeader for an answer's headers
	// (Request.Patient), patientRetry how late its fetch starts another try.
	patient      *http.Transport
	patientRetry time.Duration
	resolver     Resolver
	allow        []netip.Prefix
	version      string
	stall        time.Duration
	wait         func(context.Context, time.Duration) error
	// minShare is the least of the time left each resolved address gets (New:
	// 2 s; CheckInternet's checker: none, an equal share of its two seconds).
	minShare time.Duration
}

func New(opts Options) *Client {
	if opts.Resolver == nil {
		opts.Resolver = net.DefaultResolver
	}
	if opts.Version == "" {
		opts.Version = "dev"
	}
	c := &Client{onInternetDial: opts.OnInternetDial, resolver: opts.Resolver, allow: append([]netip.Prefix(nil), opts.AllowNetworks...), version: opts.Version, stall: 30 * time.Second, wait: timeutil.SleepCtx, minShare: 2 * time.Second}
	c.connect = (&net.Dialer{Control: c.control}).DialContext
	c.transport = &http.Transport{Proxy: nil, DialContext: c.dial, TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: headerWait, DisableCompression: true, MaxIdleConns: 10, IdleConnTimeout: 30 * time.Second}
	c.patient, c.patientRetry = c.transport.Clone(), patientRetry
	c.patient.ResponseHeaderTimeout = patientHeader
	return c
}

func (c *Client) Close() {
	c.transport.CloseIdleConnections()
	c.patient.CloseIdleConnections()
}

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

// observe reports a dial's outcome to OnInternetDial, unless the dial's
// context ended first: net/http detaches a dial from its request, so a
// cancelled poll's dial runs on and reports; only Close (the Bridge stopping)
// cuts one short, which says nothing about the internet.
func (c *Client) observe(parent context.Context, connected bool) {
	if c.onInternetDial != nil && parent.Err() == nil {
		c.onInternetDial(connected)
	}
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
	if err != nil {
		c.observe(parent, false)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &Error{Code: "dns", Message: "The feed host could not be resolved."}
	}
	if len(ips) == 0 {
		c.observe(parent, false)
		return nil, &Error{Code: "dns", Message: "The feed host has no address."}
	}
	// Check the entire answer, then dial those exact addresses: no second DNS lookup.
	for _, ip := range ips {
		if !c.allowed(ip) {
			return nil, ErrBlocked
		}
	}
	// Only public addresses (the policy without LAN exceptions) say anything
	// about the internet.
	public := func(ip netip.Addr) bool { return allowedIP(ip, nil) }
	deadline, _ := ctx.Deadline()
	for i, ip := range ips {
		// Each address gets its share of the time left (at least minShare), as
		// net.Dialer does for a host name, so one that drops packets can't use
		// it all and leave a working one untried.
		left := time.Until(deadline)
		dctx, cancel := context.WithTimeout(ctx, min(left, max(left/time.Duration(len(ips)-i), c.minShare)))
		conn, e := c.connect(dctx, network, net.JoinHostPort(ip.String(), port))
		cancel()
		if e == nil {
			if public(ip) {
				c.observe(parent, true)
			}
			return conn, nil
		}
		err = e
	}
	if !slices.ContainsFunc(ips, func(ip netip.Addr) bool { return !public(ip) }) {
		c.observe(parent, false)
	}
	return nil, err
}

// CheckInternet reports whether a TCP connection to any of addresses
// (host:port, public addresses only) succeeds within two seconds. They are
// tried side by side. No HTTP request, credentials or feed details are sent.
func CheckInternet(ctx context.Context, addresses []string) bool {
	return newChecker().checkInternet(ctx, addresses)
}

// newChecker is CheckInternet's guarded dialer: public addresses only, no
// HTTP transport, and no 2 s floor per address, so within the check's two
// seconds a host's first address that drops packets (a broken IPv6 route)
// leaves its next one tried.
func newChecker() *Client {
	c := &Client{resolver: net.DefaultResolver}
	c.connect = (&net.Dialer{Control: c.control}).DialContext
	return c
}

func (c *Client) checkInternet(ctx context.Context, addresses []string) bool {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	ok := make(chan bool, len(addresses))
	for _, address := range addresses {
		go func() {
			conn, err := c.dial(ctx, "tcp", address)
			if err == nil {
				_ = conn.Close()
			}
			ok <- err == nil
		}()
	}
	for range addresses {
		if <-ok {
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
