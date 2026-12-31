package certs

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"servergate/internal/config"
	"servergate/internal/store"
)

const renewDay = 24 * time.Hour

func TestRenewWindow(t *testing.T) {
	end := time.Date(2028, 3, 1, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name  string
		start time.Time
		want  time.Duration
	}{
		{"90 days", end.Add(-90*renewDay + time.Second), 30 * renewDay},
		{"64 days", end.Add(-64*renewDay + time.Second), 64 * renewDay / 3},
		{"45 days", end.Add(-45*renewDay + time.Second), 15 * renewDay},
		{"6 days", end.Add(-6*renewDay + time.Second), 2 * renewDay},
		{"a year, from another authority", end.Add(-365 * renewDay), 30 * renewDay},
		{"unknown start", time.Time{}, 30 * renewDay},
		{"start in 1970", time.Unix(0, 0), 30 * renewDay},
		{"start at the end", end, 30 * renewDay},
		{"start after the end", end.Add(renewDay), 30 * renewDay},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := renewWindow(tt.start, end)
			if got != tt.want {
				t.Fatalf("window = %v, want %v", got, tt.want)
			}
			c := store.CertStatus{State: "valid", NotAfter: end}
			if renewDue(c, tt.start, end.Add(-got)) {
				t.Error("due before the window opens")
			}
			if !renewDue(c, tt.start, end.Add(-got+time.Second)) {
				t.Error("not due inside the window")
			}
		})
	}
}

func TestRenewDue(t *testing.T) {
	now := time.Date(2028, 3, 1, 12, 0, 0, 0, time.UTC)
	start := now.Add(-40 * renewDay)
	late := now.Add(5 * renewDay) // of 45 days
	tests := []struct {
		name string
		c    store.CertStatus
		want bool
	}{
		{"never issued", store.CertStatus{State: "none"}, true},
		{"last third", store.CertStatus{State: "valid", NotAfter: late}, true},
		{"expired", store.CertStatus{State: "error", NotAfter: now.Add(-time.Hour)}, true},
		{"being issued", store.CertStatus{State: "pending", NotAfter: late}, false},
		{"tried an hour ago", store.CertStatus{State: "valid", NotAfter: late, Tried: now.Add(-time.Hour)}, false},
		{"tried at the last pass", store.CertStatus{State: "valid", NotAfter: late, Tried: now.Add(-renewEvery)}, true},
		{"tried before the clock was set back", store.CertStatus{State: "valid", NotAfter: late, Tried: now.Add(100 * renewDay)}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := renewDue(tt.c, start, now); got != tt.want {
				t.Errorf("due = %v, want %v", got, tt.want)
			}
		})
	}
}

// renewTestCert signs a certificate for pub with a throwaway authority key.
func renewTestCert(t *testing.T, pub any, notBefore, notAfter time.Time) []byte {
	t.Helper()
	ca, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if pub == nil {
		pub = &ca.PublicKey
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "demo.example.com"},
		DNSNames: []string{"demo.example.com"}, NotBefore: notBefore, NotAfter: notAfter}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, pub, ca)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func renewTestPaths(dir string) func(string) (string, string) {
	return func(primary string) (string, string) {
		return filepath.Join(dir, primary, "fullchain.pem"), filepath.Join(dir, primary, "privkey.pem")
	}
}

// renewTestStore is a state with one HTTPS domain, d1, that has the given certificate.
func renewTestStore(t *testing.T, dir string, c store.CertStatus) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Update(func(s *store.State) error {
		s.Domains = []store.Domain{{ID: "d1", Names: []string{"demo.example.com"}, Enabled: true, HTTPS: true, Cert: c}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return st
}

func TestRenewStart(t *testing.T) {
	start := time.Date(2028, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(45 * renewDay)
	good := renewTestCert(t, nil, start, end)
	tests := []struct {
		name string
		file []byte // nil for no file
		end  time.Time
		want time.Time
	}{
		{"the certificate in use", good, end, start},
		{"the state describes another certificate", good, end.Add(-renewDay), time.Time{}},
		{"no file", nil, end, time.Time{}},
		{"not a PEM file", []byte("nonsense"), end, time.Time{}},
		{"broken certificate", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("x")}), end, time.Time{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			m := New(nil, nil, nil, renewTestPaths(dir))
			if tt.file != nil {
				if err := os.Mkdir(filepath.Join(dir, "demo.example.com"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "demo.example.com", "fullchain.pem"), tt.file, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			d := store.Domain{Names: []string{"demo.example.com"}, Cert: store.CertStatus{NotAfter: tt.end}}
			if got := m.renewStart(d); !got.Equal(tt.want) {
				t.Errorf("start = %v, want %v", got, tt.want)
			}
		})
	}
}

// renewTestACME is an ACME server that has already validated every name and hands out
// certificates of the given lifetime.
func renewTestACME(t *testing.T, lifetime time.Duration) *httptest.Server {
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	reply := func(w http.ResponseWriter, code int, v any) {
		w.Header().Set("Replay-Nonce", "nonce")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	order := func(status string) map[string]any {
		return map[string]any{"status": status, "authorizations": []string{srv.URL + "/authz"},
			"finalize": srv.URL + "/finalize", "certificate": srv.URL + "/cert"}
	}
	var chain []byte
	mux.HandleFunc("GET /dir", func(w http.ResponseWriter, r *http.Request) {
		reply(w, 200, map[string]string{"newNonce": srv.URL + "/nonce", "newAccount": srv.URL + "/account", "newOrder": srv.URL + "/order"})
	})
	mux.HandleFunc("HEAD /nonce", func(w http.ResponseWriter, r *http.Request) { w.Header().Set("Replay-Nonce", "nonce") })
	mux.HandleFunc("POST /account", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", srv.URL+"/account/1")
		reply(w, 201, map[string]string{"status": "valid"})
	})
	mux.HandleFunc("POST /order", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", srv.URL+"/order/1")
		reply(w, 201, order("ready"))
	})
	mux.HandleFunc("POST /order/1", func(w http.ResponseWriter, r *http.Request) { reply(w, 200, order("ready")) })
	mux.HandleFunc("POST /authz", func(w http.ResponseWriter, r *http.Request) {
		reply(w, 200, map[string]any{"status": "valid", "identifier": map[string]string{"type": "dns", "value": "demo.example.com"}})
	})
	mux.HandleFunc("POST /finalize", func(w http.ResponseWriter, r *http.Request) {
		csr, err := renewTestCSR(r)
		if err != nil {
			t.Errorf("finalize: %v", err)
			reply(w, 400, map[string]string{"detail": "bad request"})
			return
		}
		start := time.Now().Add(-time.Hour) // Let's Encrypt dates certificates an hour back
		chain = renewTestCert(t, csr.PublicKey, start, start.Add(lifetime-time.Second))
		w.Header().Set("Location", srv.URL+"/order/1")
		reply(w, 200, order("valid"))
	})
	mux.HandleFunc("POST /cert", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Replay-Nonce", "nonce")
		_, _ = w.Write(chain)
	})
	return srv
}

// renewTestCSR takes the certificate request out of a signed finalize call.
func renewTestCSR(r *http.Request) (*x509.CertificateRequest, error) {
	var jws struct{ Payload string }
	if err := json.NewDecoder(r.Body).Decode(&jws); err != nil {
		return nil, err
	}
	b, err := base64.RawURLEncoding.DecodeString(jws.Payload)
	if err != nil {
		return nil, err
	}
	var in struct{ CSR string }
	if err := json.Unmarshal(b, &in); err != nil {
		return nil, err
	}
	der, err := base64.RawURLEncoding.DecodeString(in.CSR)
	if err != nil {
		return nil, err
	}
	return x509.ParseCertificateRequest(der)
}

// A whole issuance: the key is P-384, the files are a working pair, and the new
// certificate is left alone until the last third of its own lifetime.
func TestIssueForRenewal(t *testing.T) {
	for _, days := range []int{90, 64, 45, 6} {
		t.Run(fmt.Sprintf("%d days", days), func(t *testing.T) {
			lifetime := time.Duration(days) * renewDay
			dir := t.TempDir()
			st := renewTestStore(t, dir, store.CertStatus{})
			paths := renewTestPaths(filepath.Join(dir, "certs"))
			m := New(&config.Config{ACMEDirectory: renewTestACME(t, lifetime).URL + "/dir"}, st,
				func(context.Context) error { return nil }, paths)
			if err := m.Issue(t.Context(), "d1", true); err != nil {
				t.Fatal(err)
			}

			pair, err := tls.LoadX509KeyPair(paths("demo.example.com"))
			if err != nil {
				t.Fatal(err)
			}
			if k, ok := pair.PrivateKey.(*ecdsa.PrivateKey); !ok || k.Curve != elliptic.P384() {
				t.Errorf("the certificate key is not P-384: %T", pair.PrivateKey)
			}

			snap := st.Snapshot()
			d := *snap.Domain("d1")
			if d.Cert.State != "valid" {
				t.Fatalf("state = %q", d.Cert.State)
			}
			start := m.renewStart(d)
			opens := d.Cert.NotAfter.Add(-lifetime / 3)
			if renewDue(d.Cert, start, time.Now().Add(renewEvery+time.Minute)) {
				t.Error("due again at the next pass")
			}
			if renewDue(d.Cert, start, opens.Add(-time.Minute)) {
				t.Error("due before the last third")
			}
			if !renewDue(d.Cert, start, opens.Add(time.Minute)) {
				t.Error("not due in the last third")
			}
		})
	}
}

// The loop itself, on a fake clock: it leaves a 45-day certificate alone for 30 days, then
// tries at every pass for as long as that fails.
func TestRenewLoop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		start := time.Now()
		end := start.Add(45*renewDay - time.Second)
		if err := os.Mkdir(filepath.Join(dir, "demo.example.com"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "demo.example.com", "fullchain.pem"), renewTestCert(t, nil, start, end), 0o600); err != nil {
			t.Fatal(err)
		}
		st := renewTestStore(t, dir, store.CertStatus{State: "valid", NotAfter: end})
		var tries atomic.Int32
		m := New(nil, st, func(context.Context) error { // the first step of every issuance
			tries.Add(1)
			return errors.New("nginx is down")
		}, renewTestPaths(dir))
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go m.RenewLoop(ctx)

		time.Sleep(30 * renewDay)
		synctest.Wait()
		if n := tries.Load(); n != 0 {
			t.Fatalf("%d tries in the first 30 days, want none", n)
		}
		time.Sleep(2 * renewDay)
		synctest.Wait()
		if n := tries.Load(); n != 8 {
			t.Errorf("%d tries in the next 2 days, want one every 6 hours: 8", n)
		}
	})
}
