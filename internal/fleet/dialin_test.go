package fleet

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"servergate/internal/agent"
	"servergate/internal/link"
	"servergate/internal/node"
	"servergate/internal/store"
)

// relayPort stands for the network between agent and core. A test can cut every
// connection through it, or freeze them: open on both ends, but nothing arrives.
type relayPort struct {
	ln net.Listener
	to string

	mu    sync.Mutex
	pairs []*relayPair
}

type relayPair struct {
	a, b   net.Conn
	frozen chan struct{}
}

func newRelayPort(t *testing.T, to string) *relayPort {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r := &relayPort{ln: ln, to: to}
	t.Cleanup(func() { ln.Close(); r.cut() })
	go func() {
		for {
			a, err := ln.Accept()
			if err != nil {
				return
			}
			b, err := net.Dial("tcp", to)
			if err != nil {
				a.Close()
				continue
			}
			p := &relayPair{a, b, make(chan struct{})}
			r.mu.Lock()
			r.pairs = append(r.pairs, p)
			r.mu.Unlock()
			go p.copy(a, b)
			go p.copy(b, a)
		}
	}()
	return r
}

func (p *relayPair) copy(dst, src net.Conn) {
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		select {
		case <-p.frozen:
			return // the other end never hears about it
		default:
		}
		if n > 0 {
			_, _ = dst.Write(buf[:n])
		}
		if err != nil {
			dst.Close()
			src.Close()
			return
		}
	}
}

func (r *relayPort) take() []*relayPair {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.pairs
	r.pairs = nil
	return p
}

func (r *relayPort) cut() {
	for _, p := range r.take() {
		p.a.Close()
		p.b.Close()
	}
}

// freeze freezes the connections that which picks by the address the core sees.
func (r *relayPort) freeze(which func(from string) bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pairs = slices.DeleteFunc(r.pairs, func(p *relayPair) bool {
		ok := which(p.b.LocalAddr().String())
		if ok {
			close(p.frozen)
		}
		return ok
	})
}

type linkRig struct {
	t     *testing.T
	dir   string
	core  *Manager
	cst   *store.Store
	addr  string // the core's link port
	relay *relayPort
	stop  func() // stops the core's link port
}

func newLinkRig(t *testing.T, tune func(*links)) *linkRig {
	t.Helper()
	dir := t.TempDir()
	cst, err := store.Open(filepath.Join(dir, "core.json"))
	if err != nil {
		t.Fatal(err)
	}
	r := &linkRig{t: t, dir: dir, cst: cst}
	r.start("127.0.0.1:0", tune)
	r.relay = newRelayPort(t, r.addr)
	return r
}

func (r *linkRig) start(addr string, tune func(*links)) {
	r.t.Helper()
	core, err := New(r.cst, "test")
	if err != nil {
		r.t.Fatal(err)
	}
	if tune != nil {
		tune(core.links)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		r.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { core.serveLink(ctx, ln); close(done) }()
	r.core, r.addr = core, ln.Addr().String()
	r.stop = func() { cancel(); <-done }
	r.t.Cleanup(r.stop)
	r.waitFor("the link port", func() bool { core.links.mu.Lock(); defer core.links.mu.Unlock(); return core.links.on })
}

func (r *linkRig) waitFor(what string, ok func() bool) {
	r.t.Helper()
	for range 1500 {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	r.t.Fatalf("timed out waiting for %s", what)
}

func (r *linkRig) addServer(id string) store.Agent {
	r.t.Helper()
	a := store.Agent{ID: id, Name: id, Address: LinkAddress(id), Port: LinkPort, Secret: NewSecret(), DialIn: true}
	if err := r.cst.Update(func(s *store.State) error { s.Servers = append(s.Servers, a); return nil }); err != nil {
		r.t.Fatal(err)
	}
	r.core.refreshLinks()
	return a
}

func (r *linkRig) idle(id string) int {
	r.core.links.mu.Lock()
	defer r.core.links.mu.Unlock()
	return len(r.core.links.idle[id])
}

// runAgent starts an agent that connects through the relay. It answers as host.
func (r *linkRig) runAgent(a store.Agent, host string) (stop func()) {
	r.t.Helper()
	tok, err := link.ParseToken(r.core.Token(a))
	if err != nil {
		r.t.Fatal(err)
	}
	ast, err := store.Open(filepath.Join(r.dir, "agent-"+a.ID+".json"))
	if err != nil {
		r.t.Fatal(err)
	}
	api := http.NewServeMux()
	api.HandleFunc("GET /overview", func(w http.ResponseWriter, q *http.Request) {
		io.WriteString(w, `{"host":{"hostname":"`+host+`"},"gate":{"version":"test"},"user":"`+q.Header.Get(node.UserHeader)+`"}`)
	})
	api.HandleFunc("PUT /alerts/settings", func(w http.ResponseWriter, q *http.Request) { io.WriteString(w, `{}`) })
	api.HandleFunc("GET /big", func(w http.ResponseWriter, q *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		chunk := bytes.Repeat([]byte("0123456789abcdef"), 4096)
		for range 512 { // 32 MB
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	})
	api.HandleFunc("GET /follow", func(w http.ResponseWriter, q *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		io.WriteString(w, "first\n")
		_ = http.NewResponseController(w).Flush()
		<-q.Context().Done()
	})
	api.HandleFunc("POST /upload", func(w http.ResponseWriter, q *http.Request) {
		n, _ := io.Copy(io.Discard, q.Body)
		_ = json.NewEncoder(w).Encode(map[string]int64{"n": n})
	})
	as := &agent.Server{Token: tok, Node: api, Version: "test", Hostname: func() string { return host }}
	if err := as.LoadCert(ast); err != nil {
		r.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := as.ConnectAndServe(ctx, r.relay.ln.Addr().String()); err != nil {
			r.t.Error(err)
		}
	}()
	stop = func() { cancel(); <-done }
	r.t.Cleanup(stop)
	return stop
}

func (r *linkRig) online(a store.Agent) Status {
	r.t.Helper()
	r.core.check(context.Background(), *ptr(r.cst.Snapshot()).Server(a.ID))
	return r.core.Status(a.ID)
}

func ptr[T any](v T) *T { return &v }

// panel serves requests through the core's proxy, over a real connection so that streams
// can be read while they run.
func (r *linkRig) panel(a store.Agent) *httptest.Server {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) { r.core.Proxy(w, q, a.ID, "alice") }))
	r.t.Cleanup(s.Close)
	return s
}

func TestLinkPairAndProxy(t *testing.T) {
	r := newLinkRig(t, nil)
	a, b := r.addServer("srv1"), r.addServer("srv2")
	r.runAgent(a, "host-one")
	r.runAgent(b, "host-two")
	r.waitFor("waiting connections", func() bool { return r.idle("srv1") >= 3 && r.idle("srv2") >= 3 })
	for _, c := range []struct {
		a    store.Agent
		host string
	}{{a, "host-one"}, {b, "host-two"}} {
		if st := r.online(c.a); !st.Online || !st.Paired || st.Hostname != c.host {
			t.Fatalf("%s: %+v", c.a.ID, st)
		}
	}
	if got := r.core.LinkFrom("srv1"); got != "127.0.0.1" {
		t.Errorf("connected from %q", got)
	}
	rec := httptest.NewRecorder()
	r.core.Proxy(rec, httptest.NewRequest(http.MethodGet, "/overview", nil), "srv2", "alice")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"user":"alice"`) || !strings.Contains(rec.Body.String(), "host-two") {
		t.Fatalf("proxy: %d %s", rec.Code, rec.Body)
	}
	// What was used is replaced.
	r.waitFor("replaced connections", func() bool { return r.idle("srv1") >= 3 && r.idle("srv2") >= 3 })
}

// TestLinkStreams: a log that is being followed, a large download, an upload and many
// small requests at the same time.
func TestLinkStreams(t *testing.T) {
	r := newLinkRig(t, nil)
	a := r.addServer("srv1")
	r.runAgent(a, "h")
	if st := r.online(a); !st.Online {
		t.Fatalf("%+v", st)
	}
	p := r.panel(a)
	follow, err := http.Get(p.URL + "/follow")
	if err != nil {
		t.Fatal(err)
	}
	defer follow.Body.Close()
	line := make([]byte, 6)
	if _, err := io.ReadFull(follow.Body, line); err != nil || string(line) != "first\n" {
		t.Fatalf("follow: %q %v", line, err)
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		resp, err := http.Get(p.URL + "/big")
		if err != nil {
			t.Error(err)
			return
		}
		defer resp.Body.Close()
		if n, err := io.Copy(io.Discard, resp.Body); n != 32<<20 || err != nil {
			t.Errorf("big: %d bytes, %v", n, err)
		}
	})
	wg.Go(func() {
		resp, err := http.Post(p.URL+"/upload", "application/octet-stream", bytes.NewReader(make([]byte, 8<<20)))
		if err != nil {
			t.Error(err)
			return
		}
		defer resp.Body.Close()
		if b, _ := io.ReadAll(resp.Body); strings.TrimSpace(string(b)) != `{"n":8388608}` {
			t.Errorf("upload: %s", b)
		}
	})
	for range 40 {
		wg.Go(func() { getOK(t, p.URL+"/overview") })
	}
	wg.Wait()

	// The same burst with no connection open yet.
	r.core.mu.Lock()
	r.core.conns["srv1"].tr.CloseIdleConnections()
	delete(r.core.conns, "srv1")
	r.core.mu.Unlock()
	for range 40 {
		wg.Go(func() { getOK(t, p.URL+"/overview") })
	}
	wg.Wait()
}

func getOK(t *testing.T, url string) {
	resp, err := http.Get(url)
	if err != nil {
		t.Error(err)
		return
	}
	defer resp.Body.Close()
	if b, _ := io.ReadAll(resp.Body); resp.StatusCode != 200 {
		t.Errorf("%d %s", resp.StatusCode, b)
	}
}

// hello plays the agent's part by hand and returns the core's answer. proof makes the
// hello from the core's greeting.
func (r *linkRig) hello(proof func(greeting []byte) []byte) byte {
	r.t.Helper()
	c, err := net.Dial("tcp", r.addr)
	if err != nil {
		r.t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	greeting := make([]byte, 36)
	if _, err := io.ReadFull(c, greeting); err != nil {
		r.t.Fatal(err)
	}
	if _, err := c.Write(proof(greeting)); err != nil {
		r.t.Fatal(err)
	}
	var b [1]byte
	if _, err := io.ReadFull(c, b[:]); err != nil {
		r.t.Fatal(err)
	}
	return b[0]
}

// answer is what an agent with this secret says to a greeting.
func answer(t *testing.T, secret, greeting []byte) []byte {
	t.Helper()
	core, ag := net.Pipe()
	defer core.Close()
	go func() { _ = link.Introduce(ag, secret); ag.Close() }()
	_ = core.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := core.Write(greeting); err != nil {
		t.Fatal(err)
	}
	out := make([]byte, 52)
	if _, err := io.ReadFull(core, out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestLinkHello(t *testing.T) {
	r := newLinkRig(t, nil)
	a := r.addServer("srv1")
	tok, _ := link.ParseToken(r.core.Token(a))
	var recorded []byte
	if got := r.hello(func(g []byte) []byte { recorded = answer(t, tok.Secret, g); return recorded }); got != link.HelloOK {
		t.Fatalf("right proof: %q", got)
	}
	for name, proof := range map[string]func([]byte) []byte{
		"replayed":       func([]byte) []byte { return recorded },
		"another secret": func(g []byte) []byte { return answer(t, link.NewSecret(), g) },
		"right id, wrong proof": func(g []byte) []byte {
			b := answer(t, tok.Secret, g)
			b[len(b)-1] ^= 1
			return b
		},
	} {
		if got := r.hello(proof); got != link.HelloRefused {
			t.Errorf("%s: %q", name, got)
		}
	}
	// A server the core dials itself has no business here, even with its real token.
	_ = r.cst.Update(func(s *store.State) error { s.Server("srv1").DialIn = false; return nil })
	r.core.Changed("srv1")
	if got := r.hello(func(g []byte) []byte { return answer(t, tok.Secret, g) }); got != link.HelloRefused {
		t.Errorf("server without the setting: %q", got)
	}
}

// closed reports whether the core closes c within limit.
func closed(c net.Conn, limit time.Duration) bool {
	_ = c.SetReadDeadline(time.Now().Add(limit))
	_, err := io.Copy(io.Discard, c)
	var ne net.Error
	return !errors.As(err, &ne) || !ne.Timeout()
}

func TestLinkSlowHello(t *testing.T) {
	r := newLinkRig(t, func(l *links) { l.helloTime = 300 * time.Millisecond })
	c, err := net.Dial("tcp", r.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	go func() { // a byte now and then does not buy more time
		for range 40 {
			if _, err := c.Write([]byte("M")); err != nil {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
	}()
	start := time.Now()
	if !closed(c, 10*time.Second) || time.Since(start) > 1800*time.Millisecond {
		t.Fatalf("a slow hello kept its place for %s", time.Since(start))
	}
}

func TestLinkPendingLimits(t *testing.T) {
	for _, c := range []struct {
		name              string
		maxPending, perIP int
		wantClosed        int // which of three silent connections goes
	}{{"per address", 100, 2, 0}, {"in all", 2, 100, 0}} {
		r := newLinkRig(t, func(l *links) { l.helloTime, l.maxPending, l.maxPerIP = time.Minute, c.maxPending, c.perIP })
		var conns []net.Conn
		for i := range 3 {
			nc, err := net.Dial("tcp", r.addr)
			if err != nil {
				t.Fatal(err)
			}
			defer nc.Close()
			conns = append(conns, nc)
			r.waitFor("the connection to be counted", func() bool {
				r.core.links.mu.Lock()
				defer r.core.links.mu.Unlock()
				return len(r.core.links.pending) == min(i+1, 2)
			})
		}
		for i, nc := range conns {
			limit := 100 * time.Millisecond
			if i == c.wantClosed {
				limit = 5 * time.Second
			}
			if got := closed(nc, limit); got != (i == c.wantClosed) {
				t.Errorf("%s: connection %d closed: %v", c.name, i, got)
			}
		}
	}
}

// addrConn is a connection from an address of the test's choice.
type addrConn struct {
	net.Conn
	from   string
	closed bool
}

func (c *addrConn) RemoteAddr() net.Addr { return addrString(c.from) }
func (c *addrConn) Close() error         { c.closed = true; return nil }

type addrString string

func (addrString) Network() string  { return "tcp" }
func (a addrString) String() string { return string(a) }

// TestLinkPendingPerAddress: an address that has all its places makes room itself; the
// connections of others stay.
func TestLinkPendingPerAddress(t *testing.T) {
	l := newLinks()
	l.maxPerIP, l.lastLog = 2, time.Now() // a log line would set the counts back
	var conns []*addrConn
	for _, from := range []string{"203.0.113.1:1", "203.0.113.2:1", "203.0.113.2:2", "203.0.113.1:2", "203.0.113.2:3"} {
		c := &addrConn{from: from}
		conns = append(conns, c)
		l.enter(c)
	}
	for i, c := range conns {
		if want := i == 1; c.closed != want {
			t.Errorf("connection %d from %s closed: %v", i, c.from, c.closed)
		}
	}
	if len(l.pending) != 4 || l.crowded != 1 {
		t.Errorf("%d connections counted, %d closed to make room", len(l.pending), l.crowded)
	}
}

func TestLinkAddrKey(t *testing.T) {
	for from, want := range map[string]string{
		"203.0.113.7:5000":             "203.0.113.7/32",
		"[::ffff:203.0.113.7]:5000":    "203.0.113.7/32",
		"[2001:db8:1:2:3:4:5:6]:5000":  "2001:db8:1:2::/64",
		"[2001:db8:1:2:ffff::1]:80":    "2001:db8:1:2::/64",
		"[2001:db8:1:3::1]:80":         "2001:db8:1:3::/64",
		"[fe80::1%eth0]:80":            "fe80::/64",
		"something that is no address": "invalid Prefix",
	} {
		if got := addrKey(&addrConn{from: from}).String(); got != want {
			t.Errorf("%s: %s, want %s", from, got, want)
		}
	}
}

// TestLinkSilentNeighbours: connections that say nothing hold every place of the address
// the agent comes from too, as behind a shared NAT. The agent must still get in, and
// making room must not be logged as a wrong token.
func TestLinkSilentNeighbours(t *testing.T) {
	r := newLinkRig(t, func(l *links) { l.helloTime, l.lastLog = time.Minute, time.Now() })
	l := r.core.links
	a := r.addServer("srv1")
	for range l.maxPerIP {
		c, err := net.Dial("tcp", r.addr)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
	}
	r.waitFor("the silent connections", func() bool { l.mu.Lock(); defer l.mu.Unlock(); return len(l.pending) == l.maxPerIP })
	r.runAgent(a, "h")
	r.waitFor("waiting connections", func() bool { return r.idle("srv1") == 3 })
	if st := r.online(a); !st.Online {
		t.Fatalf("%+v", st)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.refused != 0 || l.crowded == 0 {
		t.Errorf("%d connections counted as refused, %d as closed to make room", l.refused, l.crowded)
	}
}

// TestLinkMaxWaiting: one more waiting connection than a server may have closes the
// oldest one.
func TestLinkMaxWaiting(t *testing.T) {
	r := newLinkRig(t, nil)
	tok, err := link.ParseToken(r.core.Token(r.addServer("srv1")))
	if err != nil {
		t.Fatal(err)
	}
	most := r.core.links.maxIdle
	var conns []net.Conn
	for i := range most + 1 {
		c, err := net.Dial("tcp", r.addr)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		if err := link.Introduce(c, tok.Secret); err != nil {
			t.Fatal(err)
		}
		conns = append(conns, c)
		if i < most { // in this order on the list
			r.waitFor("the connection to wait", func() bool { return r.idle("srv1") == i+1 })
		}
	}
	if !closed(conns[0], 5*time.Second) {
		t.Error("the oldest connection was kept")
	}
	if n := r.idle("srv1"); n != most {
		t.Errorf("%d connections waiting, the limit is %d", n, most)
	}
	if closed(conns[1], 50*time.Millisecond) || closed(conns[most], 50*time.Millisecond) {
		t.Error("a connection within the limit was closed")
	}
}

// TestLinkDeadStream: a log that is being followed ends when its connection goes dead
// without a word. Only the core's pings can notice that here: nothing else is sent.
func TestLinkDeadStream(t *testing.T) {
	r := newLinkRig(t, func(l *links) { l.h2Ping = 200 * time.Millisecond })
	a := r.addServer("srv1")
	r.runAgent(a, "h")
	if st := r.online(a); !st.Online {
		t.Fatalf("%+v", st)
	}
	resp, err := http.Get(r.panel(a).URL + "/follow")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	line := make([]byte, 6)
	if _, err := io.ReadFull(resp.Body, line); err != nil {
		t.Fatal(err)
	}
	ended := make(chan struct{})
	go func() { _, _ = io.Copy(io.Discard, resp.Body); close(ended) }()
	select { // pings that are answered keep it open
	case <-ended:
		t.Fatal("a healthy stream ended")
	case <-time.After(600 * time.Millisecond):
	}
	r.relay.freeze(func(string) bool { return true })
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the stream still hangs on a dead connection")
	}
}

// TestLinkRecycled: a connection that was cut, or that went dead without a word, must
// not show the server as offline when another one works.
func TestLinkRecycled(t *testing.T) {
	r := newLinkRig(t, func(l *links) {
		l.h2Ping, l.startTime, l.pingEvery = 200*time.Millisecond, 200*time.Millisecond, 100*time.Millisecond
	})
	a := r.addServer("srv1")
	r.runAgent(a, "h")
	if st := r.online(a); !st.Online {
		t.Fatalf("%+v", st)
	}
	r.relay.cut() // all of them: the agent is back within the time a request waits
	if st := r.online(a); !st.Online {
		t.Errorf("cut: offline: %s", st.Error)
	}
	r.waitFor("waiting connections", func() bool { return r.idle("srv1") == 3 })
	used := map[string]bool{}
	r.core.links.mu.Lock()
	for c := range r.core.links.conns {
		c.mu.Lock()
		if c.started {
			used[c.RemoteAddr().String()] = true
		}
		c.mu.Unlock()
	}
	r.core.links.mu.Unlock()
	if len(used) == 0 {
		t.Fatal("no connection in use")
	}
	r.relay.freeze(func(from string) bool { return used[from] })
	if st := r.online(a); !st.Online {
		t.Errorf("frozen: offline: %s", st.Error)
	}
}

// TestLinkSweep: dead waiting connections are found although nobody uses them.
func TestLinkSweep(t *testing.T) {
	r := newLinkRig(t, func(l *links) { l.pingEvery = 100 * time.Millisecond })
	a := r.addServer("srv1")
	r.runAgent(a, "h")
	r.waitFor("waiting connections", func() bool { return r.idle("srv1") == 3 })
	time.Sleep(350 * time.Millisecond)
	if n := r.idle("srv1"); n != 3 {
		t.Fatalf("%d of 3 healthy connections left after some pings", n)
	}
	if st := r.online(a); !st.Online { // pinged connections still start
		t.Fatalf("%+v", st)
	}
	r.relay.ln.Close() // no new ones
	r.relay.freeze(func(string) bool { return true })
	r.waitFor("dead connections to go", func() bool { return r.idle("srv1") == 0 })
}

func TestLinkAgentRestarts(t *testing.T) {
	r := newLinkRig(t, nil)
	a := r.addServer("srv1")
	stop := r.runAgent(a, "before")
	if st := r.online(a); st.Hostname != "before" {
		t.Fatalf("%+v", st)
	}
	stop()
	r.runAgent(a, "after")
	r.waitFor("the new agent", func() bool { st := r.online(a); return st.Online && st.Hostname == "after" })
	if n := r.idle("srv1"); n > r.core.links.maxIdle {
		t.Fatalf("%d connections waiting", n)
	}
}

func TestLinkCoreRestarts(t *testing.T) {
	r := newLinkRig(t, nil)
	a := r.addServer("srv1")
	r.runAgent(a, "h")
	if st := r.online(a); !st.Online {
		t.Fatalf("%+v", st)
	}
	r.stop()
	if _, err := r.core.links.dial(context.Background(), "srv1"); !errors.Is(err, errLinkOff) {
		t.Fatalf("stopped link port: %v", err)
	}
	r.start(r.addr, nil)
	r.waitFor("the agent to come back", func() bool { return r.idle("srv1") == 3 })
	if st := r.online(a); !st.Online {
		t.Fatalf("%+v", st)
	}
}

func TestLinkCutOff(t *testing.T) {
	for name, change := range map[string]func(*store.State){
		"deleted":    func(s *store.State) { s.Servers = nil },
		"new token":  func(s *store.State) { a := s.Server("srv1"); a.Secret, a.AgentFP = NewSecret(), "" },
		"other way":  func(s *store.State) { s.Server("srv1").DialIn = false },
		"only named": nil,
	} {
		t.Run(name, func(t *testing.T) {
			r := newLinkRig(t, func(l *links) { l.waitTime = 200 * time.Millisecond })
			a := r.addServer("srv1")
			r.runAgent(a, "h")
			r.waitFor("waiting connections", func() bool { return r.idle("srv1") == 3 })
			if st := r.online(a); !st.Online {
				t.Fatalf("%+v", st)
			}
			resp, err := http.Get(r.panel(a).URL + "/follow")
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			line := make([]byte, 6)
			if _, err := io.ReadFull(resp.Body, line); err != nil {
				t.Fatal(err)
			}
			ended := make(chan struct{})
			go func() { _, _ = io.Copy(io.Discard, resp.Body); close(ended) }()

			if change == nil { // a new name must not cut anything
				_ = r.cst.Update(func(s *store.State) error { s.Server("srv1").Name = "renamed"; return nil })
				r.core.Changed("srv1")
				select {
				case <-ended:
					t.Fatal("the stream ended")
				case <-time.After(200 * time.Millisecond):
				}
				if st := r.online(a); !st.Online {
					t.Fatalf("%+v", st)
				}
				return
			}
			_ = r.cst.Update(func(s *store.State) error { change(s); return nil })
			r.core.Changed("srv1")
			select {
			case <-ended:
			case <-time.After(5 * time.Second):
				t.Fatal("a stream survived")
			}
			time.Sleep(50 * time.Millisecond)
			r.core.links.mu.Lock()
			n := len(r.core.links.conns)
			r.core.links.mu.Unlock()
			if n != 0 {
				t.Fatalf("%d connections survived", n)
			}
		})
	}
}

func TestLinkErrors(t *testing.T) {
	r := newLinkRig(t, func(l *links) { l.waitTime = 50 * time.Millisecond })
	a := r.addServer("srv1")
	if st := r.online(a); st.Online || st.Error != errNotConnected.Error() {
		t.Fatalf("%+v", st)
	}
	off, _ := New(r.cst, "test") // a core without GATE_LINK_LISTEN
	off.check(context.Background(), a)
	if st := off.Status(a.ID); st.Error != errLinkOff.Error() {
		t.Fatalf("%+v", st)
	}
}

// TestLinkNewAgentTriggersPoll: the panel shows an agent as online when it connects, not
// at the next poll.
func TestLinkNewAgentTriggersPoll(t *testing.T) {
	r := newLinkRig(t, func(l *links) { l.waitTime = 50 * time.Millisecond })
	a := r.addServer("srv1")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.core.Run(ctx, time.Hour); close(done) }()
	defer func() { cancel(); <-done }()
	r.waitFor("the first poll", func() bool { return r.core.Status("srv1").Error != "" })
	r.runAgent(a, "h")
	r.waitFor("the server to be online", func() bool { return r.core.Status("srv1").Online })
}

// TestLinkReconnectLoop: an agent that connects and leaves again and again must not make
// the core poll every server each time.
func TestLinkReconnectLoop(t *testing.T) {
	polls := 0
	r := newLinkRig(t, func(l *links) { l.arrive = func() { polls++ } })
	l := r.core.links
	connect := func(a store.Agent) {
		sec, err := base64.RawURLEncoding.DecodeString(a.Secret)
		if err != nil {
			t.Fatal(err)
		}
		c, agentEnd := net.Pipe()
		defer agentEnd.Close()
		l.add(c, link.IDOf(sec))
		l.mu.Lock()
		var open []*linkConn
		for lc := range l.conns {
			open = append(open, lc)
		}
		l.mu.Unlock()
		if len(open) != 1 {
			t.Fatalf("%d connections open", len(open))
		}
		open[0].Close() // the next one is the server's first again
	}
	a, b := r.addServer("srv1"), r.addServer("srv2")
	for range 5 {
		connect(a)
	}
	if polls != 1 {
		t.Errorf("5 connections in a row caused %d polls", polls)
	}
	connect(b)
	if polls != 2 {
		t.Errorf("another server's first connection: %d polls in all, want 2", polls)
	}
	l.mu.Lock()
	l.polled["srv1"] = time.Now().Add(-l.arriveGap)
	l.mu.Unlock()
	connect(a)
	if polls != 3 {
		t.Errorf("after the pause: %d polls in all, want 3", polls)
	}
	_ = r.cst.Update(func(s *store.State) error { s.Servers = nil; return nil })
	r.core.refreshLinks()
	if len(l.polled) != 0 {
		t.Errorf("removed servers are still remembered: %v", l.polled)
	}
}
