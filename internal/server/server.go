// Package server is the gate's HTTP API and embedded web UI.
package server

import (
	"context"
	"io"
	"io/fs"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"servergate/internal/auth"
	"servergate/internal/config"
	"servergate/internal/deploy"
	"servergate/internal/fleet"
	"servergate/internal/httpx"
	"servergate/internal/store"
	"servergate/internal/tgbot"
)

type Server struct {
	cfg      *config.Config
	st       *store.Store
	node     http.Handler // the core's own server
	fleet    *fleet.Manager
	apps     *deploy.Manager
	acme     http.HandlerFunc
	static   fs.FS
	uptime   uptimeChecks
	bot      *tgbot.Bot // nil until StartTelegramBot
	sessions *auth.Sessions
	limiter  *auth.Limiter
	acts     *activity
	allow    atomic.Pointer[[]netip.Prefix]
	proxies  atomic.Pointer[[]netip.Prefix] // the nginx in front of the gate
	cloud    atomic.Pointer[[]netip.Prefix] // Cloudflare's edge, used when cloudflareOn
	cfSwitch atomic.Bool                    // the switch in Settings
	hooks    *auth.Limiter                  // failed webhook signatures, by IP
	Version  string

	tfa twoFactor // two-factor sign-in: codes being checked and the set-up in progress
}

type Deps struct {
	Config  *config.Config
	Store   *store.Store
	Node    http.Handler // node API of the core's own server
	Fleet   *fleet.Manager
	ACME    http.HandlerFunc // answers Let's Encrypt HTTP-01 challenges
	Static  fs.FS
	Version string
}

func New(ctx context.Context, d Deps) *Server {
	s := &Server{
		cfg: d.Config, st: d.Store, node: d.Node, fleet: d.Fleet, acme: d.ACME,
		static: d.Static, Version: d.Version,
		sessions: auth.NewSessions(12 * time.Hour),
		limiter:  auth.NewLimiter(8, 15*time.Minute),
		hooks:    auth.NewLimiter(30, 15*time.Minute),
	}
	s.reloadAllowlist()
	s.cfSwitch.Store(d.Store.Snapshot().TrustCloudflare)
	s.acts = newActivity(ctx, d.Config.DataDir)
	s.apps = deploy.NewManager(ctx, d.Store, nodeCaller{s}, s.notifyDeploy)
	s.apps.Resume()
	go s.apps.Run(ctx)
	go func() {
		t := time.NewTicker(10 * time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.sessions.Sweep()
				s.limiter.Sweep()
				s.hooks.Sweep()
			}
		}
	}()
	return s
}

// reloadAllowlist merges GATE_ALLOWED_IPS with the list edited in the UI.
func (s *Server) reloadAllowlist() {
	list := append([]netip.Prefix(nil), s.cfg.AllowedIPs...)
	for _, v := range s.st.Snapshot().AllowedIPs {
		if p, err := config.ParsePrefix(v); err == nil {
			list = append(list, p)
		}
	}
	s.allow.Store(&list)
}

func contains(list []netip.Prefix, a netip.Addr) bool {
	for _, p := range list {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

func (s *Server) ipAllowed(a netip.Addr) bool {
	list := *s.allow.Load()
	return len(list) == 0 || contains(list, a)
}

// SetProxies replaces the addresses of the nginx in front of the gate, which are
// trusted to set X-Forwarded-For. main keeps them current as nginx is recreated.
func (s *Server) SetProxies(addrs []netip.Addr) {
	list := make([]netip.Prefix, 0, len(addrs))
	for _, a := range addrs {
		if a.IsValid() {
			a = a.Unmap()
			list = append(list, netip.PrefixFrom(a, a.BitLen()))
		}
	}
	s.proxies.Store(&list)
}

// SetCloudflare replaces the ranges of Cloudflare's edge, which main keeps current.
// Cloudflare appends the address that reached it to X-Forwarded-For, so behind it
// the gate sees the visitor rather than the edge server.
func (s *Server) SetCloudflare(list []netip.Prefix) {
	list = slices.Clone(list)
	s.cloud.Store(&list)
}

// CloudflareOn reports whether Cloudflare's edge is skipped when looking for the
// visitor: GATE_CLOUDFLARE=on forces it, otherwise the switch in Settings decides.
func (s *Server) CloudflareOn() bool { return s.cfg.Cloudflare || s.cfSwitch.Load() }

// trusted reports whether a is a proxy that may connect to the gate with an
// X-Forwarded-For that is believed: the gate's own nginx, plus what
// GATE_TRUSTED_PROXIES adds. Never whole private ranges: then anyone on the LAN, any
// container, or any local user of the published port (which arrives from the Docker
// gateway) could pick the IP the gate sees.
func (s *Server) trusted(a netip.Addr) bool {
	if contains(s.cfg.TrustedProxies, a) {
		return true
	}
	p := s.proxies.Load()
	return p != nil && contains(*p, a)
}

// trustedHop reports whether a, found in X-Forwarded-For behind a trusted proxy, is
// a proxy too: one of those, or Cloudflare's edge in front of nginx. Cloudflare is
// trusted only there, never as the connection itself, since it reaches nginx and not
// the gate's port. That is harmless when Cloudflare is not in front: its addresses
// then never appear, and a visitor reaching nginx directly is seen as itself.
func (s *Server) trustedHop(a netip.Addr, cloudflare bool) bool {
	if s.trusted(a) {
		return true
	}
	c := s.cloud.Load()
	return cloudflare && c != nil && contains(*c, a)
}

// clientIP trusts X-Forwarded-For only when the connection comes from a trusted
// proxy, and then takes the right-most address that is not one: every address left
// of it was written by the client itself.
func (s *Server) clientIP(r *http.Request) netip.Addr { return s.clientIPWith(r, s.CloudflareOn()) }

// clientIPWith is clientIP as it would be with Cloudflare trusted or not.
func (s *Server) clientIPWith(r *http.Request, cloudflare bool) netip.Addr {
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}
	}
	remote := ap.Addr().Unmap()
	if !s.trusted(remote) {
		return remote
	}
	var hops []netip.Addr
	for _, h := range r.Header.Values("X-Forwarded-For") {
		for _, part := range strings.Split(h, ",") {
			if a, err := netip.ParseAddr(strings.TrimSpace(part)); err == nil {
				hops = append(hops, a.Unmap())
			}
		}
	}
	for i := len(hops) - 1; i >= 0; i-- {
		if !s.trustedHop(hops[i], cloudflare) {
			return hops[i]
		}
	}
	return remote
}

func (s *Server) isHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	return err == nil && s.trusted(ap.Addr().Unmap()) &&
		strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok") })
	mux.HandleFunc("GET /.well-known/acme-challenge/{token}", s.acme)
	files := http.FileServerFS(s.static)
	mux.Handle("GET /", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		files.ServeHTTP(w, r)
	}))
	s.routes(mux)
	return s.wrap(s.record(mux))
}

func (s *Server) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		p := r.URL.Path
		// Webhooks come from the git host, signed with the app's secret.
		public := p == "/healthz" || strings.HasPrefix(p, "/.well-known/acme-challenge/") || strings.HasPrefix(p, "/hooks/")
		if !public && !s.ipAllowed(s.clientIP(r)) {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		if strings.HasPrefix(p, "/api/") {
			h.Set("Cache-Control", "no-store")
			// The API answers data, never pages: should anything here (an agent's
			// answer, a log) open as a document, it runs no script and loads nothing.
			h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'; sandbox")
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				// CSRF: browsers cannot add this header cross-site without a preflight
				// the gate never approves; the Origin check backs it up.
				if r.Header.Get("X-Gate") != "1" || !sameOrigin(r) {
					writeErr(w, http.StatusForbidden, "cross-site request refused")
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

func sameOrigin(r *http.Request) bool {
	o := r.Header.Get("Origin")
	if o == "" {
		return true
	}
	u, err := url.Parse(o)
	return err == nil && strings.EqualFold(u.Host, r.Host)
}

// ---- auth helpers -----------------------------------------------------------

const cookieName = "gate_session"

func (s *Server) session(r *http.Request) (auth.Session, string, bool) {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return auth.Session{}, "", false
	}
	ss, ok := s.sessions.Get(c.Value)
	return ss, c.Value, ok
}

func (s *Server) setSession(w http.ResponseWriter, r *http.Request, user string) {
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: s.sessions.Create(user), Path: "/", HttpOnly: true,
		Secure: s.isHTTPS(r), SameSite: http.SameSiteStrictMode, MaxAge: int((12 * time.Hour).Seconds())})
}

type handler func(w http.ResponseWriter, r *http.Request, u store.User)

// authed requires a signed-in user.
func (s *Server) authed(h handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ss, _, ok := s.session(r)
		if !ok {
			writeErr(w, http.StatusUnauthorized, "sign in required")
			return
		}
		snap := s.st.Snapshot()
		u := snap.User(ss.User)
		if u == nil {
			writeErr(w, http.StatusUnauthorized, "sign in required")
			return
		}
		h(w, r, *u)
	}
}

// ---- JSON helpers -----------------------------------------------------------

var (
	writeJSON = httpx.WriteJSON
	writeErr  = httpx.WriteErr
	readJSON  = httpx.ReadJSON
)
