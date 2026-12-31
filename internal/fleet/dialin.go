package fleet

// Agents that connect to the core, for servers the core cannot reach (NAT, a home line,
// a firewall that only lets connections out). Such an agent keeps a few connections open
// to the core's link port, and the core takes one of them where it would otherwise dial.
// Everything after that is the same for both kinds of agent: mutual TLS with pinned
// certificates, pairing, polling and the proxy. See internal/link/hello.go for the hello.

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"servergate/internal/link"
	"servergate/internal/store"
)

// LinkPort is stored as the port of a server whose agent connects by itself. Nothing
// dials it.
const LinkPort = 7443

// LinkAddress is the address stored for a server whose agent connects by itself: one that
// passes every check and never resolves. So such a server restores from a backup, and an
// older core that reads this state reports it as offline.
func LinkAddress(id string) string { return id + ".invalid" }

// Where says for the log how the core and a server's agent meet.
func Where(a store.Agent) string {
	if a.DialIn {
		return "connects to this core"
	}
	return fmt.Sprintf("%s:%d", a.Address, a.Port)
}

var (
	errLinkOff      = errors.New("this agent connects to the core, but this core does not let agents connect: set GATE_LINK_LISTEN in its .env and publish that port")
	errNotConnected = errors.New("the agent is not connected to this core: is it running, and can it reach this core's link port? Its log says what is wrong")
)

// linkBroken is a failure of one connection. Another waiting one may well work.
type linkBroken string

func (e linkBroken) Error() string { return string(e) }

type linkPeer struct {
	server string
	secret []byte
}

type links struct {
	// Times and limits; fields so that tests can shorten them.
	helloTime  time.Duration // for the whole hello
	startTime  time.Duration // for a waiting agent to answer when it is needed
	waitTime   time.Duration // for a connection to arrive when none is waiting
	pingEvery  time.Duration // between pings on a waiting connection
	h2Ping     time.Duration // silence on a used connection before a ping, and the wait for its answer
	arriveGap  time.Duration // between two calls of arrive for one server
	maxPending int           // connections still in the hello
	maxPerIP   int           // the same, from one address
	maxIdle    int           // waiting connections per server

	// arrive is called when an agent that had no connection gets one, but not again within
	// arriveGap: it starts a poll of every server, and an agent that connects and leaves in
	// a loop must not keep the core busy with that. The usual polls still find it.
	arrive func()

	refreshMu sync.Mutex // keeps refreshes in the order of the states they read

	mu      sync.Mutex
	on      bool
	peers   map[link.ID]linkPeer
	conns   map[*linkConn]struct{} // waiting and used
	idle    map[string][]*linkConn // waiting, by server ID, newest last
	from    map[string]string      // the IP each server last connected from
	polled  map[string]time.Time   // when each server last caused a call of arrive
	pending []pendingConn          // still in the hello, oldest first
	arrived chan struct{}          // closed and replaced when a connection starts waiting
	lastLog time.Time
	refused int // since lastLog, without a valid token
	crowded int // since lastLog, closed to make room
}

type pendingConn struct {
	net.Conn
	ip netip.Prefix
}

func newLinks() *links {
	return &links{helloTime: 5 * time.Second, startTime: 2 * time.Second, waitTime: 5 * time.Second,
		pingEvery: 15 * time.Second, h2Ping: 10 * time.Second, arriveGap: 15 * time.Second,
		maxPending: 128, maxPerIP: 16, maxIdle: 4, arrive: func() {},
		peers: map[link.ID]linkPeer{}, conns: map[*linkConn]struct{}{}, idle: map[string][]*linkConn{},
		from: map[string]string{}, polled: map[string]time.Time{}, arrived: make(chan struct{})}
}

// linkConn is a connection an agent made, from the end of its hello until it closes.
type linkConn struct {
	net.Conn
	l      *links
	id     link.ID
	server string

	mu      sync.Mutex // the bytes sent while waiting: a ping or the start, never both
	pinged  bool
	started bool
}

func (c *linkConn) Close() error {
	c.l.forget(c)
	return c.Conn.Close()
}

// ping reads the answer to the last ping and sends the next one. It reports whether the
// connection still works. The answer has had a whole round to arrive, so this never waits.
func (c *linkConn) ping() bool {
	if !c.mu.TryLock() {
		return true // being started right now
	}
	defer c.mu.Unlock()
	if c.started {
		return true
	}
	if c.pinged {
		var b [1]byte
		_ = c.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
		if _, err := c.Read(b[:]); err != nil || b[0] != link.LinkPing {
			return false
		}
	}
	_ = c.SetDeadline(time.Now().Add(time.Second))
	_, err := c.Write([]byte{link.LinkPing})
	_ = c.SetDeadline(time.Time{})
	c.pinged = true
	return err == nil
}

// start tells the agent that TLS follows, and waits until it says that it is ready. This
// finds a connection that died since its last ping before a request is sent into it.
func (c *linkConn) start(limit time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.started = true
	_ = c.SetDeadline(time.Now().Add(limit))
	if _, err := c.Write([]byte{link.LinkStart}); err != nil {
		return err
	}
	for range 2 { // the answer to a ping may come first
		var b [1]byte
		if _, err := c.Read(b[:]); err != nil {
			return err
		}
		if b[0] == link.LinkStart {
			return c.SetDeadline(time.Time{})
		}
	}
	return errors.New("the agent did not start the connection")
}

// ListenLink lets agents connect to addr until ctx ends.
func (m *Manager) ListenLink(ctx context.Context, addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("GATE_LINK_LISTEN: %w", err)
	}
	log.Printf("fleet: agents behind NAT can connect to %s", addr)
	go m.serveLink(ctx, ln)
	return nil
}

func (m *Manager) serveLink(ctx context.Context, ln net.Listener) {
	l := m.links
	l.mu.Lock()
	l.on = true
	l.mu.Unlock()
	m.refreshLinks()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer l.closeAll()
	context.AfterFunc(ctx, func() { ln.Close() })
	go l.sweep(ctx)
	for {
		c, err := ln.Accept()
		if ctx.Err() != nil {
			if err == nil {
				c.Close()
			}
			return
		}
		if err != nil { // out of file descriptors, or the visitor left at once
			log.Printf("fleet: link port: %v", err)
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
			continue
		}
		l.enter(c)
		go l.hello(c)
	}
}

// addrKey is the address limits count by: one IPv4 address, or an IPv6 /64, which a
// single machine usually has all of.
func addrKey(c net.Conn) netip.Prefix {
	ap, err := netip.ParseAddrPort(c.RemoteAddr().String())
	if err != nil {
		return netip.Prefix{}
	}
	a, bits := ap.Addr().Unmap().WithZone(""), 32
	if a.Is6() {
		bits = 64
	}
	p, _ := a.Prefix(bits)
	return p
}

// enter counts a new connection among those still in the hello. When all places are
// taken, those of its address or all there are, the oldest of them makes room: a real
// agent needs one round trip, so what has been there longest is most likely someone
// holding the place. Refusing the new one instead would let anyone behind the same NAT
// as an agent keep that agent out.
func (l *links) enter(c net.Conn) {
	ip := addrKey(c)
	l.mu.Lock()
	n, first := 0, 0
	for i, p := range l.pending {
		if p.ip == ip {
			if n == 0 {
				first = i
			}
			n++
		}
	}
	var oldest net.Conn
	if n >= l.maxPerIP || len(l.pending) >= l.maxPending {
		if n < l.maxPerIP {
			first = 0
		}
		oldest = l.pending[first].Conn
		l.pending = slices.Delete(l.pending, first, first+1)
	}
	l.pending = append(l.pending, pendingConn{c, ip})
	l.mu.Unlock()
	if oldest != nil {
		oldest.Close()
		l.report(oldest, true)
	}
}

// leave ends the counting of c. It reports false when c had to make room for another.
func (l *links) leave(c net.Conn) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := len(l.pending)
	l.pending = slices.DeleteFunc(l.pending, func(p pendingConn) bool { return p.Conn == c })
	return len(l.pending) < n
}

func (l *links) hello(c net.Conn) {
	_ = c.SetDeadline(time.Now().Add(l.helloTime))
	id, err := link.Greet(c, func(id link.ID) []byte {
		l.mu.Lock()
		defer l.mu.Unlock()
		return l.peers[id].secret
	})
	if !l.leave(c) {
		return // closed and counted by enter
	}
	if err != nil {
		c.Close()
		l.report(c, false)
		return
	}
	_ = c.SetDeadline(time.Time{})
	l.add(c, id)
}

// report counts a connection that did not get past the hello: closed to make room, or
// refused. It logs at most one line a minute, so a port scan cannot flood the log.
func (l *links) report(c net.Conn, room bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if room {
		l.crowded++
	} else {
		l.refused++
	}
	if time.Since(l.lastLog) < time.Minute {
		return
	}
	log.Printf("fleet: link port: refused %d connection(s) without a valid token, closed %d unfinished one(s) to make room for others (latest %s)",
		l.refused, l.crowded, c.RemoteAddr())
	l.lastLog, l.refused, l.crowded = time.Now(), 0, 0
}

// add puts a connection that passed the hello on the waiting list. The oldest makes room
// there too: after an agent restarts, those are the ones it no longer has.
func (l *links) add(c net.Conn, id link.ID) {
	l.mu.Lock()
	p, ok := l.peers[id]
	if !ok || !l.on { // removed, or given a new token, during the hello
		l.mu.Unlock()
		c.Close()
		return
	}
	first := true
	for o := range l.conns {
		first = first && o.server != p.server
	}
	lc := &linkConn{Conn: c, l: l, id: id, server: p.server}
	l.conns[lc] = struct{}{}
	list := append(l.idle[p.server], lc)
	var oldest *linkConn
	if len(list) > l.maxIdle {
		oldest = list[0]
		list = slices.Delete(list, 0, 1)
	}
	l.idle[p.server] = list
	if ap, err := netip.ParseAddrPort(c.RemoteAddr().String()); err == nil {
		l.from[p.server] = ap.Addr().Unmap().String()
	}
	if first = first && time.Since(l.polled[p.server]) >= l.arriveGap; first {
		l.polled[p.server] = time.Now()
	}
	close(l.arrived)
	l.arrived = make(chan struct{})
	l.mu.Unlock()
	if oldest != nil {
		oldest.Close()
	}
	if first {
		l.arrive()
	}
}

func (l *links) forget(c *linkConn) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.conns, c)
	list := slices.DeleteFunc(l.idle[c.server], func(o *linkConn) bool { return o == c })
	if len(list) == 0 {
		delete(l.idle, c.server)
		return
	}
	l.idle[c.server] = list
}

// dial returns a connection to a server's agent: the newest waiting one that answers, or
// the next one to arrive.
func (l *links) dial(ctx context.Context, server string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, l.waitTime)
	defer cancel()
	for ctx.Err() == nil {
		l.mu.Lock()
		if !l.on {
			l.mu.Unlock()
			return nil, errLinkOff
		}
		var c *linkConn
		if list := l.idle[server]; len(list) > 0 {
			c = list[len(list)-1]
			l.idle[server] = slices.Delete(list, len(list)-1, len(list))
		}
		arrived := l.arrived
		l.mu.Unlock()
		if c != nil {
			if err := c.start(l.startTime); err == nil {
				return c, nil
			}
			c.Close()
			continue
		}
		select {
		case <-ctx.Done():
		case <-arrived:
		}
	}
	return nil, errNotConnected
}

// sweep pings every waiting connection. That keeps it open in the NAT it came through
// and finds those whose agent is gone. One goroutine does it for all of them.
func (l *links) sweep(ctx context.Context) {
	t := time.NewTicker(l.pingEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		var all []*linkConn
		l.mu.Lock()
		for _, list := range l.idle {
			all = append(all, list...)
		}
		l.mu.Unlock()
		for _, c := range all {
			if !c.ping() {
				c.Close()
			}
		}
	}
}

func (l *links) closeAll() {
	l.mu.Lock()
	l.on = false
	var all []net.Conn
	for c := range l.conns {
		all = append(all, c)
	}
	for _, p := range l.pending {
		all = append(all, p.Conn)
	}
	l.mu.Unlock()
	for _, c := range all {
		c.Close()
	}
}

// refreshLinks reads which servers may connect, and with which secret, and cuts every
// connection of a server that was removed, got a new token or is reached the other way
// now. A connection a request is using is cut too.
func (m *Manager) refreshLinks() {
	l := m.links
	l.refreshMu.Lock()
	defer l.refreshMu.Unlock()
	l.mu.Lock()
	on := l.on
	l.mu.Unlock()
	if !on {
		return
	}
	peers := map[link.ID]linkPeer{}
	servers := map[string]bool{}
	for _, a := range m.st.Snapshot().Servers {
		if sec, err := base64.RawURLEncoding.DecodeString(a.Secret); a.DialIn && err == nil && len(sec) == 32 {
			peers[link.IDOf(sec)] = linkPeer{a.ID, sec}
			servers[a.ID] = true
		}
	}
	var cut []*linkConn
	l.mu.Lock()
	l.peers = peers
	for c := range l.conns {
		if peers[c.id].server != c.server {
			cut = append(cut, c)
		}
	}
	for id := range l.from {
		if !servers[id] {
			delete(l.from, id)
		}
	}
	for id := range l.polled {
		if !servers[id] {
			delete(l.polled, id)
		}
	}
	l.mu.Unlock()
	for _, c := range cut {
		c.Close()
	}
}

// LinkFrom is the IP a server's agent last connected from, empty when it has not yet.
func (m *Manager) LinkFrom(id string) string {
	m.links.mu.Lock()
	defer m.links.mu.Unlock()
	return m.links.from[id]
}

// viaLink makes tr use the connections the agent opened, when it is that kind of agent.
//
// HTTP/2 carries every request to the agent, streams included, over one of them; the
// others wait for when it breaks. The pings notice a dead one: without them a request
// sent into it would hang until the kernel gives up, which takes many minutes.
func (m *Manager) viaLink(tr *http.Transport, a store.Agent) *http.Transport {
	if a.DialIn {
		tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) { return m.links.dial(ctx, a.ID) }
		tr.HTTP2 = &http.HTTP2Config{SendPingTimeout: m.links.h2Ping, PingTimeout: m.links.h2Ping}
	}
	return tr
}

// retryLink reports whether a failed call to an agent should be tried once more, and
// makes the next try take another connection. Without it a connection that was cut
// between two polls would show the server as offline until the next one.
func (m *Manager) retryLink(a store.Agent, err error) bool {
	var broken linkBroken
	if !a.DialIn || !errors.As(err, &broken) {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if c := m.conns[a.ID]; c != nil {
		c.tr.CloseIdleConnections() // streams still running on it go on
		delete(m.conns, a.ID)
	}
	return true
}

// explainLink is explain for an agent that connects by itself.
func explainLink(err error) error {
	for _, known := range []error{errLinkOff, errNotConnected} {
		if errors.Is(err, known) {
			return known
		}
	}
	s := err.Error()
	switch {
	case strings.Contains(s, "pinned fingerprint"):
		return errors.New("the agent answered with a different certificate than the paired agent")
	case strings.Contains(s, "certificate"):
		return errors.New("the agent refused this core's certificate: set it up again with this server's current token")
	case strings.Contains(s, "timeout") || strings.Contains(s, "deadline exceeded"):
		return linkBroken("the agent is connected but did not answer in time")
	}
	return linkBroken("the connection to the agent broke: it connects again by itself")
}
