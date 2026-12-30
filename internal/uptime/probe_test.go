package uptime

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestProbeHTTP(t *testing.T) {
	var agent atomic.Value
	var redirected atomic.Bool
	hold := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		agent.Store(r.UserAgent())
		switch r.URL.Path {
		case "/500":
			w.WriteHeader(500)
		case "/502":
			w.WriteHeader(502)
		case "/401":
			w.WriteHeader(401)
		case "/moved":
			http.Redirect(w, r, "/target", http.StatusFound)
		case "/target":
			redirected.Store(true)
		case "/odd":
			w.Header().Set("Location", "http://[::1") // a client that follows it fails
			w.WriteHeader(301)
		case "/slow":
			<-hold
		case "/endless": // the status counts, not the end of the page
			w.WriteHeader(200)
			w.(http.Flusher).Flush()
			select {
			case <-hold:
			case <-r.Context().Done():
			}
		case "/cut":
			panic(http.ErrAbortHandler)
		}
	}))
	defer srv.Close()
	defer close(hold)
	p := newProber()
	cases := []struct {
		path   string
		expect int
		want   string // part of the reason; empty is up
	}{
		{"/", 0, ""}, {"/401", 0, ""}, {"/moved", 0, ""}, {"/odd", 0, ""}, {"/endless", 0, ""},
		{"/500", 0, "HTTP 500 Internal Server Error"}, {"/502", 0, "HTTP 502 Bad Gateway"},
		{"/500", 500, ""}, {"/401", 200, "HTTP 401 Unauthorized instead of 200"}, {"/moved", 200, "HTTP 302"},
		{"/cut", 0, "closed the connection"},
	}
	for _, c := range cases {
		r := p.probe(context.Background(), srv.URL+c.path, c.expect, false)
		if r.ok() != (c.want == "") || !strings.Contains(r.reason, c.want) {
			t.Errorf("%s expecting %d: %q, want %q", c.path, c.expect, r.reason, c.want)
		}
	}
	if redirected.Load() {
		t.Error("a redirect was followed")
	}
	if agent.Load() != UserAgent {
		t.Errorf("user agent %q", agent.Load())
	}
	p.timeout = 50 * time.Millisecond
	if r := p.probe(context.Background(), srv.URL+"/slow", 0, false); !strings.Contains(r.reason, "no answer within") {
		t.Errorf("slow: %q", r.reason)
	}
}

// certFor makes a self-signed certificate for 127.0.0.1.
func certFor(t *testing.T, name string, end time.Time) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test"}, NotBefore: end.Add(-90 * 24 * time.Hour),
		NotAfter: end, IsCA: true, BasicConstraintsValid: true}
	if ip := net.ParseIP(name); ip != nil {
		tpl.IPAddresses = []net.IP{ip}
	} else {
		tpl.DNSNames = []string{name}
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pool
}

func TestProbeCertificates(t *testing.T) {
	soon := time.Now().Add(72 * time.Hour).Truncate(time.Second)
	past := time.Now().Add(-72 * time.Hour).Truncate(time.Second)
	cases := []struct {
		name, host string
		end        time.Time
		trusted    bool
		want       string
		wantEnd    bool
	}{
		{"good", "127.0.0.1", soon, true, "", true},
		{"unknown authority", "127.0.0.1", soon, false, "not from a trusted authority", false},
		{"other name", "example.com", soon, true, "for another name", false},
		{"expired", "127.0.0.1", past, true, "has expired", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cert, pool := certFor(t, c.host, c.end)
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
			srv.Config.ErrorLog = log.New(io.Discard, "", 0) // the refused handshakes
			srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
			srv.StartTLS()
			defer srv.Close()
			p := newProber()
			if !c.trusted {
				pool = x509.NewCertPool()
			}
			p.tr.TLSClientConfig = &tls.Config{RootCAs: pool}
			r := p.probe(context.Background(), srv.URL, 0, false)
			if r.ok() != (c.want == "") || !strings.Contains(r.reason, c.want) {
				t.Fatalf("%q, want %q", r.reason, c.want)
			}
			if c.wantEnd && !r.certEnd.Equal(c.end) {
				t.Fatalf("certificate end %v, want %v", r.certEnd, c.end)
			}
		})
	}
}

func TestProbeConnectionErrors(t *testing.T) {
	dns := func(e net.DNSError) error { return &net.OpError{Op: "dial", Net: "tcp", Err: &e} }
	cases := []struct {
		err     error
		want    string
		noRoute bool
	}{
		{dns(net.DNSError{Err: "no such host", IsNotFound: true}), "no DNS record", false},
		{dns(net.DNSError{Err: "server misbehaving", IsTemporary: true}), "DNS server gave no answer", false},
		{dns(net.DNSError{Err: "i/o timeout", IsTimeout: true}), "DNS server gave no answer", false},
		{&net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}, "refused", false},
		{&net.OpError{Op: "dial", Err: syscall.EHOSTUNREACH}, "no route", false}, // the site's machine may be gone
		{&net.OpError{Op: "dial", Err: syscall.ENETUNREACH}, "no route", true},
		{errors.New("something new"), "the connection failed", false},
	}
	for _, c := range cases {
		p := newProber()
		p.tr.DialContext = func(context.Context, string, string) (net.Conn, error) { return nil, c.err }
		r := p.probe(context.Background(), "http://app.example.com/?key=hush", 0, false)
		if !strings.Contains(r.reason, c.want) || r.noRoute != c.noRoute {
			t.Errorf("%v: %q (no route: %v)", c.err, r.reason, r.noRoute)
		}
		if strings.Contains(r.reason, "hush") {
			t.Errorf("the reason shows the query: %q", r.reason)
		}
	}
}

// A server that does not accept a connection is told apart from a slow site: the next
// try then takes the transport that gives up sooner.
func TestProbeNoConnection(t *testing.T) {
	p := newProber()
	p.timeout = 50 * time.Millisecond
	hang := func(connects bool) func(ctx context.Context, _, _ string) (net.Conn, error) {
		return func(ctx context.Context, _, _ string) (net.Conn, error) {
			tr := httptrace.ContextClientTrace(ctx)
			tr.ConnectStart("tcp", "203.0.113.5:80")
			if connects {
				tr.ConnectDone("tcp", "203.0.113.5:80", nil)
			}
			<-ctx.Done()
			return nil, ctx.Err()
		}
	}
	p.tr.DialContext = hang(false)
	if r := p.probe(context.Background(), "http://203.0.113.5/", 0, false); !r.noConn || r.addr != "203.0.113.5" || !strings.Contains(r.reason, "did not accept a connection") {
		t.Errorf("no connection: %+v", r)
	}
	p.tr.DialContext = hang(true)
	if r := p.probe(context.Background(), "http://203.0.113.5/", 0, false); r.noConn || !strings.Contains(r.reason, "no answer within") {
		t.Errorf("connected, then nothing: %+v", r)
	}
	used := false
	p.quick.DialContext = func(context.Context, string, string) (net.Conn, error) { used = true; return nil, syscall.ECONNREFUSED }
	if p.probe(context.Background(), "http://203.0.113.5/", 0, true); !used {
		t.Error("the quick transport was not used")
	}
}

func TestCheckURL(t *testing.T) {
	good := map[string]string{
		"https://Example.com":             "https://example.com/",
		" http://example.com:80/health ":  "http://example.com/health",
		"https://example.com.:8443/a?b=c": "https://example.com:8443/a?b=c",
		"http://10.0.0.5:3000":            "http://10.0.0.5:3000/",
		"http://[2001:DB8::1]/x":          "http://[2001:db8::1]/x",
		"http://my_app:8080/":             "http://my_app:8080/",
	}
	for in, want := range good {
		if got, err := CheckURL(in); err != nil || got != want {
			t.Errorf("%q: %q %v, want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "example.com", "ftp://example.com/", "file:///etc/passwd", "gopher://example.com", "javascript:alert(1)",
		"http://", "http:///x", "http:example.com", "https://admin:hush@example.com/", "https://hush@example.com/", "http://exa mple.com/",
		"http://example.com/\r\nX-Evil: 1", "http://example.com:0/", "http://example.com:99999/", "http://example.com:x/", "http://[fe80::1%25eth0]/",
		"http://example.com/#top", "http://exam$ple.com/", "http://-a.example.com/", "http://example.com\\@evil.example/", "http://" + strings.Repeat("a", 2000) + ".com/"} {
		got, err := CheckURL(in)
		if err == nil {
			t.Errorf("%q accepted as %q", in, got)
		} else if strings.Contains(err.Error(), "hush") {
			t.Errorf("the error repeats the password: %v", err)
		}
	}
	for _, in := range []string{"example.com", "example.com:3000/x", "10.0.0.5:3000", "[2001:db8::1]:80", "my_app:8080", "ftp://example.com/"} {
		if _, err := CheckURL(in); err == nil || !strings.Contains(err.Error(), "must start with http://") {
			t.Errorf("%q: %v", in, err)
		}
	}
	for in, want := range map[string]string{"": "/", "/health?x=1": "/health?x=1", "//evil.example/": "//evil.example/", "/@evil.example": "/@evil.example"} {
		if got, err := CheckPath(in); err != nil || got != want {
			t.Errorf("path %q: %q %v", in, got, err)
		}
	}
	for _, in := range []string{"health", "@evil.example/", ".evil.example/", ":81/", "/a b", "/#x"} {
		if got, err := CheckPath(in); err == nil {
			t.Errorf("path %q accepted as %q", in, got)
		}
	}
}

func TestHistoryRing(t *testing.T) {
	h := &history{}
	start := time.Unix(1_800_000_000, 0)
	for i := range 40 * 24 * 60 { // 40 days, down in the first minute of every hour
		h.add(start.Add(time.Duration(i)*time.Minute), 60, i%60 != 0, 100*time.Millisecond)
	}
	end := start.Add(40*24*time.Hour - time.Minute).Unix()
	day := sum(h.recent[:], end/slotLen-slots+1, end/slotLen)
	if got := fmt.Sprintf("%.2f", day.pct()); got != "98.33" || day.Ms/day.N != 100 {
		t.Errorf("24 hours: %s%% %d ms", got, day.Ms/day.N)
	}
	if secs := day.OK + day.Fail; secs < 86400-slotLen || secs > 86400 {
		t.Errorf("24 hours hold %d seconds", secs)
	}
	month := sum(h.daily[:], end/dayLen-days+1, end/dayLen)
	if got := fmt.Sprintf("%.2f", month.pct()); got != "98.33" {
		t.Errorf("30 days: %s%%", got)
	}
	var back history
	unpack(back.recent[:], pack(h.recent[:]))
	unpack(back.daily[:], pack(h.daily[:]))
	if back != *h {
		t.Error("the history changed on its way through the file")
	}
	if (slot{}).pct() != -1 {
		t.Error("nothing measured must not read as 0% or 100%")
	}
}
