package node

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"servergate/internal/certs"
	"servergate/internal/config"
	"servergate/internal/dns01"
	"servergate/internal/dns01/fakedns"
	"servergate/internal/docker"
	"servergate/internal/nginx"
	"servergate/internal/store"
)

func TestWildcardNames(t *testing.T) {
	for _, c := range []struct {
		names string
		dns   bool
		err   string // "" when accepted
	}{
		{"*.example.com", true, ""},
		{"*.example.com example.com", true, ""},
		{" *.Example.com. ", true, ""},
		{"*.example.com *.app.example.com a.b.example.com", true, ""},
		{"*.example.co.uk", true, ""},
		{"app.example.com", true, ""},
		{"app.example.com", false, ""},
		{"*.example.com", false, "Prove ownership through DNS"},
		{"example.com *.example.com", false, "Prove ownership through DNS"},
		{"*.example.com app.example.com", true, "already covered"},
		{"*.com", true, "not a valid"},
		{"*", true, "not a valid"},
		{"*.", true, "not a valid"},
		{"*example.com", true, "not a valid"},
		{"app*.example.com", true, "not a valid"},
		{"app.*.com", true, "not a valid"},
		{"*.*.example.com", true, "not a valid"},
		{"**.example.com", true, "not a valid"},
		{"_wildcard.example.com", true, "not a valid"}, // the name of the wildcard's folder
		{"*.example.com;", true, "not a valid"},
	} {
		in := domainInput{Names: strings.Split(c.names, " "), TargetKind: "host", TargetPort: 80, HTTPS: true, DNS: &c.dns}
		d := store.Domain{}
		err := in.normalise(&d)
		if c.err == "" && (err != nil || d.DNS != c.dns) {
			t.Errorf("%q: %v, dns %v", c.names, err, d.DNS)
		}
		if c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)) {
			t.Errorf("%q: %v, want %q", c.names, err, c.err)
		}
	}
}

func TestWildcardNextToExact(t *testing.T) {
	st := &store.State{Domains: []store.Domain{{ID: "d1", Names: []string{"*.example.com"}}}}
	if err := checkUnique(st, &store.Domain{ID: "d2", Names: []string{"app.example.com"}}); err != nil {
		t.Error(err)
	}
	if err := checkUnique(st, &store.Domain{ID: "d2", Names: []string{"*.example.com"}}); err == nil {
		t.Error("the same wildcard twice")
	}
}

// fakeNginx is what the nginx of dnsNode answers to every command.
type fakeNginx struct {
	exit atomic.Int32
	out  atomic.Value // string
}

// dnsNode is a node with an nginx that accepts everything, a Let's Encrypt that refuses
// everything, and a fake Cloudflare.
func dnsNode(t *testing.T, zones ...string) (*Node, func(method, path, user, body string) *httptest.ResponseRecorder, *fakeNginx) {
	var fn fakeNginx
	f := fakedns.New(t, zones...)
	old := dns01.CloudflareAPI
	dns01.CloudflareAPI = f.URL
	t.Cleanup(func() { dns01.CloudflareAPI = old })

	dir, err := os.MkdirTemp("", "dk") // a socket path must be short
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	ln, err := net.Listen("unix", filepath.Join(dir, "d.sock"))
	if err != nil {
		t.Skipf("no unix sockets here: %v", err)
	}
	ng := docker.ContainerJSON{ID: "ng1", Name: "/ng"}
	ng.State.Running = true
	ng.HostConfig.NetworkMode = "host"
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/containers/ng/json":
			_ = json.NewEncoder(w).Encode(ng)
		case "/containers/ng/exec":
			_, _ = w.Write([]byte(`{"Id":"ex1"}`))
		case "/exec/ex1/start":
			if out, _ := fn.out.Load().(string); out != "" {
				_, _ = w.Write(binary.BigEndian.AppendUint32([]byte{1, 0, 0, 0}, uint32(len(out))))
				_, _ = w.Write([]byte(out))
			}
		case "/exec/ex1/json":
			_ = json.NewEncoder(w).Encode(map[string]any{"ExitCode": fn.exit.Load()})
		default:
			http.NotFound(w, r)
		}
	}))
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)

	st, err := store.Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	ca := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "no", http.StatusForbidden) }))
	t.Cleanup(ca.Close)
	cfg := &config.Config{ACMEDirectory: ca.URL, NginxContainer: "ng", VhostDir: t.TempDir(), CertDir: t.TempDir(), GateUpstream: "127.0.0.1:7070"}
	dc := docker.New(filepath.Join(dir, "d.sock"))
	n := &Node{cfg: cfg, st: st, dc: dc, ng: nginx.New(cfg, dc), bg: context.Background()}
	n.certs = certs.New(cfg, st, n.applyNginx, n.ng.CertPaths)
	h := n.Handler()
	return n, func(method, path, user, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set(UserHeader, user)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}, &fn
}

// TestDNSToken: a token is saved only when Cloudflare accepts it, and no answer to a
// signed-in user ever holds it.
func TestDNSToken(t *testing.T) {
	n, do, _ := dnsNode(t, "example.com")
	ask := func(method, path, body string, code int) string {
		t.Helper()
		w := do(method, path, "admin", body)
		if w.Code != code {
			t.Errorf("%s %s: %d %s", method, path, w.Code, w.Body)
		}
		if strings.Contains(w.Body.String(), fakedns.Token) {
			t.Errorf("%s %s shows the token: %s", method, path, w.Body)
		}
		return w.Body.String()
	}
	const wild = `{"names":["*.example.com"],"targetKind":"address","targetHost":"10.0.0.5","targetPort":80,"https":%s,"dns":true}`
	on, off := strings.Replace(wild, "%s", "true", 1), strings.Replace(wild, "%s", "false", 1)

	if got := ask("GET", "/dns", "", 200); !strings.Contains(got, `"configured":false`) {
		t.Error(got)
	}
	if got := ask("POST", "/domains", on, 400); !strings.Contains(got, "add one first") {
		t.Error(got)
	}
	for body, want := range map[string]string{
		`{"token":""}`: "not a Cloudflare API token",
		`{"token":"` + strings.Repeat("x", 40) + `"}`:                          "refused",
		`{"token":"` + fakedns.Token + `","names":["app.example.org"]}`:        "app.example.org",
		`{"token":"` + fakedns.Token + `\nX-Evil: 1","names":["example.com"]}`: "not a Cloudflare API token",
	} {
		if got := ask("PUT", "/dns", body, 400); !strings.Contains(got, want) {
			t.Errorf("%s: %s", body, got)
		}
	}
	if n.st.Snapshot().DNS != nil {
		t.Fatal("a refused token was saved")
	}

	_ = n.st.Update(func(st *store.State) error {
		st.Domains = []store.Domain{{ID: "o", Names: []string{"www.example.net"}, HTTPS: true, DNS: true, TargetKind: "host", TargetPort: 80}}
		return nil
	})
	got := ask("PUT", "/dns", `{"token":" `+fakedns.Token+` ","names":["*.example.com","half-typ"]}`, 200)
	if !strings.Contains(got, `"zones":["example.com"]`) || !strings.Contains(got, `"missing":["www.example.net"]`) {
		t.Error(got)
	}
	ask("GET", "/dns", "", 200)

	// Without HTTPS there is no certificate to request, so this only writes the vhost.
	var d store.Domain
	_ = json.Unmarshal([]byte(ask("POST", "/domains", off, 201)), &d)
	if _, err := os.Stat(filepath.Join(n.cfg.VhostDir, "gate-_wildcard.example.com.conf")); err != nil {
		t.Error(err)
	}
	if got := ask("POST", "/domains/"+d.ID+"/probe", "", 200); !strings.Contains(got, `"ok":true`) {
		t.Errorf("probe: %s", got)
	}
	if got := ask("POST", "/domains/o/probe", "", 200); !strings.Contains(got, "sees no active zone for www.example.net") {
		t.Errorf("probe of a zone the token does not see: %s", got)
	}
	ask("GET", "/domains", "", 200)
	ask("GET", "/backup", "", 200)

	// The core gets it, for the encrypted backup file.
	full := do("GET", "/backup", CoreUser, "").Body.String()
	if !strings.Contains(full, fakedns.Token) || !strings.Contains(full, `"dns":true`) {
		t.Errorf("the core's backup has no DNS settings: %s", full)
	}
	ask("DELETE", "/dns", "", 200)
	if n.st.Snapshot().DNS != nil {
		t.Error("still there after it was removed")
	}
	if got := ask("POST", "/domains/"+d.ID+"/probe", "", 200); !strings.Contains(got, "no Cloudflare token") {
		t.Errorf("probe without a token: %s", got)
	}

	// The backup brings back the token and the domains, and one from before tokens
	// existed leaves the token alone.
	var nb NodeBackup
	_ = json.Unmarshal([]byte(full), &nb)
	for i := range nb.Domains {
		nb.Domains[i].HTTPS = false // or the restore would ask for certificates
	}
	b, _ := json.Marshal(nb)
	ask("PUT", "/backup", string(b), 200)
	ask("PUT", "/backup", `{"domains":[]}`, 200)
	if s := n.st.Snapshot(); s.DNS == nil || s.DNS.Token != fakedns.Token || len(s.Domains) != 0 {
		t.Errorf("after restoring: %+v", s.Domains)
	}
	ask("PUT", "/backup", `{"domains":[],"dns":{"provider":"other","token":"x"}}`, 400)
}

func TestRestoredWildcard(t *testing.T) {
	got, err := restoredDomains([]store.Domain{{ID: "d1", Names: []string{"*.example.com"}, TargetKind: "host", TargetPort: 80, HTTPS: true, DNS: true}})
	if err != nil || !got[0].DNS {
		t.Fatalf("%+v, %v", got, err)
	}
}

// withCert saves a domain that has a valid certificate and its files, and the token.
func withCert(t *testing.T, n *Node, d store.Domain) {
	t.Helper()
	d.ID, d.TargetKind, d.TargetHost, d.TargetPort = "d1", "address", "10.0.0.5", 80
	d.Cert.State, d.Cert.NotAfter = "valid", time.Now().Add(80*24*time.Hour)
	fc, key := n.ng.CertPaths(d.Primary())
	if err := os.MkdirAll(filepath.Dir(fc), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{fc, key} {
		if err := os.WriteFile(f, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := n.st.Update(func(st *store.State) error {
		st.Domains = []store.Domain{d}
		st.DNS = &store.DNSSettings{Provider: dnsProvider, Token: fakedns.Token}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// domainBody is what the form sends, with more fields at the end.
func domainBody(name, more string) string {
	return `{"names":["` + name + `"],"targetKind":"address","targetHost":"10.0.0.6","targetPort":80` + more + `}`
}

// TestEditFromOldCore: the form of a core from before this setting does not send it. That
// must not switch the DNS proof off, which would only show when the renewal fails.
func TestEditFromOldCore(t *testing.T) {
	for _, name := range []string{"app.example.com", "*.example.com"} {
		n, do, _ := dnsNode(t, "example.com")
		withCert(t, n, store.Domain{Names: []string{name}, HTTPS: true, Enabled: true, DNS: true})
		if w := do("PUT", "/domains/d1", "admin", domainBody(name, `,"https":true`)); w.Code != 200 {
			t.Fatalf("%s: %d %s", name, w.Code, w.Body)
		}
		if d := n.st.Snapshot().Domains[0]; !d.DNS || d.TargetHost != "10.0.0.6" {
			t.Errorf("%s: after the edit: dns %v, target %s", name, d.DNS, d.TargetHost)
		}
	}
	n, do, _ := dnsNode(t, "example.com")
	withCert(t, n, store.Domain{Names: []string{"app.example.com"}, HTTPS: true, Enabled: true, DNS: true})
	do("PUT", "/domains/d1", "admin", domainBody("app.example.com", `,"https":true,"dns":false`))
	if n.st.Snapshot().Domains[0].DNS {
		t.Error("the switch cannot be turned off")
	}
}

// TestEditWithoutToken: once the token is removed, a domain can still be edited, and
// switched off and on while its certificate is good, but nothing that needs a new
// certificate can be saved.
func TestEditWithoutToken(t *testing.T) {
	const on = `,"https":true,"dns":true,"enabled":true`
	base := store.Domain{Names: []string{"*.example.com"}, HTTPS: true, Enabled: true, DNS: true}
	plain, noHTTPS, disabled, failed, never := base, base, base, base, base
	plain.Names, plain.DNS = []string{"app.example.com"}, false
	noHTTPS.HTTPS = false
	disabled.Enabled = false
	failed.Cert.Error = "the last renewal failed"
	never.Cert.Error = "the first certificate failed"
	const good, noFiles, expired, none = 80 * 24 * time.Hour, 79 * 24 * time.Hour, -time.Hour, 0
	for name, c := range map[string]struct {
		d    store.Domain
		left time.Duration // of its certificate
		to   string
		code int
	}{
		"new target and allowlist":          {base, good, domainBody("*.example.com", on+`,"allowIPs":["203.0.113.7"]`), 200},
		"new target after a failed renewal": {failed, good, domainBody("*.example.com", on), 200},
		"new target, never had one":         {never, none, domainBody("*.example.com", on), 200},
		"new target, expired":               {base, expired, domainBody("*.example.com", on), 200},
		"new name":                          {base, good, domainBody("*.example.net", on), 400},
		"DNS switched on":                   {plain, good, domainBody("app.example.com", on), 400},
		"HTTPS switched on":                 {noHTTPS, good, domainBody("*.example.com", on), 200},
		"HTTPS switched on, expired":        {noHTTPS, expired, domainBody("*.example.com", on), 400},
		"HTTPS switched on, no certificate": {noHTTPS, none, domainBody("*.example.com", on), 400},
		"enabled":                           {disabled, good, domainBody("*.example.com", on), 200},
		"enabled, expired":                  {disabled, expired, domainBody("*.example.com", on), 400},
		"enabled, files gone":               {disabled, noFiles, domainBody("*.example.com", on), 400},
		"enabled, no certificate":           {disabled, none, domainBody("*.example.com", on), 400},
		"no certificate, but switched off":  {disabled, none, domainBody("*.example.com", `,"https":true,"enabled":false`), 200},
	} {
		n, do, _ := dnsNode(t, "example.com")
		withCert(t, n, c.d)
		_ = n.st.Update(func(st *store.State) error {
			st.Domains[0].Cert.NotAfter = time.Now().Add(c.left)
			if c.left == none {
				st.Domains[0].Cert = store.CertStatus{State: "none"}
				if c.d.Cert.Error != "" {
					st.Domains[0].Cert = store.CertStatus{State: "error", Error: c.d.Cert.Error}
				}
			}
			return nil
		})
		if c.left == none || c.left == noFiles {
			n.certs.RemoveFiles(c.d.Primary())
		}
		do("DELETE", "/dns", "admin", "")
		w := do("PUT", "/domains/d1", "admin", c.to)
		if w.Code != c.code || c.code == 400 && !strings.Contains(w.Body.String(), "add one first") {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
		// None of the accepted ones has a reason to ask Let's Encrypt.
		if d := n.st.Snapshot().Domains[0]; d.Cert.State == "pending" || d.Cert.Error != c.d.Cert.Error {
			t.Errorf("%s: a certificate was requested without a token: %+v", name, d.Cert)
		}
	}
}

// TestSavedAgainWhileWaiting: certificates are issued one at a time, and the wait can be
// minutes. Saving a failed domain again meanwhile must not request it once more, since
// Let's Encrypt limits how often the same certificate is issued.
func TestSavedAgainWhileWaiting(t *testing.T) {
	for _, hasCert := range []bool{true, false} {
		n, do, _ := dnsNode(t, "example.com")
		var tries atomic.Int32 // each one starts by reading the directory
		started, release := make(chan struct{}), make(chan struct{})
		ca := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if tries.Add(1) == 1 {
				close(started)
				<-release
			}
			http.Error(w, "no", http.StatusForbidden)
		}))
		t.Cleanup(ca.Close)
		free := sync.OnceFunc(func() { close(release) })
		t.Cleanup(free) // before the server closes, which waits for its requests
		n.cfg.ACMEDirectory = ca.URL

		d := store.Domain{Names: []string{"app.example.com"}, HTTPS: true, Enabled: true, DNS: true}
		d.Cert.Error = "Cloudflare refused the API token"
		withCert(t, n, d)
		_ = n.st.Update(func(st *store.State) error {
			if !hasCert {
				st.Domains[0].Cert.State, st.Domains[0].Cert.NotAfter = "error", time.Time{}
			}
			st.Domains = append(st.Domains, store.Domain{ID: "d0", Names: []string{"slow.example.com"}, HTTPS: true, Enabled: true, DNS: true,
				TargetKind: "address", TargetHost: "10.0.0.5", TargetPort: 80})
			return nil
		})
		if !hasCert {
			n.certs.RemoveFiles("app.example.com")
		}
		n.issueLater("d0")
		<-started

		save := func(more, want string) {
			t.Helper()
			w := do("PUT", "/domains/d1", "admin", domainBody("app.example.com", `,"dns":true`+more))
			var got store.Domain
			_ = json.Unmarshal(w.Body.Bytes(), &got)
			if w.Code != 200 || got.Cert.State != want {
				t.Errorf("certificate %v: %s: %d, state %q, want %q", hasCert, more, w.Code, got.Cert.State, want)
			}
		}
		for range 3 {
			save(`,"https":true`, "pending")
		}
		if hasCert { // switched off while it waits: it must not look requested for ever
			save(`,"https":true,"enabled":false`, "valid")
			save(`,"https":true,"enabled":true`, "valid")
			save(`,"https":false`, "valid")
			save(`,"https":true`, "valid")
		}
		free()
		for end := time.Now().Add(5 * time.Second); n.st.Snapshot().Domains[0].Cert.Error == "" && time.Now().Before(end); time.Sleep(time.Millisecond) {
		}
		_ = n.certs.Issue(context.Background(), "none", false) // waits behind any other request
		if got := tries.Load(); got != 2 {
			t.Errorf("certificate %v: %d requests, want one for each domain", hasCert, got)
		}
		if !hasCert {
			save(`,"https":true,"enabled":false`, "error")
		}
	}
	st := &store.State{DNS: &store.DNSSettings{}}
	old := store.Domain{HTTPS: true, Enabled: true, DNS: true, Cert: store.CertStatus{State: "pending"}}
	next := old
	next.Enabled = false
	if ask, err := planCert(st, &old, &next, false); ask || err != nil || next.Cert.State != "none" {
		t.Errorf("switched off without a certificate: %v, %v, %q", ask, err, next.Cert.State)
	}
	// The request that runs may still prove the names over HTTP.
	old.DNS, next.Enabled, next.Cert = false, true, old.Cert
	if ask, err := planCert(st, &old, &next, false); !ask || err != nil {
		t.Errorf("DNS switched on while a request runs: %v, %v", ask, err)
	}
}

// TestRetryAfterFailure: saving a domain whose certificate failed tries again at once
// when DNS was just switched on or the token was replaced.
func TestRetryAfterFailure(t *testing.T) {
	const old = "Cloudflare refused the API token"
	for name, before := range map[string]bool{"DNS switched on": false, "token replaced": true} {
		n, do, _ := dnsNode(t, "example.com")
		d := store.Domain{Names: []string{"app.example.com"}, HTTPS: true, Enabled: true, DNS: before}
		d.Cert.Error = old
		withCert(t, n, d)
		if w := do("PUT", "/domains/d1", "admin", domainBody("app.example.com", `,"https":true,"dns":true`)); w.Code != 200 {
			t.Fatalf("%s: %d %s", name, w.Code, w.Body)
		}
		// The attempt ends with the error of this test's Let's Encrypt.
		got := old
		for end := time.Now().Add(5 * time.Second); (got == old || got == "") && time.Now().Before(end); time.Sleep(time.Millisecond) {
			got = n.st.Snapshot().Domains[0].Cert.Error
		}
		if !strings.Contains(got, "acme") {
			t.Errorf("%s: no new attempt, the error is still %q", name, got)
		}
	}
}

// TestRefusedRestoreKeepsToken: when nginx refuses a backup, the token from before is
// put back with the domains.
func TestRefusedRestoreKeepsToken(t *testing.T) {
	n, do, ng := dnsNode(t, "example.com")
	withCert(t, n, store.Domain{Names: []string{"*.example.com"}, HTTPS: true, Enabled: true, DNS: true})
	ng.exit.Store(1)
	if w := do("PUT", "/backup", CoreUser, `{"domains":[],"dns":{"provider":"cloudflare","token":"another-token-0123456789"}}`); w.Code < 400 {
		t.Fatalf("the restore passed: %d %s", w.Code, w.Body)
	}
	if s := n.st.Snapshot(); s.DNS == nil || s.DNS.Token != fakedns.Token || len(s.Domains) != 1 {
		t.Error("the refused backup changed the settings")
	}
}

// TestWildcardConflicts: ".example.com" in another nginx file is the wildcard too.
func TestWildcardConflicts(t *testing.T) {
	_, do, ng := dnsNode(t)
	ng.out.Store("# configuration file /etc/nginx/conf.d/old.conf:\nserver { }\n    server_name .example.com;\n")
	for name, want := range map[string]bool{"*.example.com": true, "app.example.com": false} {
		got := do("POST", "/domains/conflicts", "admin", `{"names":["`+name+`"]}`).Body.String()
		if strings.Contains(got, "old.conf") != want {
			t.Errorf("%s: %s", name, got)
		}
	}
}

// TestDNSTimeLimit: with a Cloudflare that does not answer, a request of the panel ends
// in time, also for a domain with many names.
func TestDNSTimeLimit(t *testing.T) {
	n, do, _ := dnsNode(t, "example.com")
	withCert(t, n, store.Domain{Names: []string{"a.example.com", "b.example.com", "c.example.com"}, HTTPS: true, Enabled: true, DNS: true})
	quit := make(chan struct{})
	mute := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-quit:
		}
	}))
	t.Cleanup(mute.Close)
	t.Cleanup(func() { close(quit) })
	dns01.CloudflareAPI = mute.URL // dnsNode puts it back
	old := dnsLimit
	dnsLimit = 50 * time.Millisecond
	t.Cleanup(func() { dnsLimit = old })
	for _, c := range [][3]string{
		{"POST", "/domains/d1/probe", ""},
		{"PUT", "/dns", `{"token":"` + fakedns.Token + `","names":["a.example.com"]}`},
	} {
		got := make(chan string, 1)
		go func() { got <- do(c[0], c[1], "admin", c[2]).Body.String() }()
		select {
		case s := <-got:
			if !strings.Contains(s, "cannot be reached") {
				t.Errorf("%s: %s", c[1], s)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("%s still waits after 5 seconds", c[1])
		}
	}
}

// TestNewDomainShowsItIsWaiting: one certificate is issued at a time, and one proven
// through DNS takes a while. A new domain behind it must not look as if nobody asked.
func TestNewDomainShowsItIsWaiting(t *testing.T) {
	n, do, _ := dnsNode(t, "example.com")
	withCert(t, n, store.Domain{Names: []string{"old.example.com"}, DNS: true}) // also saves a token
	for _, c := range [][2]string{{"false", "none"}, {"true", "pending"}} {
		var d store.Domain
		w := do("POST", "/domains", "admin", domainBody("https-"+c[0]+".example.com", `,"dns":true,"https":`+c[0]))
		_ = json.Unmarshal(w.Body.Bytes(), &d)
		if w.Code != http.StatusCreated || d.Cert.State != c[1] {
			t.Errorf("https %s: %d, state %q, want %q", c[0], w.Code, d.Cert.State, c[1])
		}
	}
	// Let the request end before the folders of this test go.
	for end := time.Now().Add(5 * time.Second); n.st.Snapshot().Domains[2].Cert.Error == "" && time.Now().Before(end); time.Sleep(time.Millisecond) {
	}
}
