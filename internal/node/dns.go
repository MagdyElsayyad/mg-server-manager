package node

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"servergate/internal/certs"
	"servergate/internal/dns01"
	"servergate/internal/httpx"
	"servergate/internal/store"
)

const dnsProvider = "cloudflare"

// dnsLimit bounds all calls to Cloudflare for one request of the panel, however many
// names it asks about. A variable so tests need not wait.
var dnsLimit = 25 * time.Second

// CoreUser is the user the core names in its own calls. No admin can have this name: it
// holds a space.
const CoreUser = "the core"

// checkWildcards refuses wildcard names Let's Encrypt would not give a certificate for.
func checkWildcards(names []string, dns bool) error {
	for _, w := range names {
		if !strings.HasPrefix(w, "*.") {
			continue
		}
		if !dns {
			return fmt.Errorf("%s is a wildcard, which needs \"Prove ownership through DNS\": turn it on, or list the names one by one", w)
		}
		for _, n := range names {
			if label, ok := strings.CutSuffix(n, w[1:]); ok && label != "*" && !strings.Contains(label, ".") {
				return fmt.Errorf("%s is already covered by %s: remove it, or add it as a domain of its own to send it elsewhere", n, w)
			}
		}
	}
	return nil
}

// checkDNS refuses a domain whose certificate could not be issued for want of a token.
func checkDNS(st *store.State, d *store.Domain) error {
	if d.DNS && d.HTTPS && d.Enabled && st.DNS == nil {
		return errors.New("\"Prove ownership through DNS\" needs a Cloudflare API token: add one first")
	}
	return nil
}

// planCert says whether saving next over old must request a certificate, and then marks
// it as pending. That shows it is on its way, and keeps further saves from requesting it
// again while it waits for its turn. hasFiles is whether the server has a certificate for
// next's primary name.
func planCert(st *store.State, old, next *store.Domain, hasFiles bool) (bool, error) {
	c := &next.Cert
	good := hasFiles && time.Now().Before(c.NotAfter)
	// A good certificate needs no token until it is renewed.
	if !old.DNS || !good && (!old.Enabled || !old.HTTPS || c.State == "none") {
		if err := checkDNS(st, next); err != nil {
			return false, err
		}
	}
	if !next.Enabled || !next.HTTPS {
		// certs.Issue turns a waiting request away without a word, so take the mark back.
		if c.State == "pending" {
			c.State = "none"
			if good {
				c.State = "valid"
			}
		}
		return false, nil
	}
	if c.State == "pending" && old.DNS == next.DNS {
		return false, nil // the request that waits or runs covers this
	}
	if next.DNS && st.DNS == nil {
		return false, nil // it would fail, after using up an order at Let's Encrypt
	}
	// DNS was just switched on, or the token replaced: try now, not at the next renewal.
	retry := next.DNS && c.Error != ""
	if c.State != "none" && hasFiles && !retry {
		return false, nil
	}
	c.State, c.Error = "pending", ""
	return true, nil
}

// validDNS checks settings that come from a request or a backup.
func validDNS(d *store.DNSSettings) error {
	if d.Provider != dnsProvider {
		return errors.New("the DNS provider must be cloudflare")
	}
	if !dns01.ValidToken(d.Token) {
		return errors.New("that is not a Cloudflare API token: copy it again (the Global API Key does not work)")
	}
	return nil
}

// getDNS says whether a token is saved, never what it is.
func (s *Node) getDNS(w http.ResponseWriter, r *http.Request) {
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"provider": dnsProvider, "configured": s.st.Snapshot().DNS != nil})
}

// putDNS saves a token once Cloudflare accepts it for the zones of the given names.
func (s *Node) putDNS(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Token string   `json:"token"`
		Names []string `json:"names"`
	}
	if err := httpx.ReadJSON(r, &in); err != nil {
		httpx.WriteErr(w, http.StatusBadRequest, err.Error())
		return
	}
	set := &store.DNSSettings{Provider: dnsProvider, Token: strings.TrimSpace(in.Token)}
	if err := validDNS(set); err != nil {
		httpx.WriteErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// The names of the form the token is entered in, which may be half typed.
	var names []string
	for _, n := range in.Names {
		n = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(n)), ".")
		if hostRe.MatchString(strings.TrimPrefix(n, "*.")) && len(names) < 20 {
			names = append(names, n)
		}
	}
	cf := dns01.NewCloudflare(set.Token, "")
	ctx, cancel := context.WithTimeout(r.Context(), dnsLimit)
	defer cancel()
	zones, err := cf.Check(ctx, names)
	if err != nil {
		httpx.WriteErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// One token serves every domain here: say which others this one leaves out.
	missing := []string{}
	for _, d := range s.st.Snapshot().Domains {
		if d.DNS && d.HTTPS && slices.ContainsFunc(d.Names, func(n string) bool { _, err := cf.Zone(ctx, n); return err != nil }) {
			missing = append(missing, d.Primary())
		}
	}
	if err := s.st.Update(func(st *store.State) error { st.DNS = set; return nil }); err != nil {
		httpx.WriteErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"provider": dnsProvider, "configured": true, "zones": zones, "missing": missing})
}

func (s *Node) deleteDNS(w http.ResponseWriter, r *http.Request) {
	if err := s.st.Update(func(st *store.State) error { st.DNS = nil; return nil }); err != nil {
		httpx.WriteErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"provider": dnsProvider, "configured": false})
}

// dnsProbe is what "Check DNS" asks for a domain proven through DNS: whether the token
// can prove the name. Such a domain need not be reachable over HTTP, and a wildcard has
// no single address to try.
func dnsProbe(ctx context.Context, set *store.DNSSettings) func(name string) error {
	if set == nil {
		return func(string) error { return certs.ErrNoToken }
	}
	cf := dns01.NewCloudflare(set.Token, "")
	return func(name string) error {
		_, err := cf.Check(ctx, []string{name})
		return err
	}
}
