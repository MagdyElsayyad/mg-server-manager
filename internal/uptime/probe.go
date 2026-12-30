package uptime

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

// UserAgent is how the checks show up in a site's access log.
const UserAgent = "mg-server-gate-uptime"

const (
	probeTimeout = 10 * time.Second
	quickConnect = 5 * time.Second // to connect to a server that just failed to
	maxBody      = 64 << 10
	maxURL       = 2000
)

// result is the outcome of one try. A result without a reason is a success.
type result struct {
	began   time.Time
	at      time.Time // its end
	status  int
	took    time.Duration
	reason  string // why it counts as down, in plain words
	noRoute bool   // the core's own network had no way out
	noConn  bool   // nothing accepted the connection in time
	addr    string // the first IP that was tried
	certEnd time.Time
}

func (r result) ok() bool { return r.reason == "" }

type prober struct {
	tr      *http.Transport
	quick   *http.Transport // the same with less time to connect
	timeout time.Duration
}

func newProber() *prober {
	tr := &http.Transport{
		Proxy:                  http.ProxyFromEnvironment,
		DisableKeepAlives:      true, // every try opens its own connection, as a new visitor does
		MaxResponseHeaderBytes: 64 << 10,
	}
	quick := tr.Clone()
	quick.DialContext = (&net.Dialer{Timeout: quickConnect}).DialContext
	return &prober{timeout: probeTimeout, tr: tr, quick: quick}
}

// probe opens rawURL once. It calls the transport itself instead of an http.Client:
// a redirect is an answer and is never followed, and errors do not carry the URL,
// whose query may hold a token. quick is for a server that just did not accept a
// connection: one that works does so at once, however slow the site behind it is.
func (p *prober) probe(ctx context.Context, rawURL string, expect int, quick bool) result {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return result{reason: "its address is not valid"}
	}
	req.Header.Set("User-Agent", UserAgent)
	req.Header.Set("Accept", "*/*")
	var connected atomic.Bool
	var addr atomic.Value // string
	req = req.WithContext(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		ConnectStart: func(_, at string) {
			host, _, _ := net.SplitHostPort(at)
			addr.CompareAndSwap(nil, host)
		},
		ConnectDone: func(_, _ string, err error) {
			if err == nil {
				connected.Store(true)
			}
		},
	}))
	tr := p.tr
	if quick {
		tr = p.quick
	}
	start := time.Now()
	resp, err := tr.RoundTrip(req)
	at, _ := addr.Load().(string)
	if err != nil {
		r := result{took: time.Since(start), reason: explain(err, p.timeout), noRoute: noRoute(err), addr: at}
		if timedOut(err) && at != "" && !connected.Load() {
			r.noConn, r.reason = true, "its server did not accept a connection in time"
		}
		var ce x509.CertificateInvalidError
		if errors.As(err, &ce) && ce.Reason == x509.Expired && ce.Cert != nil {
			r.certEnd = ce.Cert.NotAfter
		}
		return r
	}
	r := result{status: resp.StatusCode, took: time.Since(start), reason: judge(resp.StatusCode, expect), addr: at}
	if resp.TLS != nil && len(resp.TLS.PeerCertificates) > 0 {
		r.certEnd = resp.TLS.PeerCertificates[0].NotAfter
	}
	// The status decided already. Taking a short page to its end only spares the site a
	// "client went away" in its log; an endless one is left after a second.
	stop := time.AfterFunc(time.Second, cancel)
	_, _ = io.CopyN(io.Discard, resp.Body, maxBody)
	stop.Stop()
	resp.Body.Close()
	return r
}

// judge says what is wrong with an HTTP status, or nothing. Without an expected status
// anything below 500 is up: a 401, 403 or 404 comes from a site that works.
func judge(status, expect int) string {
	name := strings.TrimSpace(fmt.Sprintf("HTTP %d %s", status, http.StatusText(status)))
	switch {
	case expect != 0 && status != expect:
		return fmt.Sprintf("it answered %s instead of %d", name, expect)
	case expect == 0 && status >= 500:
		return "it answered " + name
	}
	return ""
}

// noRoute reports an error of the core's own network rather than of the site.
func noRoute(err error) bool {
	return errors.Is(err, syscall.ENETUNREACH) || errors.Is(err, syscall.ENETDOWN)
}

func timedOut(err error) bool {
	var ne net.Error
	return errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout())
}

// explain turns a connection error into plain words.
func explain(err error, timeout time.Duration) string {
	var (
		dns     *net.DNSError
		name    x509.HostnameError
		invalid x509.CertificateInvalidError
		ca      x509.UnknownAuthorityError
		cert    *tls.CertificateVerificationError
		record  tls.RecordHeaderError
	)
	msg := err.Error()
	switch {
	case errors.As(err, &dns): // first: a DNS error can be a timeout too
		if dns.IsNotFound {
			return "its name has no DNS record"
		}
		return "the core's DNS server gave no answer for its name"
	case errors.As(err, &name):
		return "its certificate is for another name"
	case errors.As(err, &invalid) && invalid.Reason == x509.Expired:
		return "its certificate has expired or is not valid yet"
	case errors.As(err, &ca):
		return "its certificate is not from a trusted authority"
	case errors.As(err, &invalid), errors.As(err, &cert):
		return "its certificate is not valid"
	case errors.As(err, &record), strings.Contains(msg, "gave HTTP response to HTTPS client"):
		return "it does not speak HTTPS on this port"
	case timedOut(err):
		return fmt.Sprintf("no answer within %.0f seconds", timeout.Seconds())
	case errors.Is(err, syscall.ECONNREFUSED):
		return "the connection was refused"
	case noRoute(err), errors.Is(err, syscall.EHOSTUNREACH):
		return "the core has no route to it"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.EPIPE):
		return "it closed the connection without an answer"
	case strings.Contains(msg, "tls:"):
		return "the secure connection could not be set up"
	case strings.Contains(msg, "malformed HTTP"):
		return "its answer is not valid HTTP"
	}
	return "the connection failed"
}

// answers reports whether the core's DNS server says anything about name. "No such
// name" is an answer too: it takes a working network to get it. With public, a private
// address does not count: it may come from the server itself or the next router.
func answers(ctx context.Context, name string, public bool) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", name)
	if err != nil {
		var dns *net.DNSError
		return errors.As(err, &dns) && dns.IsNotFound
	}
	return !public || slices.ContainsFunc(ips, func(ip netip.Addr) bool {
		return ip.Unmap().IsGlobalUnicast() && !ip.Unmap().IsPrivate()
	})
}

// ---- addresses ----------------------------------------------------------------------

var (
	// nameRe is a full domain name, the only kind taken from a server's lists. It
	// leaves out wildcards, regular expressions and "_".
	nameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`)
	// hostRe also takes what people type by hand: single labels and underscores.
	hostRe = regexp.MustCompile(`^[a-z0-9_]([a-z0-9_-]{0,61}[a-z0-9_])?(\.[a-z0-9_]([a-z0-9_-]{0,61}[a-z0-9_])?)*$`)
)

// CheckURL validates an address to watch and returns it in one normal form. Its errors
// never repeat the address, which may hold a password.
func CheckURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("enter the address to check")
	}
	if len(raw) > maxURL {
		return "", fmt.Errorf("the address can be at most %d characters", maxURL)
	}
	if strings.ContainsFunc(raw, func(r rune) bool { return r <= ' ' || r == 0x7f || r == '\\' }) {
		return "", errors.New("the address cannot hold spaces, backslashes or control characters")
	}
	// Before parsing, which fails on "10.0.0.5:3000" without saying what is missing.
	if low := strings.ToLower(raw); !strings.HasPrefix(low, "http://") && !strings.HasPrefix(low, "https://") {
		return "", errors.New("the address must start with http:// or https://")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("this is not a valid address")
	}
	if u.User != nil {
		return "", errors.New("leave the user name and password out of the address")
	}
	if strings.Contains(raw, "#") {
		return "", errors.New("leave out the # and what follows it: a browser never sends that part")
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip.Zone() != "" {
			return "", errors.New("the address cannot hold an IPv6 zone")
		}
		host = ip.String()
	} else if !hostRe.MatchString(host) || len(host) > 253 {
		return "", errors.New("the address needs a valid host name or IP (write an international name in its xn-- form)")
	}
	port := u.Port()
	if port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return "", errors.New("the port must be between 1 and 65535")
		}
		port = strconv.Itoa(n)
	}
	if (u.Scheme == "http" && port == "80") || (u.Scheme == "https" && port == "443") {
		port = ""
	}
	switch {
	case port != "":
		u.Host = net.JoinHostPort(host, port)
	case strings.Contains(host, ":"):
		u.Host = "[" + host + "]"
	default:
		u.Host = host
	}
	if u.Path == "" {
		u.Path = "/"
	}
	return u.String(), nil
}

// CheckPath validates the path of a watched domain, which keeps its own host.
func CheckPath(p string) (string, error) {
	if p = strings.TrimSpace(p); p == "" {
		p = "/"
	}
	if !strings.HasPrefix(p, "/") {
		return "", errors.New("the path must start with /")
	}
	full, err := CheckURL("http://example.com" + p)
	if err != nil {
		return "", err
	}
	return strings.TrimPrefix(full, "http://example.com"), nil
}

// checkExpect validates the status that counts as up.
func checkExpect(n int) error {
	if n != 0 && (n < 200 || n > 599) {
		return errors.New("the expected status must be between 200 and 599, or empty for any below 500")
	}
	return nil
}

// target is an address without its scheme: what stays the same when a domain gets its
// certificate and moves to HTTPS.
func target(rawURL string) string {
	_, rest, _ := strings.Cut(rawURL, "://")
	return rest
}

func hostOf(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// siteOf is the host name whose site an address opens. An address with a port of its own
// opens something else on that machine, so it has none.
func siteOf(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Port() != "" {
		return ""
	}
	return u.Hostname()
}

func pathOf(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "/"
	}
	return u.RequestURI()
}

// label names a check in lists and alerts: its host and path. The query stays out of
// messages, since it may hold a key.
func label(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "?"
	}
	return u.Host + strings.TrimSuffix(u.EscapedPath(), "/")
}
