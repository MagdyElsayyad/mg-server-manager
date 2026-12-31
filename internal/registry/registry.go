package registry

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// What can go wrong. The messages never hold an address or anything a registry sent.
var (
	ErrPrivate     = errors.New("the registry wants a sign-in")
	ErrNotFound    = errors.New("the registry does not have this tag")
	ErrUnreachable = errors.New("the registry did not answer")
	ErrInsecure    = errors.New("the registry has no HTTPS certificate the gate trusts")
	ErrAnswer      = errors.New("the registry gave an answer that cannot be used")
)

// LimitError is a registry's "too many requests".
type LimitError struct {
	Wait time.Duration // how long to leave it alone
}

func (e *LimitError) Error() string { return "the registry is limiting requests" }

// Both kinds of index come first: a tag for several platforms then answers with the
// digest of its index, which is the one Docker keeps in RepoDigests.
var manifestTypes = []string{
	"application/vnd.oci.image.index.v1+json",
	"application/vnd.docker.distribution.manifest.list.v2+json",
	"application/vnd.oci.image.manifest.v1+json",
	"application/vnd.docker.distribution.manifest.v2+json",
}

const (
	checkTimeout = 20 * time.Second // for one image, sign-in and redirects included
	maxRedirects = 3
	maxTokenBody = 64 << 10
)

type Client struct {
	hc      *http.Client
	timeout time.Duration
}

func New() *Client {
	return newClient(&http.Transport{
		Proxy:                  http.ProxyFromEnvironment,
		DialContext:            (&net.Dialer{Timeout: 8 * time.Second}).DialContext,
		TLSHandshakeTimeout:    8 * time.Second,
		ForceAttemptHTTP2:      true,
		MaxIdleConns:           8,
		IdleConnTimeout:        15 * time.Second,
		MaxResponseHeaderBytes: 64 << 10,
	}, checkTimeout)
}

func newClient(tr *http.Transport, timeout time.Duration) *Client {
	return &Client{timeout: timeout, hc: &http.Client{Transport: tr, CheckRedirect: checkRedirect}}
}

// checkRedirect follows a few redirects, but never one that leaves HTTPS. Go itself
// drops the token when the host changes.
func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) > maxRedirects || !allowed(req.URL, isLocal(via[0].URL.Hostname())) {
		return ErrAnswer
	}
	return nil
}

// allowed reports whether u may be asked: over HTTPS, or, for a registry on this
// machine, over HTTP on this machine too.
func allowed(u *url.URL, local bool) bool {
	return u.Host != "" && (u.Scheme == "https" || u.Scheme == "http" && local && isLocal(u.Hostname()))
}

// Close drops idle connections. The client can be used again.
func (c *Client) Close() { c.hc.CloseIdleConnections() }

// Digest returns the digest r's tag points to now. A HEAD request does not count as a
// pull on Docker Hub (a GET would), so there is no fall-back to GET.
func (c *Client) Digest(ctx context.Context, r Ref) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	u := url.URL{Scheme: "https", Host: r.Host, Path: "/v2/" + r.Path + "/manifests/" + r.Tag}
	if r.Host == hubName {
		u.Host = hubHost
	}
	if r.Local() {
		u.Scheme = "http"
	}
	resp, err := c.send(ctx, http.MethodHead, u.String(), "")
	if err != nil {
		return "", err
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		token, err := c.token(ctx, r, resp.Header.Values("WWW-Authenticate"))
		if err != nil {
			return "", err
		}
		if resp, err = c.send(ctx, http.MethodHead, u.String(), token); err != nil {
			return "", err
		}
		resp.Body.Close()
	}
	if err := statusError(resp); err != nil {
		return "", err
	}
	d := resp.Header.Get("Docker-Content-Digest")
	if !digRe.MatchString(d) {
		return "", ErrAnswer
	}
	return d, nil
}

func (c *Client) send(ctx context.Context, method, u, token string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, u, nil)
	if err != nil {
		return nil, ErrAnswer
	}
	req.Header.Set("User-Agent", "mg-server-gate")
	if method == http.MethodHead {
		for _, t := range manifestTypes {
			req.Header.Add("Accept", t)
		}
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		// Not wrapped: Go's error holds the whole address.
		if errors.Is(err, ErrAnswer) {
			return nil, ErrAnswer
		}
		// A private CA, a self-signed certificate, or a registry on plain HTTP.
		var cert *tls.CertificateVerificationError
		var record tls.RecordHeaderError
		if errors.As(err, &cert) || errors.As(err, &record) || errors.Is(err, http.ErrSchemeMismatch) {
			return nil, ErrInsecure
		}
		return nil, ErrUnreachable
	}
	return resp, nil
}

func statusError(resp *http.Response) error {
	switch resp.StatusCode {
	case http.StatusOK:
		return nil
	case http.StatusUnauthorized, http.StatusForbidden:
		return ErrPrivate
	case http.StatusNotFound:
		return ErrNotFound
	case http.StatusTooManyRequests:
		return &LimitError{Wait: retryAfter(resp.Header.Get("Retry-After"), time.Now())}
	}
	return fmt.Errorf("%w (HTTP %d)", ErrAnswer, resp.StatusCode)
}

// retryAfter reads a Retry-After header, in seconds or as a date. An hour without one,
// and never so short that it is useless or so long that a registry could stop checks
// for good.
func retryAfter(v string, now time.Time) time.Duration {
	d := time.Hour
	if n, err := strconv.Atoi(v); err == nil {
		d = time.Duration(min(max(n, 0), 86400)) * time.Second
	} else if t, err := http.ParseTime(v); err == nil {
		d = t.Sub(now)
	}
	return min(max(d, time.Minute), 24*time.Hour)
}

// token gets the anonymous token a registry asks for in its 401 answer. Public images
// need one on Docker Hub and GHCR too.
func (c *Client) token(ctx context.Context, r Ref, challenges []string) (string, error) {
	p := bearer(challenges)
	if p == nil {
		return "", ErrPrivate // Basic: only a user name and password would do
	}
	u, err := url.Parse(p["realm"])
	if err != nil || u.User != nil || !allowed(u, r.Local()) || !realmOK(u, r) {
		return "", ErrAnswer
	}
	q := u.Query()
	if s := p["service"]; s != "" {
		q.Set("service", s)
	}
	scopes := strings.Fields(p["scope"])
	if len(scopes) == 0 {
		scopes = []string{"repository:" + r.Path + ":pull"}
	}
	q["scope"] = scopes
	u.RawQuery = q.Encode()
	resp, err := c.send(ctx, http.MethodGet, u.String(), "")
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return "", ErrAnswer // the token address, not the image, is missing
	}
	if err := statusError(resp); err != nil {
		return "", err
	}
	var out struct {
		Token  string `json:"token"`
		Access string `json:"access_token"` // the same under its OAuth name
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxTokenBody)).Decode(&out); err != nil {
		if ctx.Err() != nil {
			return "", ErrUnreachable
		}
		return "", ErrAnswer
	}
	if out.Token == "" {
		out.Token = out.Access
	}
	if out.Token == "" || strings.ContainsFunc(out.Token, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return "", ErrAnswer
	}
	return out.Token, nil
}

// realmOK keeps a registry from sending the gate to an address on its own network: the
// token address may be on this machine or a private network only when the registry is
// that same host, or is on this machine itself. Only addresses written as IPs are known
// here; a name is not looked up.
func realmOK(u *url.URL, r Ref) bool {
	host, reg := u.Hostname(), r.Host
	if h, _, err := net.SplitHostPort(reg); err == nil {
		reg = h
	}
	if r.Local() || strings.EqualFold(host, strings.Trim(reg, "[]")) {
		return true
	}
	if strings.EqualFold(host, "localhost") {
		return false
	}
	ip := net.ParseIP(host)
	return ip == nil || !(ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsUnspecified())
}

// bearer returns the parameters of the first Bearer challenge, nil without one.
func bearer(challenges []string) map[string]string {
	for _, s := range challenges {
		scheme, rest, _ := strings.Cut(strings.TrimSpace(s), " ")
		if strings.EqualFold(scheme, "Bearer") {
			return params(rest)
		}
	}
	return nil
}

// params reads key="value" pairs. A quoted value may hold commas: a scope often does.
func params(s string) map[string]string {
	out := map[string]string{}
	for {
		s = strings.TrimLeft(s, " \t,")
		k, rest, ok := strings.Cut(s, "=")
		if !ok {
			return out
		}
		var v strings.Builder
		if strings.HasPrefix(rest, `"`) {
			i := 1
			for ; i < len(rest) && rest[i] != '"'; i++ {
				if rest[i] == '\\' && i+1 < len(rest) {
					i++
				}
				v.WriteByte(rest[i])
			}
			s = rest[min(i+1, len(rest)):]
		} else {
			i := strings.IndexByte(rest, ',')
			if i < 0 {
				i = len(rest)
			}
			v.WriteString(strings.TrimSpace(rest[:i]))
			s = rest[i:]
		}
		out[strings.ToLower(strings.TrimSpace(k))] = v.String()
	}
}
