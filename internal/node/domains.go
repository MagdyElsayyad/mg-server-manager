package node

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"time"

	"servergate/internal/auth"
	"servergate/internal/config"
	"servergate/internal/httpx"
	"servergate/internal/store"
)

var (
	hostRe  = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`)
	labelRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
)

type domainInput struct {
	Names      []string `json:"names"`
	TargetKind string   `json:"targetKind"`
	TargetHost string   `json:"targetHost"`
	TargetPort int      `json:"targetPort"`
	TargetTLS  bool     `json:"targetTLS"`
	HTTPS      bool     `json:"https"`
	ForceHTTPS bool     `json:"forceHTTPS"`
	WebSockets bool     `json:"websockets"`
	MaxBodyMB  int      `json:"maxBodyMB"`
	RateLimit  int      `json:"rateLimit"`
	AllowIPs   []string `json:"allowIPs"`
	Extra      string   `json:"extra"`
	DNS        *bool    `json:"dns"` // left out by a core from before this setting: keep what is there
	Enabled    *bool    `json:"enabled"`
}

// normalise validates the input and fills d. Everything that ends up in an nginx
// file is checked against a strict pattern, so input cannot inject directives (the
// Extra field is the deliberate exception and is still checked by nginx -t).
func (in *domainInput) normalise(d *store.Domain) error {
	var names []string
	for _, n := range in.Names {
		n = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(n)), ".")
		if n == "" {
			continue
		}
		if !hostRe.MatchString(strings.TrimPrefix(n, "*.")) || len(n) > 253 {
			return fmt.Errorf("%q is not a valid domain name (a wildcard looks like *.example.com)", n)
		}
		if !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		return errors.New("add at least one domain name")
	}
	if len(names) > 20 {
		return errors.New("at most 20 names per domain")
	}
	if in.DNS != nil {
		d.DNS = *in.DNS
	}
	if err := checkWildcards(names, d.DNS); err != nil {
		return err
	}
	if in.TargetPort < 1 || in.TargetPort > 65535 {
		return errors.New("port must be between 1 and 65535")
	}
	host := strings.TrimSpace(in.TargetHost)
	switch in.TargetKind {
	case "container":
		if !idRe.MatchString(host) {
			return errors.New("choose a container")
		}
	case "host":
		host = ""
	case "address":
		h := strings.ToLower(host)
		// An IPv6 zone (fe80::1%eth0) may hold any character, ";" and "}" included,
		// and would go into the vhost as it is: refuse it.
		a, err := netip.ParseAddr(h)
		if (err != nil || a.Zone() != "") && !hostRe.MatchString(h) && !labelRe.MatchString(h) {
			return fmt.Errorf("%q is not a valid IP or host name", host)
		}
		host = h
	default:
		return errors.New("target must be container, host or address")
	}
	var allow []string
	for _, a := range in.AllowIPs {
		a = strings.TrimSpace(a)
		if a == "" {
			continue
		}
		p, err := config.ParsePrefix(a)
		if err != nil {
			return err
		}
		allow = append(allow, p.String())
	}
	if in.MaxBodyMB < 0 || in.MaxBodyMB > 10240 {
		return errors.New("max body size must be 0-10240 MB")
	}
	if in.RateLimit < 0 || in.RateLimit > 10000 {
		return errors.New("rate limit must be 0-10000 requests per second")
	}
	if len(in.Extra) > 4000 {
		return errors.New("extra directives are limited to 4000 characters")
	}
	if err := checkExtra(in.Extra); err != nil {
		return err
	}
	d.Names, d.TargetKind, d.TargetHost, d.TargetPort, d.TargetTLS = names, in.TargetKind, host, in.TargetPort, in.TargetTLS
	d.HTTPS, d.ForceHTTPS, d.WebSockets, d.MaxBodyMB, d.AllowIPs = in.HTTPS, in.ForceHTTPS && in.HTTPS, in.WebSockets, in.MaxBodyMB, allow
	d.RateLimit = in.RateLimit
	d.Extra = strings.TrimSpace(in.Extra)
	if in.Enabled != nil {
		d.Enabled = *in.Enabled
	}
	return nil
}

// checkExtra keeps extra directives inside the location they are written into. They
// may hold blocks of their own (if, nested location), but may not close the location
// or server around them, nor leave a quote open, which would swallow the lines the
// gate writes after them: either would let them add a server of their own, for
// example one serving the certificate folder.
//
// It follows the states of nginx's own tokenizer (ngx_conf_read_token) exactly, since
// any difference is a way past it: "#" and quotes count only where a token starts
// (inside a word they are ordinary, so `a#  }` does close the block), a backslash
// escapes the next character anywhere, "}" inside a word is part of the word, and
// "{" right after "$" belongs to a ${variable}.
func checkExtra(s string) error {
	depth := 0
	lastSpace := true // between tokens
	var dq, sq, esc, comment, variable, needSpace bool
	space := func(c byte) bool { return c == ' ' || c == '\t' || c == '\r' || c == '\n' }
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case comment:
			comment = c != '\n'
			continue
		case esc:
			esc = false
			continue
		case needSpace: // right after a closing quote
			switch {
			case space(c) || c == ';':
			case c == '{':
				depth++
			default:
				return errors.New("extra directives: put a space or ; after a quoted string")
			}
			needSpace, lastSpace = false, true
			continue
		}
		if lastSpace {
			switch c {
			case ' ', '\t', '\r', '\n', ';':
			case '{':
				depth++
			case '}':
				if depth--; depth < 0 {
					return errors.New("extra directives cannot close the location they are in: remove the extra }")
				}
			case '#':
				comment = true
			case '\\':
				esc, lastSpace = true, false
			case '"':
				dq, lastSpace = true, false
			case '\'':
				sq, lastSpace = true, false
			case '$':
				variable, lastSpace = true, false
			default:
				lastSpace = false
			}
			continue
		}
		// inside a token
		if c == '{' && variable {
			continue
		}
		variable = false
		switch {
		case c == '\\':
			esc = true
		case c == '$':
			variable = true
		case dq:
			if c == '"' {
				dq, needSpace = false, true
			}
		case sq:
			if c == '\'' {
				sq, needSpace = false, true
			}
		case space(c) || c == ';':
			lastSpace = true
		case c == '{':
			lastSpace = true
			depth++
		}
	}
	if dq || sq {
		return errors.New("extra directives: a quote is never closed")
	}
	if depth != 0 {
		return errors.New("extra directives: a { is never closed")
	}
	return nil
}

func checkUnique(st *store.State, d *store.Domain) error {
	for _, o := range st.Domains {
		if o.ID == d.ID {
			continue
		}
		for _, n := range d.Names {
			if slices.Contains(o.Names, n) {
				return fmt.Errorf("%s is already used by the domain %s", n, o.Primary())
			}
		}
	}
	return nil
}

func (s *Node) applyNginx(ctx context.Context) error {
	return s.ng.Apply(ctx, s.st.Snapshot().Domains)
}

func (s *Node) getDomains(w http.ResponseWriter, r *http.Request) {
	ds := s.st.Snapshot().Domains
	if ds == nil {
		ds = []store.Domain{}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"domains": ds, "acmeStaging": strings.Contains(s.cfg.ACMEDirectory, "staging")})
}

func (s *Node) issueLater(id string) {
	go func() {
		if err := s.certs.Issue(s.bg, id, false); err != nil {
			log.Printf("certs: %s: %v", id, err)
		}
	}()
}

func (s *Node) postDomain(w http.ResponseWriter, r *http.Request) {
	var in domainInput
	if err := httpx.ReadJSON(r, &in); err != nil {
		httpx.WriteErr(w, http.StatusBadRequest, err.Error())
		return
	}
	now := time.Now()
	d := store.Domain{ID: auth.RandomToken(9), Enabled: true, Created: now, Updated: now, Cert: store.CertStatus{State: "none"}}
	if err := in.normalise(&d); err != nil {
		httpx.WriteErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.ng.CheckTarget(r.Context(), d); err != nil {
		httpx.WriteFail(w, err)
		return
	}
	if err := s.st.Update(func(st *store.State) error {
		if err := checkUnique(st, &d); err != nil {
			return err
		}
		if err := checkDNS(st, &d); err != nil {
			return err
		}
		if d.HTTPS && d.Enabled {
			d.Cert.State = "pending" // it may have to wait for another certificate, see planCert
		}
		st.Domains = append(st.Domains, d)
		return nil
	}); err != nil {
		httpx.WriteErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.applyNginx(r.Context()); err != nil {
		_ = s.st.Update(func(st *store.State) error {
			st.Domains = slices.DeleteFunc(st.Domains, func(x store.Domain) bool { return x.ID == d.ID })
			return nil
		})
		httpx.WriteFail(w, err)
		return
	}
	if d.HTTPS && d.Enabled {
		s.issueLater(d.ID)
	}
	httpx.WriteJSON(w, http.StatusCreated, d)
}

func (s *Node) putDomain(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var in domainInput
	if err := httpx.ReadJSON(r, &in); err != nil {
		httpx.WriteErr(w, http.StatusBadRequest, err.Error())
		return
	}
	var old, next store.Domain
	var issue bool
	if err := s.st.Update(func(st *store.State) error {
		d := st.Domain(id)
		if d == nil {
			return errors.New("domain not found")
		}
		old = *d
		next = *d
		if err := in.normalise(&next); err != nil {
			return err
		}
		if err := checkUnique(st, &next); err != nil {
			return err
		}
		if !slices.Equal(old.Names, next.Names) {
			next.Cert = store.CertStatus{State: "none"} // the old certificate does not cover the new names
		}
		var err error
		if issue, err = planCert(st, &old, &next, s.ng.HasCert(next.Primary())); err != nil {
			return err
		}
		next.Updated = time.Now()
		*d = next
		return nil
	}); err != nil {
		httpx.WriteErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.ng.CheckTarget(r.Context(), next); err != nil {
		_ = s.st.Update(func(st *store.State) error {
			if d := st.Domain(id); d != nil {
				*d = old
			}
			return nil
		})
		httpx.WriteFail(w, err)
		return
	}
	if err := s.applyNginx(r.Context()); err != nil {
		_ = s.st.Update(func(st *store.State) error {
			if d := st.Domain(id); d != nil {
				*d = old
			}
			return nil
		})
		httpx.WriteFail(w, err)
		return
	}
	if old.Primary() != next.Primary() {
		s.certs.RemoveFiles(old.Primary())
	}
	if issue {
		s.issueLater(id)
	}
	httpx.WriteJSON(w, http.StatusOK, next)
}

func (s *Node) deleteDomain(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var old store.Domain
	idx := -1
	if err := s.st.Update(func(st *store.State) error {
		idx = slices.IndexFunc(st.Domains, func(x store.Domain) bool { return x.ID == id })
		if idx < 0 {
			return errors.New("domain not found")
		}
		old = st.Domains[idx]
		st.Domains = slices.Delete(st.Domains, idx, idx+1)
		return nil
	}); err != nil {
		httpx.WriteErr(w, http.StatusNotFound, err.Error())
		return
	}
	if err := s.applyNginx(r.Context()); err != nil {
		_ = s.st.Update(func(st *store.State) error {
			st.Domains = slices.Insert(st.Domains, min(idx, len(st.Domains)), old)
			return nil
		})
		httpx.WriteFail(w, err)
		return
	}
	s.certs.RemoveFiles(old.Primary())
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Node) postCert(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var in struct {
		SkipProbe bool `json:"skipProbe"`
	}
	_ = httpx.ReadJSON(r, &in)
	snap := s.st.Snapshot()
	d := snap.Domain(id)
	if d == nil {
		httpx.WriteErr(w, http.StatusNotFound, "domain not found")
		return
	}
	if !d.Enabled || !d.HTTPS {
		httpx.WriteErr(w, http.StatusBadRequest, "enable the domain and HTTPS first")
		return
	}
	go func() {
		if err := s.certs.Issue(s.bg, id, in.SkipProbe); err != nil {
			log.Printf("certs: %s: %v", d.Primary(), err)
		}
	}()
	httpx.WriteJSON(w, http.StatusAccepted, map[string]any{"ok": true})
}

// postProbe checks each name reaches this server, without touching Let's Encrypt.
func (s *Node) postProbe(w http.ResponseWriter, r *http.Request) {
	snap := s.st.Snapshot()
	d := snap.Domain(r.PathValue("id"))
	if d == nil {
		httpx.WriteErr(w, http.StatusNotFound, "domain not found")
		return
	}
	type result struct {
		Name  string `json:"name"`
		OK    bool   `json:"ok"`
		Error string `json:"error,omitempty"`
	}
	out := []result{}
	probe := func(n string) error { return s.certs.Probe(r.Context(), n) }
	if d.DNS {
		ctx, cancel := context.WithTimeout(r.Context(), dnsLimit)
		defer cancel()
		probe = dnsProbe(ctx, snap.DNS)
	}
	for _, n := range d.Names {
		res := result{Name: n, OK: true}
		if err := probe(n); err != nil {
			res.OK, res.Error = false, err.Error()
		}
		out = append(out, res)
	}
	httpx.WriteJSON(w, http.StatusOK, out)
}

func (s *Node) postConflicts(w http.ResponseWriter, r *http.Request) {
	var in struct{ Names []string }
	if err := httpx.ReadJSON(r, &in); err != nil {
		httpx.WriteErr(w, http.StatusBadRequest, err.Error())
		return
	}
	c, err := s.ng.Conflicts(r.Context(), in.Names)
	if err != nil {
		httpx.WriteFail(w, err)
		return
	}
	if c == nil {
		c = []string{}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"conflicts": c})
}
