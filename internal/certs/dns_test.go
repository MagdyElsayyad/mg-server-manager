package certs

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/acme"

	"servergate/internal/config"
	"servergate/internal/dns01"
	"servergate/internal/dns01/fakedns"
	"servergate/internal/store"
)

// fakeCA is an ACME server that offers both kinds of challenge and checks dns-01 the way
// Let's Encrypt does: the value must be one of the TXT records when it is asked to look.
type fakeCA struct {
	url string
	txt func(name string) []string
	key func() string // thumbprint of the account

	mu     sync.Mutex
	names  []string
	status []string // of each name's authorization
	seen   []int    // how many TXT values its name had when it was checked
	cert   []byte
	caKey  *ecdsa.PrivateKey
}

func newCA(t *testing.T) *fakeCA {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca := &fakeCA{caKey: k}
	hs := httptest.NewServer(ca)
	t.Cleanup(hs.Close)
	ca.url = hs.URL
	return ca
}

func (ca *fakeCA) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ca.mu.Lock()
	defer ca.mu.Unlock()
	w.Header().Set("Replay-Nonce", "nonce")
	reply := func(code int, v any) {
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	// The signature is not checked, only the payload is read.
	var jws struct{ Payload string }
	b, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(b, &jws)
	payload, _ := base64.RawURLEncoding.DecodeString(jws.Payload)

	order := func(status string) map[string]any {
		var authz []string
		for i := range ca.names {
			authz = append(authz, fmt.Sprintf("%s/authz/%d", ca.url, i))
		}
		w.Header().Set("Location", ca.url+"/order")
		return map[string]any{"status": status, "authorizations": authz, "finalize": ca.url + "/finalize", "certificate": ca.url + "/cert"}
	}
	kind, num, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	i, _ := strconv.Atoi(num)
	switch kind {
	case "dir":
		reply(200, map[string]string{"newNonce": ca.url + "/nonce", "newAccount": ca.url + "/account", "newOrder": ca.url + "/new", "revokeCert": ca.url + "/x", "keyChange": ca.url + "/x"})
	case "nonce":
	case "account":
		w.Header().Set("Location", ca.url+"/account/1")
		code := 201
		if strings.Contains(string(payload), "onlyReturnExisting") {
			code = 200
		}
		reply(code, map[string]string{"status": "valid"})
	case "new":
		var in struct{ Identifiers []struct{ Value string } }
		_ = json.Unmarshal(payload, &in)
		ca.names, ca.status, ca.seen = nil, nil, nil
		for _, id := range in.Identifiers {
			ca.names, ca.status, ca.seen = append(ca.names, id.Value), append(ca.status, "pending"), append(ca.seen, 0)
		}
		reply(201, order("pending"))
	case "order":
		status := "ready"
		if slices.ContainsFunc(ca.status, func(s string) bool { return s != "valid" }) {
			status = "pending"
		}
		reply(200, order(status))
	case "authz":
		name, wild := strings.CutPrefix(ca.names[i], "*.")
		chals := []any{map[string]string{"type": "dns-01", "url": ca.url + "/chal/" + num, "token": "tok" + num, "status": ca.status[i]}}
		if !wild {
			chals = append(chals, map[string]string{"type": "http-01", "url": ca.url + "/chal/" + num, "token": "tok" + num, "status": ca.status[i]})
		}
		reply(200, map[string]any{"status": ca.status[i], "wildcard": wild, "identifier": map[string]string{"type": "dns", "value": name}, "challenges": chals})
	case "chal":
		sum := sha256.Sum256([]byte("tok" + num + "." + ca.key()))
		got := ca.txt("_acme-challenge." + strings.TrimPrefix(ca.names[i], "*."))
		ca.seen[i], ca.status[i] = len(got), "invalid"
		if slices.Contains(got, base64.RawURLEncoding.EncodeToString(sum[:])) {
			ca.status[i] = "valid"
		}
		reply(200, map[string]string{"type": "dns-01", "url": ca.url + "/chal/" + num, "token": "tok" + num, "status": "processing"})
	case "finalize":
		var in struct{ CSR string }
		_ = json.Unmarshal(payload, &in)
		der, _ := base64.RawURLEncoding.DecodeString(in.CSR)
		csr, err := x509.ParseCertificateRequest(der)
		if err != nil || !slices.Equal(csr.DNSNames, ca.names) {
			reply(400, map[string]string{"type": "urn:ietf:params:acme:error:badCSR"})
			return
		}
		tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "fake"}, DNSNames: csr.DNSNames,
			NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(90 * 24 * time.Hour)}
		c, _ := x509.CreateCertificate(rand.Reader, tpl, tpl, csr.PublicKey, ca.caKey)
		ca.cert = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c})
		reply(200, order("valid"))
	case "cert":
		_, _ = w.Write(ca.cert)
	default:
		reply(404, map[string]string{})
	}
}

// setup returns a manager with one domain that uses DNS, a CA and a Cloudflare.
func setup(t *testing.T, names ...string) (*Manager, *store.Store, *fakeCA, *fakedns.Server, string) {
	cf, ca := fakedns.New(t, "example.com"), newCA(t)
	oldAPI, oldWait := dns01.CloudflareAPI, dnsWait
	dns01.CloudflareAPI = cf.URL
	dnsWait = dns01.Waiter{Max: 5 * time.Second, Every: time.Millisecond,
		Servers: func(context.Context, dns01.Zone) []string { return []string{cf.DNS} }}
	t.Cleanup(func() { dns01.CloudflareAPI, dnsWait = oldAPI, oldWait })

	st, err := store.Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Update(func(s *store.State) error {
		s.DNS = &store.DNSSettings{Provider: "cloudflare", Token: fakedns.Token}
		s.Domains = []store.Domain{{ID: "d1", Names: names, HTTPS: true, Enabled: true, DNS: true}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	ca.txt = cf.TXT
	ca.key = func() string { return thumbprint(t, st) }
	dir := t.TempDir()
	m := New(&config.Config{ACMEDirectory: ca.url + "/dir"}, st, func(context.Context) error { return nil },
		func(string) (string, string) {
			return filepath.Join(dir, "c", "fullchain.pem"), filepath.Join(dir, "c", "privkey.pem")
		})
	return m, st, ca, cf, filepath.Join(dir, "c")
}

func thumbprint(t *testing.T, st *store.Store) string {
	blk, _ := pem.Decode([]byte(st.Snapshot().ACMEKey))
	k, err := x509.ParseECPrivateKey(blk.Bytes)
	if err != nil {
		t.Error(err)
		return ""
	}
	s, _ := acme.JWKThumbprint(k.Public())
	return s
}

// TestIssueThroughDNS gets a certificate for a name and its wildcard, which are proven by
// two values at one name. Nothing answers on port 80, so the HTTP check must be skipped.
func TestIssueThroughDNS(t *testing.T) {
	m, st, ca, cf, dir := setup(t, "*.example.com", "example.com")
	cf.Put(fakedns.Record{ID: "keep", Type: "TXT", Name: "_acme-challenge.example.com", Content: `"theirs"`, Zone: "example.com"})
	cf.Hide(2)
	if err := m.Issue(context.Background(), "d1", false); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ca.seen, []int{3, 3}) {
		t.Errorf("values present at each check: %v, want both of ours and theirs", ca.seen)
	}
	if left := cf.Records(); len(left) != 1 || left[0].ID != "keep" {
		t.Errorf("records left: %+v", left)
	}
	snap := st.Snapshot()
	if c := snap.Domain("d1").Cert; c.State != "valid" || c.Error != "" {
		t.Errorf("status %+v", c)
	}
	pair, err := tls.LoadX509KeyPair(filepath.Join(dir, "fullchain.pem"), filepath.Join(dir, "privkey.pem"))
	if err != nil {
		t.Fatal(err)
	}
	leaf, _ := x509.ParseCertificate(pair.Certificate[0])
	for _, n := range []string{"example.com", "app.example.com"} {
		if err := leaf.VerifyHostname(n); err != nil {
			t.Error(err)
		}
	}
}

// TestDNSCleanup: whatever goes wrong, no record of ours stays and no error or status
// holds the token.
func TestDNSCleanup(t *testing.T) {
	posts := 0
	for name, c := range map[string]struct {
		prepare func(*Manager, *fakeCA, *fakedns.Server) context.Context
		want    string
	}{
		"the second record is refused": {func(_ *Manager, _ *fakeCA, cf *fakedns.Server) context.Context {
			cf.Fail(func(method, _ string) int {
				if method == http.MethodPost {
					if posts++; posts == 2 {
						return 500
					}
				}
				return 0
			})
			return context.Background()
		}, "add the TXT record"},
		"a record is made but the answer is an error": {func(_ *Manager, _ *fakeCA, cf *fakedns.Server) context.Context {
			cf.FailAfter(func(string, string) int { return 500 })
			return context.Background()
		}, "add the TXT record"},
		"the check fails": {func(_ *Manager, ca *fakeCA, _ *fakedns.Server) context.Context {
			ca.txt = func(string) []string { return nil }
			return context.Background()
		}, "through DNS failed"},
		"stopped while waiting": {func(_ *Manager, _ *fakeCA, cf *fakedns.Server) context.Context {
			ctx, cancel := context.WithCancel(context.Background())
			dnsWait.Servers = func(context.Context, dns01.Zone) []string { cancel(); return []string{cf.DNS} }
			cf.Hide(1 << 30)
			return ctx
		}, "canceled"},
	} {
		t.Run(name, func(t *testing.T) {
			m, st, ca, cf, _ := setup(t, "*.example.com", "example.com")
			ctx := c.prepare(m, ca, cf)
			err := m.Issue(ctx, "d1", false)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("error %v, want %q", err, c.want)
			}
			if left := cf.Records(); len(left) != 0 {
				t.Errorf("records left: %+v", left)
			}
			if !slices.ContainsFunc(cf.Log(), func(l string) bool { return strings.HasPrefix(l, "DELETE") }) {
				t.Error("nothing was made, so nothing was tested")
			}
			snap := st.Snapshot()
			if s := snap.Domain("d1").Cert; s.State != "error" || strings.Contains(s.Error, fakedns.Token) {
				t.Errorf("status %+v", s)
			}
		})
	}
}

// TestLeftoversAreRemoved: a run that was killed cannot clean up, so the next one does.
func TestLeftoversAreRemoved(t *testing.T) {
	m, st, ca, cf, _ := setup(t, "example.com")
	if err := m.Issue(context.Background(), "d1", false); err != nil { // makes the account
		t.Fatal(err)
	}
	cf.Put(fakedns.Record{ID: "old", Type: "TXT", Name: "_acme-challenge.gone.example.com", Content: `"old"`, Zone: "example.com",
		Comment: "mg-server-gate acme-challenge " + thumbprint(t, st)[:16]})
	cf.Put(fakedns.Record{ID: "peer", Type: "TXT", Name: "_acme-challenge.example.com", Content: `"peer"`, Zone: "example.com",
		Comment: "mg-server-gate acme-challenge of-another-server"})
	if err := m.Issue(context.Background(), "d1", false); err != nil {
		t.Fatal(err)
	}
	if left := cf.Records(); len(left) != 1 || left[0].ID != "peer" {
		t.Errorf("records left: %+v", left)
	}
	if ca.seen[0] != 2 {
		t.Errorf("%d values at the check", ca.seen[0])
	}
}

// TestNotVisibleTriesAnyway: a firewall that blocks DNS must not block certificates.
func TestNotVisibleTriesAnyway(t *testing.T) {
	m, _, _, cf, _ := setup(t, "example.com")
	dnsWait.Max = 50 * time.Millisecond
	cf.Hide(1 << 30)
	if err := m.Issue(context.Background(), "d1", false); err != nil {
		t.Fatal(err)
	}
}

// TestNoToken: without a token there is no proof, so no order is opened for one. Renewal
// would open another every few hours.
func TestNoToken(t *testing.T) {
	m, st, ca, _, _ := setup(t, "example.com")
	_ = st.Update(func(s *store.State) error { s.DNS = nil; return nil })
	if err := m.Issue(context.Background(), "d1", false); err != ErrNoToken {
		t.Fatal(err)
	}
	if ca.names != nil {
		t.Errorf("an order was opened for %v", ca.names)
	}
}

func TestRemoveFilesKeepsOtherFolders(t *testing.T) {
	root := t.TempDir()
	other := filepath.Join(root, "app.example.com")
	if err := os.MkdirAll(other, 0o700); err != nil {
		t.Fatal(err)
	}
	m := New(&config.Config{}, nil, nil, func(p string) (string, string) { return filepath.Join(root, p, "fullchain.pem"), "" })
	m.RemoveFiles("")
	if _, err := os.Stat(other); err != nil {
		t.Fatal("the folder of another domain is gone")
	}
}
