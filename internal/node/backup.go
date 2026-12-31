package node

import (
	"fmt"
	"net/http"
	"regexp"
	"time"

	"servergate/internal/auth"
	"servergate/internal/docker"
	"servergate/internal/httpx"
	"servergate/internal/store"
)

// NodeBackup is what a server keeps for itself that a backup carries: its domains and
// the DNS token some of them are proven with. Its alert thresholds come from the core,
// and its certificates are issued again.
type NodeBackup struct {
	Domains []store.Domain `json:"domains"`

	DNS *store.DNSSettings `json:"dns,omitempty"`
}

func (s *Node) getBackup(w http.ResponseWriter, r *http.Request) {
	snap := s.st.Snapshot()
	ds := snap.Domains
	if ds == nil {
		ds = []store.Domain{}
	}
	out := NodeBackup{Domains: ds}
	// The token goes only to the core, which encrypts it into a backup file, never to a
	// signed-in browser that opens this address.
	if user(r) == CoreUser {
		out.DNS = snap.DNS
	}
	httpx.WriteJSON(w, http.StatusOK, out)
}

var domainIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// restoredDomains checks every domain of a backup the way the domain form does, so a
// hand-edited file cannot write anything into nginx that the form would refuse.
func restoredDomains(in []store.Domain) ([]store.Domain, error) {
	st := &store.State{Domains: []store.Domain{}}
	now := time.Now()
	for i, b := range in {
		enabled, dns := b.Enabled, b.DNS
		di := domainInput{Names: b.Names, TargetKind: b.TargetKind, TargetHost: b.TargetHost, TargetPort: b.TargetPort,
			TargetTLS: b.TargetTLS, HTTPS: b.HTTPS, ForceHTTPS: b.ForceHTTPS, WebSockets: b.WebSockets,
			MaxBodyMB: b.MaxBodyMB, RateLimit: b.RateLimit, AllowIPs: b.AllowIPs, Extra: b.Extra, DNS: &dns, Enabled: &enabled}
		d := store.Domain{ID: b.ID, Created: b.Created, Updated: now, Cert: b.Cert}
		if !domainIDRe.MatchString(d.ID) || st.Domain(d.ID) != nil {
			d.ID = auth.RandomToken(9)
		}
		if d.Created.IsZero() {
			d.Created = now
		}
		if err := di.normalise(&d); err != nil {
			name := ""
			if len(b.Names) > 0 {
				name = " (" + b.Names[0] + ")"
			}
			return nil, fmt.Errorf("domain %d%s: %w", i+1, name, err)
		}
		if err := checkUnique(st, &d); err != nil {
			return nil, err
		}
		st.Domains = append(st.Domains, d)
	}
	return st.Domains, nil
}

// putBackup replaces every domain with the backup's, then lets nginx check the result.
// If nginx refuses it, the domains from before stay.
func (s *Node) putBackup(w http.ResponseWriter, r *http.Request) {
	var in NodeBackup
	if err := httpx.ReadJSON(r, &in); err != nil {
		httpx.WriteErr(w, http.StatusBadRequest, err.Error())
		return
	}
	next, err := restoredDomains(in.Domains)
	if err != nil {
		httpx.WriteErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if in.DNS != nil {
		if err := validDNS(in.DNS); err != nil {
			httpx.WriteErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	// A container that is not on this server yet (a fresh server whose apps are not
	// deployed yet) would make nginx refuse everything: keep its domain, switched off.
	disabled := []string{}
	for i := range next {
		d := &next[i]
		if d.Enabled && d.TargetKind == "container" {
			if _, err := s.dc.Inspect(r.Context(), d.TargetHost); docker.IsNotFound(err) {
				d.Enabled = false
				disabled = append(disabled, d.Primary())
			}
		}
		// A certificate counts only if this server holds its files.
		if !d.HTTPS || !s.ng.HasCert(d.Primary()) {
			d.Cert = store.CertStatus{State: "none"}
		} else if d.Cert.State != "valid" {
			d.Cert.State, d.Cert.Error = "valid", ""
		}
	}
	var old []store.Domain
	var oldDNS *store.DNSSettings
	if err := s.st.Update(func(st *store.State) error {
		old, st.Domains = st.Domains, next
		oldDNS = st.DNS
		if in.DNS != nil { // a backup without a token leaves the one that is here
			st.DNS = in.DNS
		}
		return nil
	}); err != nil {
		httpx.WriteErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := s.applyNginx(r.Context()); err != nil {
		// nginx keeps its previous files (see nginx.Apply): put the matching domains back.
		_ = s.st.Update(func(st *store.State) error { st.Domains, st.DNS = old, oldDNS; return nil })
		httpx.WriteFail(w, err)
		return
	}
	for _, d := range next {
		if d.Enabled && d.HTTPS && d.Cert.State == "none" {
			s.issueLater(d.ID)
		}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "domains": len(next), "disabled": disabled})
}
