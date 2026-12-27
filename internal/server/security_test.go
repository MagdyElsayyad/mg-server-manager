package server

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"

	"servergate/internal/cloudflare"
	"servergate/internal/config"
	"servergate/internal/store"
)

func TestClientIP(t *testing.T) {
	_, s := newTestServer(t)
	nginx := netip.MustParseAddr("172.18.0.3")
	s.SetProxies([]netip.Addr{nginx})
	cases := []struct {
		name, remote, xff, want string
	}{
		{"direct, header ignored", "203.0.113.7:5000", "198.51.100.1", "203.0.113.7"},
		// The published port is reached from the Docker gateway: not a proxy any more,
		// so a local user can no longer pick their IP.
		{"docker gateway", "172.18.0.1:5000", "198.51.100.1", "172.18.0.1"},
		{"another container", "172.18.0.9:5000", "10.0.0.5", "172.18.0.9"},
		{"through nginx", "172.18.0.3:5000", "203.0.113.7", "203.0.113.7"},
		// nginx appends the real address; whatever the client wrote before it is ignored.
		{"spoof through nginx", "172.18.0.3:5000", "10.0.0.5, 203.0.113.7", "203.0.113.7"},
		{"LAN spoof through nginx", "172.18.0.3:5000", "10.0.0.5, 192.168.1.20", "192.168.1.20"},
		{"two headers", "172.18.0.3:5000", "", "192.168.1.20"},
		{"nginx without header", "172.18.0.3:5000", "", "172.18.0.3"},
	}
	for _, c := range cases {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = c.remote
		if c.xff != "" {
			r.Header.Set("X-Forwarded-For", c.xff)
		}
		if c.name == "two headers" {
			r.Header.Add("X-Forwarded-For", "10.0.0.5")
			r.Header.Add("X-Forwarded-For", "192.168.1.20")
		}
		r.Header.Set("X-Real-IP", "10.9.9.9") // never believed
		if got := s.clientIP(r).String(); got != c.want {
			t.Errorf("%s: got %s, want %s", c.name, got, c.want)
		}
	}

	// GATE_TRUSTED_PROXIES adds proxies in front of nginx (a load balancer).
	s.cfg.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("198.51.100.0/24")}
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "172.18.0.3:5000"
	r.Header.Set("X-Forwarded-For", "1.2.3.4, 203.0.113.9, 198.51.100.20")
	if got := s.clientIP(r).String(); got != "203.0.113.9" {
		t.Fatalf("behind a load balancer: %s", got)
	}
}

// TestClientIPCloudflare: behind Cloudflare, nginx connects with X-Forwarded-For
// "<whatever the visitor wrote>, <visitor>" and appends Cloudflare's edge.
func TestClientIPCloudflare(t *testing.T) {
	_, s := newTestServer(t)
	s.SetProxies([]netip.Addr{netip.MustParseAddr("172.18.0.3")})
	get := func(remote, xff string) string {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = remote
		r.Header.Set("X-Forwarded-For", xff)
		return s.clientIP(r).String()
	}
	const viaCF = "10.0.0.5, 203.0.113.7, 162.158.10.20"
	if got := get("172.18.0.3:5000", viaCF); got != "162.158.10.20" {
		t.Fatalf("without the Cloudflare list the edge is the client: %s", got)
	}
	s.SetCloudflare(cloudflare.Builtin())
	s.cfSwitch.Store(true)
	cases := []struct{ name, remote, xff, want string }{
		{"through Cloudflare", "172.18.0.3:5000", viaCF, "203.0.113.7"},
		{"through Cloudflare, IPv6", "172.18.0.3:5000", "2001:db8::9, 2606:4700:10::1", "2001:db8::9"},
		// Cloudflare off, or bypassed: the visitor reaches nginx directly.
		{"direct to nginx", "172.18.0.3:5000", "162.158.10.20, 198.51.100.4", "198.51.100.4"},
		// An edge address connecting to the gate's port itself is not nginx: its
		// header is not believed.
		{"edge to the gate port", "162.158.10.20:5000", "10.0.0.5", "162.158.10.20"},
		{"edge as a hop without nginx", "172.18.0.9:5000", viaCF, "172.18.0.9"},
	}
	for _, c := range cases {
		if got := get(c.remote, c.xff); got != c.want {
			t.Errorf("%s: got %s, want %s", c.name, got, c.want)
		}
	}
}

func TestCloudflareDefault(t *testing.T) {
	for v, want := range map[string]bool{"": false, "on": true, "OFF": false, "0": false} {
		t.Setenv("GATE_CLOUDFLARE", v)
		c, err := config.LoadCommon()
		if err != nil || c.Cloudflare != want {
			t.Errorf("GATE_CLOUDFLARE=%q: %v %v", v, c, err)
		}
	}
	t.Setenv("GATE_CLOUDFLARE", "maybe")
	if _, err := config.LoadCommon(); err == nil {
		t.Error("GATE_CLOUDFLARE=maybe accepted")
	}
}

func TestTrustedProxiesDefault(t *testing.T) {
	t.Setenv("GATE_TRUSTED_PROXIES", "")
	c, err := config.LoadCommon()
	if err != nil {
		t.Fatal(err)
	}
	if len(c.TrustedProxies) != 0 {
		t.Fatalf("trusted by default: %v", c.TrustedProxies)
	}
}

// TestLoginLimitParallel sends many wrong passwords at once: only the limit's worth
// may be checked, the rest are refused before bcrypt runs.
func TestLoginLimitParallel(t *testing.T) {
	h, _ := newTestServer(t)
	var wg sync.WaitGroup
	var mu sync.Mutex
	codes := map[int]int{}
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(`{"username":"admin","password":"wrong-password-1"}`))
			req.Header.Set("X-Gate", "1")
			req.RemoteAddr = "203.0.113.7:1234"
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			mu.Lock()
			codes[rec.Code]++
			mu.Unlock()
		}()
	}
	wg.Wait()
	if codes[http.StatusUnauthorized] != 8 || codes[http.StatusTooManyRequests] != 22 {
		t.Fatalf("codes %v", codes)
	}
	// Another address is not affected, and a success clears the count.
	req := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(`{"username":"admin","password":"test-password-123"}`))
	req.Header.Set("X-Gate", "1")
	req.RemoteAddr = "203.0.113.8:1234"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("another address: %d", rec.Code)
	}
}

func TestAPISandboxed(t *testing.T) {
	h, _ := newTestServer(t)
	c := login(t, h)
	api := do(h, c, http.MethodGet, "/api/servers", "")
	if csp := api.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "sandbox") || !strings.Contains(csp, "default-src 'none'") {
		t.Fatalf("API CSP %q", csp)
	}
	page := do(h, nil, http.MethodGet, "/", "")
	if csp := page.Header().Get("Content-Security-Policy"); strings.Contains(csp, "sandbox") || !strings.Contains(csp, "script-src 'self'") {
		t.Fatalf("page CSP %q", csp)
	}
}

// TestHookLimit: an address that keeps sending badly signed webhooks to an app is
// refused, without blocking that app from other addresses or other apps from it.
func TestHookLimit(t *testing.T) {
	h, _ := newTestServer(t)
	c := login(t, h)
	rec := do(h, c, http.MethodPost, "/api/apps", `{"name":"site","repo":"https://github.com/o/r.git","branch":"main","auth":"none","dir":"/opt/apps/site"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("add app: %d %s", rec.Code, rec.Body)
	}
	id := between(rec.Body.String(), `"id":"`, `"`)
	hook := func(app, from string) int {
		req := httptest.NewRequest(http.MethodPost, "/hooks/"+app, strings.NewReader(`{}`))
		req.RemoteAddr = from
		req.Header.Set("X-Hub-Signature-256", "sha256=00")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	for i := 0; i < 30; i++ {
		if code := hook(id, "203.0.113.7:1"); code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: %d", i, code)
		}
	}
	if code := hook(id, "203.0.113.7:1"); code != http.StatusTooManyRequests {
		t.Fatalf("after 30 failures: %d", code)
	}
	if code := hook(id, "203.0.113.8:1"); code != http.StatusUnauthorized {
		t.Fatalf("another address: %d", code)
	}
	if code := hook("unknown12345", "203.0.113.7:1"); code != http.StatusNotFound {
		t.Fatalf("another app: %d", code)
	}

	big := httptest.NewRequest(http.MethodPost, "/hooks/"+id, strings.NewReader(strings.Repeat("x", maxHookBody+1)))
	big.RemoteAddr = "203.0.113.9:1"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, big)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body: %d", rec.Code)
	}
}

func between(s, a, b string) string {
	_, rest, _ := strings.Cut(s, a)
	v, _, _ := strings.Cut(rest, b)
	return v
}

// A saved access token follows its git host only: a changed URL can't send it elsewhere.
func TestTokenStaysWithItsHost(t *testing.T) {
	in := appInput{Name: "a", Repo: "https://github.com/o/r.git", Branch: "main", Auth: "token", Token: "t1"}
	var a store.App
	if err := in.apply(&a); err != nil {
		t.Fatal(err)
	}
	in.Token, in.Repo = "", "https://github.com/o/other.git"
	if err := in.apply(&a); err != nil || a.Token != "t1" {
		t.Fatalf("same host keeps the token: %q %v", a.Token, err)
	}
	in.Repo = "https://git.example.com/o/r.git"
	if err := in.apply(&a); err == nil || a.Token != "" {
		t.Fatalf("another host got the token: %q %v", a.Token, err)
	}
}

// The Settings switch changes which address the gate sees, is saved, and refuses a
// change that would lock the caller out.
func TestCloudflareSwitch(t *testing.T) {
	h, s := newTestServer(t)
	s.SetProxies([]netip.Addr{netip.MustParseAddr("127.0.0.1")})
	s.SetCloudflare(cloudflare.Builtin())
	login := do(h, nil, http.MethodPost, "/api/login", `{"username":"admin","password":"test-password-123"}`)
	if login.Code != http.StatusOK {
		t.Fatalf("login: %d %s", login.Code, login.Body)
	}
	c := login.Result().Cookies()[0]
	put := func(body string) int {
		r := httptest.NewRequest(http.MethodPut, "/api/security/cloudflare", strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:1234"
		r.AddCookie(c)
		r.Header.Set("X-Gate", "1")
		r.Header.Set("X-Forwarded-For", "203.0.113.7, 162.158.10.20")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec.Code
	}
	if s.CloudflareOn() {
		t.Fatal("on by default")
	}
	if code := put(`{"enabled":true}`); code != http.StatusOK || !s.CloudflareOn() || !s.st.Snapshot().TrustCloudflare {
		t.Fatalf("turning on: %d", code)
	}
	// Only the real visitor is allowed: turning the switch off would hide it.
	_ = s.st.Update(func(st *store.State) error { st.AllowedIPs = []string{"203.0.113.7"}; return nil })
	s.reloadAllowlist()
	if code := put(`{"enabled":false}`); code != http.StatusBadRequest || !s.CloudflareOn() {
		t.Fatalf("locking out: %d", code)
	}
}
