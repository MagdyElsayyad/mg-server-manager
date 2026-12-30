// Package certs issues and renews Let's Encrypt certificates with the HTTP-01
// challenge, or with DNS-01 for the domains that ask for it (see dns.go). For HTTP-01,
// nginx forwards /.well-known/acme-challenge/ to the gate, which answers from memory, so no shared webroot or certbot container is needed.
package certs

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/acme"

	"servergate/internal/auth"
	"servergate/internal/config"
	"servergate/internal/store"
)

type Manager struct {
	cfg    *config.Config
	st     *store.Store
	apply  func(context.Context) error
	paths  func(primary string) (string, string)
	mu     sync.Mutex // one issuance at a time
	tokens sync.Map   // challenge token -> key authorization
}

func New(cfg *config.Config, st *store.Store, apply func(context.Context) error,
	paths func(string) (string, string)) *Manager {
	return &Manager{cfg: cfg, st: st, apply: apply, paths: paths}
}

// HandleChallenge serves /.well-known/acme-challenge/{token}.
func (m *Manager) HandleChallenge(w http.ResponseWriter, r *http.Request) {
	tok := r.PathValue("token")
	v, ok := m.tokens.Load(tok)
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/plain")
	io.WriteString(w, v.(string))
}

// Probe checks that http://name/ reaches this gate through nginx, using a throwaway
// token. It catches wrong DNS before Let's Encrypt counts a failed attempt.
func (m *Manager) Probe(ctx context.Context, name string) error {
	tok := "gate-probe-" + auth.RandomToken(12)
	want := auth.RandomToken(16)
	m.tokens.Store(tok, want)
	defer m.tokens.Delete(tok)
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+name+"/.well-known/acme-challenge/"+tok, nil)
	hc := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := hc.Do(req)
	if err != nil {
		reason := "no answer"
		var ue *url.Error
		if errors.As(err, &ue) {
			msg := ue.Err.Error()
			switch {
			case strings.Contains(msg, "no such host"):
				reason = "the name has no DNS record yet"
			case strings.Contains(msg, "refused"):
				reason = "connection refused on port 80"
			case strings.Contains(msg, "timeout"), strings.Contains(msg, "deadline"):
				reason = "timed out; is port 80 open in the firewall?"
			default:
				reason = msg
			}
		}
		return fmt.Errorf("%s does not reach this server over HTTP (%s). Point its DNS A record at this server's IP and open port 80", name, reason)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != 200 || strings.TrimSpace(string(b)) != want {
		return fmt.Errorf("%s does not point at this server yet (HTTP %d from the probe). Check its DNS A record", name, resp.StatusCode)
	}
	return nil
}

func (m *Manager) setCert(id string, fn func(*store.CertStatus)) {
	_ = m.st.Update(func(s *store.State) error {
		if d := s.Domain(id); d != nil {
			fn(&d.Cert)
		}
		return nil
	})
}

// Issue gets a certificate for the domain's names and switches its vhost to HTTPS.
func (m *Manager) Issue(ctx context.Context, id string, skipProbe bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	snap := m.st.Snapshot()
	d := snap.Domain(id)
	if d == nil {
		return errors.New("domain not found")
	}
	if !d.Enabled || !d.HTTPS {
		return errors.New("enable the domain and HTTPS first")
	}
	m.setCert(id, func(c *store.CertStatus) { c.State, c.Error, c.Tried = "pending", "", time.Now() })
	err := m.issue(ctx, *d, skipProbe)
	if err != nil {
		m.setCert(id, func(c *store.CertStatus) {
			c.State, c.Error = "error", err.Error()
			if !c.NotAfter.IsZero() && time.Now().Before(c.NotAfter) {
				c.State = "valid" // a failed renewal leaves the old certificate in use
			}
		})
		return err
	}
	return nil
}

func (m *Manager) issue(ctx context.Context, d store.Domain, skipProbe bool) error {
	// The port-80 vhost (with the challenge location) must be live first.
	if err := m.apply(ctx); err != nil {
		return err
	}
	if d.DNS && m.st.Snapshot().DNS == nil {
		return ErrNoToken // before Let's Encrypt counts an order that nobody can finish
	}
	if !skipProbe && !d.DNS {
		for _, n := range d.Names {
			if err := m.Probe(ctx, n); err != nil {
				return err
			}
		}
	}
	client, err := m.client(ctx)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()

	order, err := client.AuthorizeOrder(ctx, acme.DomainIDs(d.Names...))
	if err != nil {
		return fmt.Errorf("acme order: %w", err)
	}
	if d.DNS {
		// The loop below then finds every name proven already.
		if err := m.proveDNS(ctx, client, order.AuthzURLs); err != nil {
			return err
		}
	}
	for _, zurl := range order.AuthzURLs {
		z, err := client.GetAuthorization(ctx, zurl)
		if err != nil {
			return fmt.Errorf("acme authorization: %w", err)
		}
		if z.Status == acme.StatusValid {
			continue
		}
		var chal *acme.Challenge
		for _, c := range z.Challenges {
			if c.Type == "http-01" {
				chal = c
			}
		}
		if chal == nil {
			return fmt.Errorf("no http-01 challenge offered for %s", z.Identifier.Value)
		}
		ka, err := client.HTTP01ChallengeResponse(chal.Token)
		if err != nil {
			return err
		}
		m.tokens.Store(chal.Token, ka)
		defer m.tokens.Delete(chal.Token)
		if _, err := client.Accept(ctx, chal); err != nil {
			return fmt.Errorf("acme accept: %w", err)
		}
		if _, err := client.WaitAuthorization(ctx, z.URI); err != nil {
			return fmt.Errorf("validation of %s failed: %w", z.Identifier.Value, err)
		}
	}
	order, err = client.WaitOrder(ctx, order.URI)
	if err != nil {
		return fmt.Errorf("acme order: %w", err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: d.Names[0]}, DNSNames: d.Names}, key)
	if err != nil {
		return err
	}
	ders, _, err := client.CreateOrderCert(ctx, order.FinalizeURL, csr, true)
	if err != nil {
		return fmt.Errorf("acme finalize: %w", err)
	}
	leaf, err := x509.ParseCertificate(ders[0])
	if err != nil {
		return err
	}
	// If the domain was removed or its primary name changed while Let's Encrypt was
	// validating it, do not write orphaned certificate files back to disk.
	snap := m.st.Snapshot()
	if cur := snap.Domain(d.ID); cur == nil || cur.Primary() != d.Primary() {
		return nil
	}
	if err := m.write(d.Primary(), ders, key); err != nil {
		return err
	}
	m.setCert(d.ID, func(c *store.CertStatus) {
		c.State, c.Error, c.Issued, c.NotAfter, c.Names = "valid", "", time.Now(), leaf.NotAfter, d.Names
	})
	return m.apply(context.WithoutCancel(ctx))
}

func (m *Manager) write(primary string, ders [][]byte, key *ecdsa.PrivateKey) error {
	fc, kp := m.paths(primary)
	if err := os.MkdirAll(filepath.Dir(fc), 0o700); err != nil {
		return err
	}
	var chain []byte
	for _, der := range ders {
		chain = append(chain, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})...)
	}
	kb, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return err
	}
	// Key first: nginx must never see a new chain paired with an old key on reload.
	if err := store.WriteFileAtomic(kp, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600); err != nil {
		return err
	}
	return store.WriteFileAtomic(fc, chain, 0o644)
}

// client returns an ACME client with a registered account, creating it on first use.
func (m *Manager) client(ctx context.Context) (*acme.Client, error) {
	snap := m.st.Snapshot()
	var key crypto.Signer
	if snap.ACMEKey != "" {
		blk, _ := pem.Decode([]byte(snap.ACMEKey))
		if blk == nil {
			return nil, errors.New("stored ACME key is unreadable")
		}
		k, err := x509.ParseECPrivateKey(blk.Bytes)
		if err != nil {
			return nil, err
		}
		key = k
	} else {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, err
		}
		kb, _ := x509.MarshalECPrivateKey(k)
		pemKey := string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}))
		if err := m.st.Update(func(s *store.State) error { s.ACMEKey, s.ACMEAccount = pemKey, ""; return nil }); err != nil {
			return nil, err
		}
		key = k
	}
	c := &acme.Client{Key: key, DirectoryURL: m.cfg.ACMEDirectory, UserAgent: "server-gate"}
	if snap.ACMEAccount != m.cfg.ACMEDirectory || snap.ACMEKey == "" {
		acct := &acme.Account{}
		if m.cfg.ACMEEmail != "" {
			acct.Contact = []string{"mailto:" + m.cfg.ACMEEmail}
		}
		if _, err := c.Register(ctx, acct, acme.AcceptTOS); err != nil && !errors.Is(err, acme.ErrAccountAlreadyExists) {
			return nil, fmt.Errorf("acme register: %w", err)
		}
		_ = m.st.Update(func(s *store.State) error { s.ACMEAccount = m.cfg.ACMEDirectory; return nil })
	}
	return c, nil
}

// RenewLoop renews certificates within 30 days of expiry and retries failed ones.
func (m *Manager) RenewLoop(ctx context.Context) {
	timer := time.NewTimer(2 * time.Minute)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		for _, d := range m.st.Snapshot().Domains {
			if !d.Enabled || !d.HTTPS {
				continue
			}
			due := d.Cert.NotAfter.IsZero() || time.Until(d.Cert.NotAfter) < 30*24*time.Hour
			recent := time.Since(d.Cert.Tried) < 6*time.Hour
			if due && !recent && d.Cert.State != "pending" {
				log.Printf("certs: renewing %s", d.Primary())
				if err := m.Issue(ctx, d.ID, false); err != nil {
					log.Printf("certs: %s: %v", d.Primary(), err)
				}
			}
		}
		timer.Reset(6 * time.Hour)
	}
}

// RemoveFiles deletes a domain's certificate folder after the domain is deleted.
func (m *Manager) RemoveFiles(primary string) {
	if primary == "" {
		return // its folder would be the one that holds every certificate
	}
	fc, _ := m.paths(primary)
	_ = os.RemoveAll(filepath.Dir(fc))
}
