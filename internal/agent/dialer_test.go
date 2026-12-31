package agent

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"servergate/internal/link"
	"servergate/internal/store"
)

// fakeCore accepts connections like a core's link port; handle gets each one after the
// hello (which is skipped when greet is false).
func fakeCore(t *testing.T, secret []byte, greet bool, handle func(net.Conn)) (addr string, count *atomic.Int32) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	count = &atomic.Int32{}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			count.Add(1)
			go func() {
				if greet {
					if _, err := link.Greet(c, func(link.ID) []byte { return secret }); err != nil {
						c.Close()
						return
					}
				}
				handle(c)
			}()
		}
	}()
	return ln.Addr().String(), count
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for range 1000 {
		if ok() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestDialerBackoff(t *testing.T) {
	d := newDialer("127.0.0.1:1", nil)
	defer d.Close()
	for fails, most := range map[int]time.Duration{0: time.Second, 1: 2 * time.Second, 4: 16 * time.Second,
		5: 30 * time.Second, 15: 30 * time.Second, 1000: 30 * time.Second} {
		for range 50 {
			if got := d.backoff(fails); got < most/2 || got > most {
				t.Fatalf("after %d failures: %s, want between %s and %s", fails, got, most/2, most)
			}
		}
	}
}

// TestDialerNoBusyLoop: a core that closes every connection, before or right after the
// hello, must not make the agent connect again without a pause.
func TestDialerNoBusyLoop(t *testing.T) {
	secret := link.NewSecret()
	for name, greet := range map[string]bool{"before the hello": false, "after the hello": true} {
		addr, count := fakeCore(t, secret, greet, func(c net.Conn) { c.Close() })
		d := newDialer(addr, secret)
		d.minRetry, d.maxRetry = 40*time.Millisecond, 10*time.Second
		d.run()
		time.Sleep(600 * time.Millisecond)
		d.Close()
		// Pauses of at least 20, 40, 80, 160 and 320 ms: at most 6 tries for each of 3.
		if n := count.Load(); n < 3 || n > 18 {
			t.Errorf("closed %s: %d connections in 600 ms", name, n)
		}
	}
}

// TestDialerSilentCore: a waiting connection on which the pings stop is given up.
func TestDialerSilentCore(t *testing.T) {
	secret := link.NewSecret()
	var closed atomic.Int32
	addr, count := fakeCore(t, secret, true, func(c net.Conn) {
		var b [1]byte
		_, _ = c.Read(b[:]) // only returns when the agent closes
		closed.Add(1)
	})
	d := newDialer(addr, secret)
	d.silence, d.minRetry = 50*time.Millisecond, 10*time.Millisecond
	d.run()
	defer d.Close()
	waitFor(t, "new connections", func() bool { return closed.Load() >= 3 && count.Load() >= 6 })
}

// TestDialerUse: pings are answered, a started connection comes out of Accept and is
// replaced, and however many the other end starts, there is a limit.
func TestDialerUse(t *testing.T) {
	before := runtime.NumGoroutine()
	secret := link.NewSecret()
	addr, count := fakeCore(t, secret, true, func(c net.Conn) {
		for _, msg := range []byte{link.LinkPing, link.LinkPing, link.LinkStart} {
			var b [1]byte
			if _, err := c.Write([]byte{msg}); err != nil {
				return
			}
			if _, err := c.Read(b[:]); err != nil {
				return // the end of the test; before that, Accept below would hang
			}
			if b[0] != msg {
				t.Errorf("sent %q, got %q", msg, b[0])
				return
			}
		}
		_, _ = c.Write([]byte("tls"))
	})
	d := newDialer(addr, secret)
	d.run()
	var used []net.Conn
	for range maxLinks {
		c, err := d.Accept()
		if err != nil {
			t.Fatal(err)
		}
		b := make([]byte, 3)
		if _, err := c.Read(b); err != nil || string(b) != "tls" {
			t.Fatalf("after the start: %q %v", b, err)
		}
		used = append(used, c)
	}
	time.Sleep(50 * time.Millisecond)
	if n := count.Load(); n != maxLinks {
		t.Fatalf("%d connections, the limit is %d", n, maxLinks)
	}
	used[0].Close()
	used[0].Close() // counts once
	c, err := d.Accept()
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	if n := count.Load(); n != maxLinks+1 {
		t.Fatalf("%d connections after one was closed", n)
	}
	for _, c := range append(used, c) {
		c.Close()
	}
	d.Close()
	if _, err := d.Accept(); err == nil {
		t.Fatal("Accept after Close")
	}
	waitFor(t, "goroutines to end", func() bool { return runtime.NumGoroutine() <= before+1 }) // the fake core's
}

// freezeConn is a connection that can go dead: what is sent into it is lost.
type freezeConn struct {
	net.Conn
	frozen atomic.Bool
}

func (c *freezeConn) Write(b []byte) (int, error) {
	if c.frozen.Load() {
		return len(b), nil
	}
	return c.Conn.Write(b)
}

// TestDialerDeadUsedConn: the agent closes a used connection that went dead in the middle
// of a request, or it would hold its place until the kernel gives up.
func TestDialerDeadUsedConn(t *testing.T) {
	coreKey, err := link.NewKeyPair("core")
	if err != nil {
		t.Fatal(err)
	}
	cert, fp, err := link.Load(coreKey)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "agent.json"))
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Token: link.Token{Secret: link.NewSecret(), CoreFP: fp}, Version: "test", Hostname: func() string { return "h" },
		Node: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, "first\n")
			_ = http.NewResponseController(w).Flush()
			<-r.Context().Done()
		})}
	if err := s.LoadCert(st); err != nil {
		t.Fatal(err)
	}

	started := make(chan *freezeConn, waitingLinks)
	addr, _ := fakeCore(t, s.Token.Secret, true, func(c net.Conn) {
		b := []byte{link.LinkStart}
		if _, err := c.Write(b); err != nil {
			return
		}
		if _, err := io.ReadFull(c, b); err == nil {
			started <- &freezeConn{Conn: c}
		}
	})
	d := newDialer(addr, s.Token.Secret)
	d.h2Ping = 200 * time.Millisecond
	d.run()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = s.Serve(ctx, d); close(done) }()
	defer func() { cancel(); <-done }()

	var c *freezeConn
	select {
	case c = <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("no connection")
	}
	defer c.Close()
	tr := &http.Transport{ForceAttemptHTTP2: true,
		TLSClientConfig: &tls.Config{Certificates: []tls.Certificate{cert}, InsecureSkipVerify: true},
		DialContext:     func(context.Context, string, string) (net.Conn, error) { return c, nil }}
	resp, err := (&http.Client{Transport: tr}).Get("https://agent/node/follow")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.ProtoMajor != 2 {
		t.Fatalf("spoke %s", resp.Proto)
	}
	ended := make(chan struct{}) // only the agent can end it: this side sends no pings
	go func() { _, _ = io.Copy(io.Discard, resp.Body); close(ended) }()
	select { // pings that are answered keep it open
	case <-ended:
		t.Fatal("a healthy connection was closed")
	case <-time.After(600 * time.Millisecond):
	}
	c.frozen.Store(true)
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the agent still holds a dead connection")
	}
}

func TestDialerReasons(t *testing.T) {
	secret := link.NewSecret()
	last := func(addr string) string {
		d := newDialer(addr, secret)
		defer d.Close()
		if _, _, err := d.connect(); err == nil {
			t.Fatal("connected")
		}
		return d.lastErr
	}
	refusing, _ := fakeCore(t, link.NewSecret(), true, func(c net.Conn) {})
	if got := last(refusing); got != link.ErrRefused.Error() {
		t.Errorf("wrong token: %q", got)
	}
	web, _ := fakeCore(t, nil, false, func(c net.Conn) {
		_, _ = c.Write([]byte("HTTP/1.1 400 Bad Request\r\nContent-Length: 0\r\n\r\n"))
	})
	if got := last(web); got != link.ErrNotLinkPort.Error() {
		t.Errorf("web server: %q", got)
	}
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	ln.Close()
	if got := last(ln.Addr().String()); !strings.Contains(got, "refused") || strings.Contains(got, "127.0.0.1") {
		t.Errorf("nothing there: %q", got)
	}
}

// TestDialerLookupRepeats: while DNS is down each error has another text (the local port
// of the query, or a timeout). It is one trouble all the same, logged once.
func TestDialerLookupRepeats(t *testing.T) {
	silent, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	gone, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gone.Close()
	lookup := func(dns net.PacketConn) error { // no query leaves this machine
		nd := net.Dialer{Timeout: 100 * time.Millisecond, Resolver: &net.Resolver{PreferGo: true,
			Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "udp", dns.LocalAddr().String())
			}}}
		c, err := nd.Dial("tcp", "core.example.com:7444")
		if err == nil {
			c.Close()
			t.Fatal("connected")
		}
		return err
	}
	d := newDialer("core.example.com:7444", nil)
	defer d.Close()
	d.trouble(lookup(gone))
	first, logged := d.lastErr, d.lastLog
	for _, dns := range []net.PacketConn{gone, silent, gone} {
		err := lookup(dns)
		d.trouble(err)
		if d.lastErr != first || !d.lastLog.Equal(logged) {
			t.Errorf("logged again: %q, for %v", d.lastErr, err)
		}
	}
	d.trouble(&net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "no such host", Name: "core.example.com", IsNotFound: true}})
	if d.lastErr == first {
		t.Error("a name that does not exist looks like a DNS server that is down")
	}
}
