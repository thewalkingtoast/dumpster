package app

import (
	"net"
	"net/netip"
	"sync"
)

// connGate caps how many long-lived connections one caller may hold.
//
// Long-lived connections are the expensive kind: each costs a goroutine and a
// record that lives as long as the connection does. A rate limiter cannot bound
// them — a caller that opens slowly still accumulates — so they need a
// concurrent count as well as a rate.
type connGate struct {
	mu    sync.Mutex
	per   map[string]int
	limit int // 0 disables the cap
}

func newConnGate(limit int) *connGate {
	return &connGate{per: make(map[string]int), limit: limit}
}

// acquire reserves a slot for key, reporting whether one was free.
func (g *connGate) acquire(key string) bool {
	if g == nil || g.limit <= 0 {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.per[key] >= g.limit {
		return false
	}
	g.per[key]++
	return true
}

// release hands the slot back. It is safe to call for a key that never acquired
// one, so callers can defer it unconditionally.
func (g *connGate) release(key string) {
	if g == nil || g.limit <= 0 {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if n := g.per[key]; n <= 1 {
		delete(g.per, key)
		return
	}
	g.per[key]--
}

// held reports the caller's current connections. Used by tests and diagnostics.
func (g *connGate) held(key string) int {
	if g == nil {
		return 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.per[key]
}

// admitConn gates a long-lived connection for the caller, returning the release
// function to defer. A caller over the cap is refused before any record exists.
func (a *App) admitConn(ip string) (func(), bool) {
	key := limitKey(ip)
	if !a.conns.acquire(key) {
		return func() {}, false
	}
	return func() { a.conns.release(key) }, true
}

// admitIngest rate-limits one ingested item — a request, a frame, a datagram.
// UDP has no way to refuse, so its caller drops instead.
func (a *App) admitIngest(ip string) bool {
	return a.ingest.Allow(limitKey(ip))
}

// limitKey folds an IPv6 address to its /64, so a caller cannot rotate through
// 2^64 addresses in one allocation to reset their allowance. IPv4 is unchanged.
func limitKey(ip string) string {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	addr = addr.Unmap()
	if addr.Is6() {
		return netip.PrefixFrom(addr, 64).Masked().Addr().String()
	}
	return addr.String()
}

// gatedListener applies the per-address connection cap to a stream listener.
// gRPC gets its own listener, so without this wrapper a caller could hold
// unlimited idle HTTP/2 connections while /ws and /sse were capped.
type gatedListener struct {
	net.Listener
	app *App
}

func (l gatedListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		release, ok := l.app.admitConn(ipFromAddr(c.RemoteAddr()))
		if !ok {
			_ = c.Close()
			continue
		}
		return &gatedConn{Conn: c, release: release}, nil
	}
}

type gatedConn struct {
	net.Conn
	once    sync.Once
	release func()
}

func (c *gatedConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.release)
	return err
}

// ipFromAddr is the address of a raw connection, without the port.
func ipFromAddr(addr net.Addr) string {
	if addr == nil {
		return ""
	}
	if host, _, err := net.SplitHostPort(addr.String()); err == nil {
		return host
	}
	return addr.String()
}
