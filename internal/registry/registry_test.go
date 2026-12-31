package registry

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

var (
	indexDig  = "sha256:" + strings.Repeat("1", 64)
	singleDig = "sha256:" + strings.Repeat("2", 64)
)

// fake is a client whose every connection ends at handler, whatever host it asks for:
// over TLS for https, plain for http.
func fake(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	secure, plain := httptest.NewTLSServer(handler), httptest.NewServer(handler)
	t.Cleanup(secure.Close)
	t.Cleanup(plain.Close)
	pool := x509.NewCertPool()
	pool.AddCert(secure.Certificate())
	dial := func(addr string) func(context.Context, string, string) (net.Conn, error) {
		return func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
		}
	}
	toTLS := dial(secure.Listener.Addr().String())
	tr := &http.Transport{
		DialContext: dial(plain.Listener.Addr().String()),
		DialTLSContext: func(ctx context.Context, n, a string) (net.Conn, error) {
			c, err := toTLS(ctx, n, a)
			if err != nil {
				return nil, err
			}
			// The test certificate is for example.com, whichever name is asked for.
			tc := tls.Client(c, &tls.Config{RootCAs: pool, ServerName: "example.com"})
			return tc, tc.HandshakeContext(ctx)
		},
	}
	t.Cleanup(tr.CloseIdleConnections)
	return newClient(tr, 5*time.Second)
}

func mustParse(t *testing.T, s string) Ref {
	t.Helper()
	r, err := Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// TestTokenFlow: the Docker Hub way, a 401 with a challenge, a token, the same HEAD again.
func TestTokenFlow(t *testing.T) {
	var calls []string
	c := fake(t, func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.Host+r.URL.Path)
		switch r.Host {
		case "registry-1.docker.io":
			if r.TLS == nil {
				t.Error("asked over plain HTTP")
			}
			if r.Header.Get("Authorization") != "Bearer tok" {
				w.Header().Set("WWW-Authenticate", `Bearer realm="https://auth.example.com/token?a=b",service="reg, one",scope="repository:library/nginx:pull"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Docker-Content-Digest", indexDig)
		case "auth.example.com":
			q := r.URL.Query()
			if q.Get("a") != "b" || q.Get("service") != "reg, one" || q.Get("scope") != "repository:library/nginx:pull" {
				t.Errorf("token query: %v", q)
			}
			if r.Header.Get("Authorization") != "" {
				t.Error("the token request must be anonymous")
			}
			fmt.Fprint(w, `{"access_token":"tok"}`)
		}
	})
	d, err := c.Digest(context.Background(), mustParse(t, "nginx:1.27"))
	if err != nil || d != indexDig {
		t.Fatalf("%q, %v", d, err)
	}
	want := []string{"HEAD registry-1.docker.io/v2/library/nginx/manifests/1.27", "GET auth.example.com/token",
		"HEAD registry-1.docker.io/v2/library/nginx/manifests/1.27"}
	if !slices.Equal(calls, want) {
		t.Errorf("calls %q\nwant %q", calls, want)
	}
}

// TestAsksForTheIndex: a registry that has both answers with the index's digest only to
// a client that accepts one, and with a single manifest's for a plain image.
func TestAsksForTheIndex(t *testing.T) {
	c := fake(t, func(w http.ResponseWriter, r *http.Request) {
		accept := strings.Join(r.Header.Values("Accept"), ",")
		d := singleDig
		if strings.Contains(r.URL.Path, "/multi/") && strings.Contains(accept, "image.index.v1") && strings.Contains(accept, "manifest.list.v2") {
			d = indexDig
		}
		if !strings.Contains(accept, "oci.image.manifest.v1") || !strings.Contains(accept, "distribution.manifest.v2") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Docker-Content-Digest", d)
	})
	for ref, want := range map[string]string{"registry.example.com/multi": indexDig, "registry.example.com/single": singleDig} {
		if d, err := c.Digest(context.Background(), mustParse(t, ref)); err != nil || d != want {
			t.Errorf("%s: %q, %v; want %q", ref, d, err, want)
		}
	}
}

func TestDigestErrors(t *testing.T) {
	challenge := func(realm string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/v2/") {
				w.Header().Set("WWW-Authenticate", `Bearer realm="`+realm+`"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			switch r.URL.Path {
			case "/ok":
				fmt.Fprint(w, `{"token":"secret-token"}`)
			case "/denied":
				w.WriteHeader(http.StatusForbidden)
			case "/limited":
				w.WriteHeader(http.StatusTooManyRequests)
			case "/empty":
				fmt.Fprint(w, `{}`)
			case "/header":
				fmt.Fprint(w, `{"token":"a\r\nX-Evil: 1"}`)
			case "/huge":
				fmt.Fprint(w, `{"token":"`+strings.Repeat("a", maxTokenBody)+`"}`)
			default:
				http.NotFound(w, r)
			}
		}
	}
	status := func(code int) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(code) }
	}
	for name, tc := range map[string]struct {
		h    http.HandlerFunc
		want error
	}{
		"still 401 with a token": {challenge("https://auth.example.com/ok"), ErrPrivate},
		"token denied":           {challenge("https://auth.example.com/denied"), ErrPrivate},
		"token address missing":  {challenge("https://auth.example.com/nope"), ErrAnswer},
		"empty token":            {challenge("https://auth.example.com/empty"), ErrAnswer},
		"token with a new line":  {challenge("https://auth.example.com/header"), ErrAnswer},
		"token too large":        {challenge("https://auth.example.com/huge"), ErrAnswer},
		"realm over http":        {challenge("http://auth.example.com/ok"), ErrAnswer},
		"realm on localhost":     {challenge("http://localhost/ok"), ErrAnswer},
		"realm is no address":    {challenge("file:///etc/passwd"), ErrAnswer},
		"realm with a password":  {challenge("https://a:b@auth.example.com/ok"), ErrAnswer},
		"403":                    {status(403), ErrPrivate},
		"404":                    {status(404), ErrNotFound},
		"500":                    {status(500), ErrAnswer},
		"no digest":              {status(200), ErrAnswer},
		"basic auth": {func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("WWW-Authenticate", `Basic realm="x"`)
			w.WriteHeader(401)
		}, ErrPrivate},
		"bad digest": {func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Docker-Content-Digest", "sha256:<b>")
		}, ErrAnswer},
		"redirect to http": {func(w http.ResponseWriter, r *http.Request) {
			if r.TLS == nil {
				t.Error("followed a redirect to plain HTTP")
			}
			http.Redirect(w, r, "http://registry.example.com/x", http.StatusFound)
		}, ErrAnswer},
		"redirect loop": {func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, r.URL.Path, http.StatusFound)
		}, ErrAnswer},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := fake(t, tc.h).Digest(context.Background(), mustParse(t, "registry.example.com/team/app"))
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if s := err.Error(); strings.Contains(s, "example.com") || strings.Contains(s, "secret") {
				t.Errorf("the message says too much: %s", s)
			}
		})
	}
	_, err := fake(t, challenge("https://auth.example.com/limited")).Digest(context.Background(), mustParse(t, "nginx"))
	if limit := (*LimitError)(nil); !errors.As(err, &limit) {
		t.Errorf("a limited token server: %v", err)
	}
}

// TestRedirect: an HTTPS redirect works, and the token stays with the registry.
func TestRedirect(t *testing.T) {
	c := fake(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token":
			fmt.Fprint(w, `{"token":"tok"}`)
		case r.Host == "other.example.org":
			if r.Method != http.MethodHead || r.Header.Get("Authorization") != "" {
				t.Errorf("%s with token %q", r.Method, r.Header.Get("Authorization"))
			}
			w.Header().Set("Docker-Content-Digest", singleDig)
		case r.Header.Get("Authorization") == "":
			w.Header().Set("WWW-Authenticate", `Bearer realm="https://registry.example.com/token"`)
			w.WriteHeader(http.StatusUnauthorized)
		default:
			http.Redirect(w, r, "https://other.example.org/m", http.StatusTemporaryRedirect)
		}
	})
	if d, err := c.Digest(context.Background(), mustParse(t, "registry.example.com/app")); err != nil || d != singleDig {
		t.Errorf("%q, %v", d, err)
	}
}

func TestLocalhostOverHTTP(t *testing.T) {
	c := fake(t, func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil {
			t.Error("asked over TLS")
		}
		w.Header().Set("Docker-Content-Digest", singleDig)
	})
	if d, err := c.Digest(context.Background(), mustParse(t, "localhost:5000/app")); err != nil || d != singleDig {
		t.Errorf("%q, %v", d, err)
	}
}

func TestSlowRegistry(t *testing.T) {
	done := make(chan struct{})
	c := fake(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-done:
		case <-r.Context().Done():
		}
	})
	defer close(done)
	c.timeout = 50 * time.Millisecond
	if _, err := c.Digest(context.Background(), mustParse(t, "nginx")); !errors.Is(err, ErrUnreachable) {
		t.Errorf("got %v", err)
	}
}

// TestNotTrusted: a registry with a certificate of its own, or on plain HTTP, did answer.
func TestNotTrusted(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Header().Set("Docker-Content-Digest", singleDig) })
	secure, plain := httptest.NewUnstartedServer(ok), httptest.NewServer(ok)
	secure.Config.ErrorLog = log.New(io.Discard, "", 0) // it reports the refused handshake
	secure.StartTLS()
	defer secure.Close()
	defer plain.Close()
	for name, srv := range map[string]*httptest.Server{"own certificate": secure, "plain HTTP": plain} {
		c := newClient(&http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", srv.Listener.Addr().String())
		}}, 5*time.Second)
		_, err := c.Digest(context.Background(), mustParse(t, "10.0.0.5:5000/app"))
		c.Close()
		if !errors.Is(err, ErrInsecure) || strings.Contains(err.Error(), "10.0.0.5") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestRetryAfter(t *testing.T) {
	now := time.Date(2030, 1, 2, 3, 0, 0, 0, time.UTC)
	for in, want := range map[string]time.Duration{
		"": time.Hour, "soon": time.Hour, "600": 10 * time.Minute, "0": time.Minute, "-5": time.Minute,
		"99999999999": 24 * time.Hour, "Wed, 02 Jan 2030 05:00:00 GMT": 2 * time.Hour,
		"Wed, 02 Jan 2030 01:00:00 GMT": time.Minute, "Sat, 02 Jan 2040 01:00:00 GMT": 24 * time.Hour,
	} {
		if got := retryAfter(in, now); got != want {
			t.Errorf("retryAfter(%q) = %s, want %s", in, got, want)
		}
	}
}

// TestRealmOnAPrivateAddress: a registry on the internet cannot send the gate to an
// address of the server's own network for its token; one on that network can.
func TestRealmOnAPrivateAddress(t *testing.T) {
	for _, tc := range []struct {
		image, realm string
		ok           bool
	}{
		{"ghcr.io/a/b:1", "https://10.0.0.5/token", false},
		{"ghcr.io/a/b:1", "https://169.254.169.254/token", false},
		{"ghcr.io/a/b:1", "https://127.0.0.1/token", false},
		{"ghcr.io/a/b:1", "https://localhost/token", false},
		{"ghcr.io/a/b:1", "https://[fd00::1]/token", false},
		{"ghcr.io/a/b:1", "https://ghcr.io/token", true},
		{"ghcr.io/a/b:1", "https://auth.example.com/token", true},
		{"10.0.0.5:5000/a/b:1", "https://10.0.0.5/token", true},
	} {
		var asked []string
		c := fake(t, func(w http.ResponseWriter, r *http.Request) {
			asked = append(asked, r.Host)
			if r.URL.Path == "/token" {
				fmt.Fprint(w, `{"token":"tok"}`)
				return
			}
			if r.Header.Get("Authorization") == "" {
				w.Header().Set("WWW-Authenticate", `Bearer realm="`+tc.realm+`"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Docker-Content-Digest", indexDig)
		})
		_, err := c.Digest(context.Background(), mustParse(t, tc.image))
		if tc.ok && err != nil {
			t.Errorf("%s with %s: %v", tc.image, tc.realm, err)
		}
		if !tc.ok && (!errors.Is(err, ErrAnswer) || len(asked) != 1) {
			t.Errorf("%s with %s: %v after %q, want ErrAnswer and no token request", tc.image, tc.realm, err, asked)
		}
	}
}
