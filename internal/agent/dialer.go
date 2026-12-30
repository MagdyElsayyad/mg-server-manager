package agent

import (
	"context"
	"errors"
	"io"
	"log"
	"math/rand/v2"
	"net"
	"sync"
	"time"

	"servergate/internal/link"
)

const (
	waitingLinks = 3  // connections kept open for the core to use
	maxLinks     = 32 // waiting and used together
)

// Dialer is the listener of an agent that connects to the core itself, for a server the
// core cannot reach. It keeps a few connections to the core's link port open; Accept
// returns one when the core wants to use it, and another takes its place.
type Dialer struct {
	addr   string // the core's host:port, resolved again on every try
	secret []byte

	// Times; fields so that tests can shorten them.
	dialTime  time.Duration // to connect, and again for the hello
	silence   time.Duration // the core pings a waiting connection every 15 seconds
	h2Ping    time.Duration // silence on a used connection before a ping, and the wait for its answer
	minRetry  time.Duration
	maxRetry  time.Duration
	logRepeat time.Duration // between log lines about the same trouble

	ctx   context.Context
	stop  context.CancelFunc
	ready chan net.Conn
	open  chan struct{} // one entry per connection, waiting or used

	mu      sync.Mutex
	lastErr string // the trouble logged last, empty while connected
	lastLog time.Time
}

// NewDialer connects to the core at addr with the token's secret until Close.
func NewDialer(addr string, secret []byte) *Dialer {
	d := newDialer(addr, secret)
	d.run()
	return d
}

func newDialer(addr string, secret []byte) *Dialer {
	d := &Dialer{addr: addr, secret: secret, dialTime: 10 * time.Second, silence: 40 * time.Second,
		h2Ping: 15 * time.Second, minRetry: time.Second, maxRetry: 30 * time.Second, logRepeat: 10 * time.Minute,
		ready: make(chan net.Conn), open: make(chan struct{}, maxLinks)}
	d.ctx, d.stop = context.WithCancel(context.Background()) // Close ends it
	return d
}

func (d *Dialer) run() {
	for range waitingLinks {
		go d.keep()
	}
}

func (d *Dialer) Accept() (net.Conn, error) {
	select {
	case c := <-d.ready:
		return c, nil
	case <-d.ctx.Done():
		return nil, net.ErrClosed
	}
}

func (d *Dialer) Close() error { d.stop(); return nil }

func (d *Dialer) Addr() net.Addr { return dialerAddr(d.addr) }

type dialerAddr string

func (a dialerAddr) Network() string { return "tcp" }
func (a dialerAddr) String() string  { return string(a) }

// keep holds one connection for the core: it connects, waits until the core uses the
// connection, and starts again.
func (d *Dialer) keep() {
	fails := 0
	for {
		select {
		case d.open <- struct{}{}:
		case <-d.ctx.Done():
			return
		}
		c, waited, err := d.connect()
		if err == nil {
			fails = 0
			select {
			case d.ready <- c:
			case <-d.ctx.Done():
				c.Close()
			}
			continue // at once: the core may need the next one now
		}
		<-d.open
		if waited >= d.maxRetry {
			fails = 0 // it worked for a while: the core probably restarted
		}
		// A connection the core closes soon after its hello counts as a failure too, or
		// two agents with the same token would push each other out without a pause.
		select {
		case <-time.After(d.backoff(fails)):
		case <-d.ctx.Done():
			return
		}
		fails++
	}
}

// backoff doubles from minRetry to maxRetry. Up to half of it is left out at random, so
// that agents do not all come back at the same moment after the core restarts.
func (d *Dialer) backoff(fails int) time.Duration {
	t := d.maxRetry
	if fails < 16 {
		t = min(d.minRetry<<fails, d.maxRetry)
	}
	return t/2 + rand.N(t/2+1)
}

// connect opens one connection and returns it once the core starts to use it. On an
// error, waited is how long the connection had been waiting for that.
func (d *Dialer) connect() (_ net.Conn, waited time.Duration, err error) {
	nd := net.Dialer{Timeout: d.dialTime}
	raw, err := nd.DialContext(d.ctx, "tcp", d.addr)
	if err != nil {
		d.trouble(err)
		return nil, 0, err
	}
	stop := context.AfterFunc(d.ctx, func() { raw.Close() })
	defer func() {
		if !stop() && err == nil {
			err = net.ErrClosed
		}
		if err != nil {
			raw.Close()
		}
	}()
	_ = raw.SetDeadline(time.Now().Add(d.dialTime))
	if err := link.Introduce(raw, d.secret); err != nil {
		d.trouble(err)
		return nil, 0, err
	}
	d.connected()
	since := time.Now()
	for {
		var b [1]byte
		_ = raw.SetDeadline(time.Now().Add(d.silence))
		if _, err := raw.Read(b[:]); err != nil {
			return nil, time.Since(since), err
		}
		if b[0] != link.LinkPing && b[0] != link.LinkStart {
			return nil, time.Since(since), link.ErrNotLinkPort
		}
		if _, err := raw.Write(b[:]); err != nil {
			return nil, time.Since(since), err
		}
		if b[0] == link.LinkStart {
			_ = raw.SetDeadline(time.Time{})
			return &usedConn{Conn: raw, free: func() { <-d.open }}, time.Since(since), nil
		}
	}
}

// usedConn gives its place back when it closes.
type usedConn struct {
	net.Conn
	once sync.Once
	free func()
}

func (c *usedConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.free)
	return err
}

func (d *Dialer) connected() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.lastErr != "" || d.lastLog.IsZero() {
		log.Printf("agent: connected to the core at %s", d.addr)
		d.lastErr, d.lastLog = "", time.Now()
	}
}

// trouble logs why the core cannot be reached: when the reason changes, else only now
// and then.
func (d *Dialer) trouble(err error) {
	if d.ctx.Err() != nil {
		return
	}
	s := err.Error()
	var op *net.OpError
	var dns *net.DNSError
	if errors.As(err, &dns) {
		// Its own text has a local port too, and while DNS is down it switches between
		// a refused query, a timeout and a server error.
		s = "looking up its name failed: the DNS server does not answer or reports an error"
		if dns.IsNotFound {
			s = "DNS has no address for this name"
		}
	} else if errors.As(err, &op) {
		s = op.Op + ": " + op.Err.Error() // without the local port, which is new every time
	} else if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		s = "the connection was closed during the hello"
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if s == d.lastErr && time.Since(d.lastLog) < d.logRepeat {
		return
	}
	log.Printf("agent: cannot connect to the core at %s (trying again): %s", d.addr, s)
	d.lastErr, d.lastLog = s, time.Now()
}

// ConnectAndServe serves the control API on connections this agent opens to the core at
// addr, until ctx ends. It listens on no port.
func (s *Server) ConnectAndServe(ctx context.Context, addr string) error {
	log.Printf("agent: connecting to the core at %s (mutual TLS); no control port is opened here", addr)
	return s.Serve(ctx, NewDialer(addr, s.Token.Secret))
}
