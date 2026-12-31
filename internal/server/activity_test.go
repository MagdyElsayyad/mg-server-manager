package server

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"servergate/internal/audit"
	"servergate/internal/config"
	"servergate/internal/fleet"
	"servergate/internal/store"

	"golang.org/x/crypto/bcrypt"
)

// activityServer is a gate with a data folder and a small fake server behind it.
func activityServer(t *testing.T, ctx context.Context) (h http.Handler, s *Server, dir string) {
	t.Helper()
	dir = t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	hash, _ := bcrypt.GenerateFromPassword([]byte("test-password-123"), bcrypt.MinCost)
	_ = st.Update(func(s *store.State) error {
		s.Users = []store.User{{Name: "admin", PassHash: string(hash)}}
		s.Servers = []store.Agent{{ID: "srv1", Name: "web-2", Address: "203.0.113.20", Port: 7443}}
		s.Domains = []store.Domain{{ID: "dom1", Names: []string{"demo.example.com"}}}
		s.Apps = []store.App{{ID: "demoapp1", Name: "demo", WebhookSecret: "hook-secret", Targets: []store.AppTarget{
			{ID: "t1", Server: "srv1", Dir: "/srv/demo"}, {ID: "t2", Server: "local", Dir: "/srv/demo"}}}}
		return nil
	})
	fl, err := fleet.New(st, "test")
	if err != nil {
		t.Fatal(err)
	}
	gone := map[string]bool{}
	n := http.NewServeMux()
	n.HandleFunc("GET /containers/{id}", func(w http.ResponseWriter, r *http.Request) {
		if gone[r.PathValue("id")] || r.PathValue("id") != "0123456789ab" {
			writeErr(w, http.StatusNotFound, "no such container")
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"name": "demo-web"})
	})
	n.HandleFunc("POST /containers/{id}/{action}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	n.HandleFunc("DELETE /containers/{id}", func(w http.ResponseWriter, r *http.Request) {
		gone[r.PathValue("id")] = true
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	n.HandleFunc("POST /domains", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusCreated, store.Domain{ID: "dom2", Names: []string{"new.example.com"}})
	})
	n.HandleFunc("DELETE /domains/{id}", func(w http.ResponseWriter, r *http.Request) {
		writeErr(w, http.StatusBadGateway, "nginx is not running")
	})
	n.HandleFunc("GET /overview", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"host":{"hostname":"core-1"}}`)
	})
	n.HandleFunc("GET /metrics/memory", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"pm2":[{"pid":1200,"uid":1000,"home":"/home/demo/.pm2"},{"pid":3400,"uid":1001,"home":"/home/shop/.pm2"}]}`)
	})
	n.HandleFunc("POST /pm2/{daemon}/{id}/{action}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	n.HandleFunc("PUT /alerts/settings", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	s = New(ctx, Deps{Config: &config.Config{DataDir: dir}, Store: st, Node: n, Fleet: fl,
		ACME: func(w http.ResponseWriter, r *http.Request) {}, Static: fstest.MapFS{"index.html": {Data: []byte("ui")}}, Version: "test"})
	return s.Handler(), s, dir
}

func entries(t *testing.T, s *Server) []audit.Entry {
	t.Helper()
	list, _, err := s.acts.log.Page(audit.Filter{Limit: 200})
	if err != nil {
		t.Fatal(err)
	}
	return list
}

// newestEntry is the newest entry, checked to be the only one since there were n.
func newestEntry(t *testing.T, s *Server, n int) audit.Entry {
	t.Helper()
	list := entries(t, s)
	if len(list) != n+1 {
		t.Fatalf("%d entries, want %d: %+v", len(list), n+1, list)
	}
	return list[0]
}

func TestActivityNames(t *testing.T) {
	h, s, _ := activityServer(t, context.Background())
	c := login(t, h)
	if e := newestEntry(t, s, 0); e.Action != "Signed in" || e.User != "admin" || !e.OK || e.IP != "127.0.0.1" {
		t.Fatalf("sign-in: %+v", e)
	}
	for _, x := range []struct {
		method, path, body string
		server, action     string
		ok                 bool
	}{
		{"POST", "/api/s/local/containers/0123456789ab/stop", "{}", "local", "Stopped container demo-web", true},
		// Its name is gone with it, so it must have been looked up before.
		{"DELETE", "/api/s/local/containers/0123456789ab", "", "local", "Deleted container demo-web", true},
		{"POST", "/api/s/local/containers/ffffffffffff/start", "{}", "local", "Started container ffffffffffff", true},
		{"POST", "/api/s/srv1/containers/0123456789ab/stop", "{}", "srv1", "Tried to stop container 0123456789ab", false},
		{"POST", "/api/s/local/domains", `{"names":["new.example.com"]}`, "local", "Added domain new.example.com", true},
		{"DELETE", "/api/s/local/domains/dom1", "", "local", "Tried to delete domain demo.example.com", false},
		{"POST", "/api/s/local/new/feature?token=query-secret", "{}", "local", "POST /api/s/local/new/feature", false},
		{"POST", "/api/s/local/pm2/1200/0/stop", `{"name":"api"}`, "local", "Stopped PM2 app number 0 of the PM2 in /home/demo/.pm2", true},
		{"POST", "/api/s/local/pm2/3400/0/stop", `{"name":"api"}`, "local", "Stopped PM2 app number 0 of the PM2 in /home/shop/.pm2", true},
		{"POST", "/api/s/srv1/pm2/1200/0/stop", `{"name":"api"}`, "srv1", "Tried to stop PM2 app number 0 of the PM2 with process ID 1200", false},
		{"PUT", "/api/security/allowlist", `{"allowlist":["127.0.0.1"]}`, "", "Changed the allowlist", true},
		{"PUT", "/api/security/cloudflare", `{"enabled":true}`, "", "Switched Cloudflare trust on", true},
		{"POST", "/api/apps/demoapp1/auto", `{"on":false}`, "", "Switched auto-deploy of app demo off", true},
		{"DELETE", "/api/apps/demoapp1/targets/t2", "", "local", "Removed /srv/demo of app demo", true},
		{"POST", "/api/apps/demoapp1/targets", `{"server":"local","dir":"/srv/demo2"}`, "local", "Added a server to app demo: /srv/demo2", true},
		{"GET", "/api/servers/srv1/token", "", "srv1", "Viewed the install token of server web-2", true},
		{"POST", "/api/servers", `{"name":"web-3","address":"203.0.113.21","port":7443}`, "*", "Added server web-3", true},
		{"DELETE", "/api/servers/srv1", "", "srv1", "Removed server web-2", true},
		{"DELETE", "/api/apps/demoapp1", "", "", "Deleted app demo", true},
		{"POST", "/api/logout", "{}", "", "Signed out", true},
	} {
		n := len(entries(t, s))
		do(h, c, x.method, x.path, x.body)
		e := newestEntry(t, s, n)
		if x.server == "*" && e.Server != "" && e.Name == "web-3" {
			e.Server = "*"
		}
		if e.Action != x.action || e.User != "admin" || e.Server != x.server || e.OK != x.ok || (e.Name == "") != (e.Server == "") {
			t.Errorf("%s %s: %+v", x.method, x.path, e)
		}
	}
}

// The page's filter finds a server by the name the panel shows, also the core's own.
func TestActivityFindsTheCoreByName(t *testing.T) {
	h, _, _ := activityServer(t, context.Background())
	c := login(t, h)
	do(h, c, "POST", "/api/s/local/containers/0123456789ab/stop", "{}")
	var got struct{ Entries []audit.Entry }
	_ = json.Unmarshal(do(h, c, "GET", "/api/activity?q=core-1", "").Body.Bytes(), &got)
	if len(got.Entries) != 1 || got.Entries[0].Name != "core-1" {
		t.Fatalf("filter by the core's name: %+v", got.Entries)
	}
}

func TestActivityLeavesOut(t *testing.T) {
	h, s, _ := activityServer(t, context.Background())
	c := login(t, h)
	do(h, c, "GET", "/api/apps", "")
	do(h, c, "GET", "/api/servers", "")
	do(h, c, "POST", "/api/s/local/domains/conflicts", "{}")
	do(h, nil, "POST", "/api/s/local/containers/0123456789ab/stop", "{}") // refused: no session
	do(h, nil, "POST", "/api/logout", "{}")
	do(h, nil, "GET", "/api/servers/srv1/token", "")
	do(h, nil, "POST", "/hooks/nosuchapp", "{}")
	if list := entries(t, s); len(list) != 1 {
		t.Fatalf("%+v", list)
	}
	// An app's page shows its webhook secret and asks again every few seconds: one line.
	for range 3 {
		do(h, c, "GET", "/api/apps/demoapp1", "")
	}
	if e := newestEntry(t, s, 1); e.Action != "Opened app demo, which shows its webhook secret" {
		t.Fatalf("%+v", e)
	}
	// Coming back after a while is another visit, and so is another sign-in.
	s.acts.mu.Lock()
	for k, at := range s.acts.seen {
		if strings.Contains(k, c.Value) {
			t.Error("a session token is kept")
		}
		s.acts.seen[k] = at.Add(-visitGap - time.Second)
	}
	s.acts.mu.Unlock()
	do(h, c, "GET", "/api/apps/demoapp1", "")
	newestEntry(t, s, 2)
	c = login(t, h)
	do(h, c, "GET", "/api/apps/demoapp1", "")
	if e := newestEntry(t, s, 4); e.Action != "Opened app demo, which shows its webhook secret" {
		t.Fatalf("%+v", e)
	}
}

// What people type into forms never reaches the file.
func TestActivityKeepsNoSecrets(t *testing.T) {
	h, s, dir := activityServer(t, context.Background())
	do(h, nil, "POST", "/api/login", `{"username":"admin","password":"secret-1"}`)
	do(h, nil, "POST", "/api/login", `{"username":"secret-2","password":"x"}`)
	do(h, nil, "POST", "/api/login", `{"username":"`+strings.Repeat("secret-3", 1000)+`","password":"x"}`)
	do(h, nil, "POST", "/api/login", strings.Repeat(" ", 5000)+`{"username":"admin","password":"secret-1"}`)
	c := login(t, h)
	do(h, c, "POST", "/api/apps", `{"name":"shop","repo":"https://127.0.0.1:1/a/shop.git","branch":"main","auth":"token","token":"secret-4","env":[{"name":"KEY","value":"secret-5","secret":true}]}`)
	do(h, c, "PUT", "/api/s/local/alerts/settings", `{"smtpPass":"secret-6","webhookURL":"https://hooks.example.com/secret-7"}`)
	do(h, c, "POST", "/api/backup", `{"password":"secret-8","passphrase":"secret-9-long-passphrase"}`)
	do(h, c, "GET", "/api/servers/srv1/token?x=secret-10", "")
	do(h, nil, "POST", "/hooks/demoapp1?x=secret-11", `{"secret-12":1}`)
	s.acts.log.Flush()

	b, err := os.ReadFile(filepath.Join(dir, "activity.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	snap := s.st.Snapshot()
	for _, bad := range []string{"secret-", "test-password", "sga1.", c.Value, snap.Servers[0].Secret, snap.App("demoapp1").WebhookSecret} {
		if bad != "" && strings.Contains(string(b), bad) {
			t.Errorf("the log holds %q:\n%s", bad, b)
		}
	}
	for _, want := range []string{"Added app shop", "Changed the alert settings", "Tried to download a settings backup", "Refused a webhook for app demo",
		`"user":"admin","ip":"127.0.0.1","action":"Failed to sign in"`, `"user":"unknown","ip":"127.0.0.1","action":"Failed to sign in"`,
		`"user":"unknown","ip":"127.0.0.1","action":"Failed to sign in with an oversized request"`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("no %q in\n%s", want, b)
		}
	}
	// admin, unknown, and oversized twice: the second is counted
	if strings.Count(string(b), "Failed to sign in") != 4 || !strings.Contains(string(b), `oversized request","status":401,"ok":false,"again":1`) {
		t.Errorf("sign-ins:\n%s", b)
	}
}

// A sign-in with a second step answers the password with 200 and no session.
func TestActivityTwoStepSignIn(t *testing.T) {
	_, s, _ := activityServer(t, context.Background())
	h := s.record(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Username, Code string }
		if err := readJSON(r, &in); err != nil || in.Username != "admin" {
			t.Errorf("the handler got another body: %+v %v", in, err)
		}
		if in.Code != "" {
			s.setSession(w, r, "admin")
		}
		writeJSON(w, http.StatusOK, map[string]bool{"needCode": in.Code == ""})
	}))
	do(h, nil, "POST", "/api/login", `{"username":"admin","password":"x"}`)
	if e := newestEntry(t, s, 0); e.Action != "Began to sign in: another step is needed" || e.User != "admin" {
		t.Fatalf("first step: %+v", e)
	}
	do(h, nil, "POST", "/api/login", `{"username":"admin","password":"x","code":"123456"}`)
	if e := newestEntry(t, s, 1); e.Action != "Signed in" || e.User != "admin" {
		t.Fatalf("second step: %+v", e)
	}
}

// Or it answers 401 and asks for the code: only a wrong code is a failed sign-in.
func TestActivitySignInAsksForCode(t *testing.T) {
	var s *Server
	signIn := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Username, Password, Code string }
		if err := readJSON(r, &in); err != nil {
			t.Error(err)
		}
		switch {
		case in.Password != "x":
			writeErr(w, http.StatusUnauthorized, "wrong username or password")
		case in.Code != "123456":
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "enter the code", "needCode": true})
		default:
			s.setSession(w, r, "admin")
			writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		}
	})
	for _, x := range []struct {
		body, action string
		ok           bool
	}{
		{`{"username":"admin","password":"x"}`, "Began to sign in: another step is needed", true},
		{`{"username":"admin","password":"x","code":"000000"}`, "Gave the right password, but the two-factor code was refused", false},
		{`{"username":"admin","password":"x","code":"123456"}`, "Signed in", true},
		{`{"username":"admin","password":"wrong"}`, "Failed to sign in", false},
	} {
		_, s, _ = activityServer(t, context.Background()) // a new log: repeated failures share a line
		do(s.record(signIn), nil, "POST", "/api/login", x.body)
		if e := newestEntry(t, s, 0); e.Action != x.action || e.OK != x.ok || e.User != "admin" {
			t.Fatalf("%s: %+v", x.body, e)
		}
	}

	// The handler reads more of a body than the log does: a wrong code behind padding
	// is still a failure.
	_, s, _ = activityServer(t, context.Background())
	do(s.record(signIn), nil, "POST", "/api/login", strings.Repeat(" ", 5000)+`{"username":"admin","password":"x","code":"000000"}`)
	if e := newestEntry(t, s, 0); e.Action != "Failed to sign in with an oversized request" || e.OK {
		t.Fatalf("padded: %+v", e)
	}

	// The password without the code, from many addresses, cannot flood the log.
	_, s, _ = activityServer(t, context.Background())
	h := s.record(signIn)
	for i := range 100 {
		req := httptest.NewRequest("POST", "/api/login", strings.NewReader(`{"username":"admin","password":"x"}`))
		req.RemoteAddr = fmt.Sprintf("198.51.100.%d:1234", i)
		h.ServeHTTP(httptest.NewRecorder(), req)
	}
	if n := len(entries(t, s)); n != 60 {
		t.Fatalf("%d lines from 100 addresses", n)
	}
}

func TestActivityWebhook(t *testing.T) {
	h, s, _ := activityServer(t, context.Background())
	send := func(event, secret string) int {
		body := `{"zen":"x"}`
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write([]byte(body))
		req := httptest.NewRequest("POST", "/hooks/demoapp1", strings.NewReader(body))
		req.RemoteAddr = "198.51.100.9:1234"
		req.Header.Set("X-GitHub-Event", event)
		req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	for range 4 {
		if code := send("ping", "hook-secret"); code != http.StatusOK {
			t.Fatalf("ping: %d", code)
		}
	}
	if e := newestEntry(t, s, 0); e.Action != "Received a webhook for app demo, nothing to deploy" || e.User != "webhook" || e.IP != "198.51.100.9" {
		t.Fatalf("%+v", e)
	}
	for range 4 {
		send("ping", "wrong")
	}
	if e := newestEntry(t, s, 1); e.Action != "Refused a webhook for app demo" || e.OK {
		t.Fatalf("%+v", e)
	}
	push := s.record(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusAccepted) }))
	do(push, nil, "POST", "/hooks/demoapp1", "{}")
	if e := newestEntry(t, s, 2); e.Action != "Started a deploy of app demo after a push" {
		t.Fatalf("%+v", e)
	}
}

func TestActivityDeploy(t *testing.T) {
	_, s, _ := activityServer(t, context.Background())
	c := &http.Cookie{Name: cookieName, Value: s.sessions.Create("admin")}
	h := s.record(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusAccepted, map[string]any{"servers": 2})
	}))
	do(h, c, "POST", "/api/apps/demoapp1/deploy", "{}")
	if e := newestEntry(t, s, 0); e.Action != "Started a deploy of app demo to 2 places" {
		t.Fatalf("%+v", e)
	}
}

// Some answers are a 200 whatever came of it: the outcome is in their body.
func TestActivityOutcomeInAnswer(t *testing.T) {
	_, s, _ := activityServer(t, context.Background())
	c := &http.Cookie{Name: cookieName, Value: s.sessions.Create("admin")}
	id := strings.Repeat("0123456789abcdef", 4) // an unnamed volume
	many := strings.Repeat(`"`+id+`",`, 99) + `"` + id + `"`
	for _, x := range []struct {
		path, answer, action string
		ok                   bool
	}{
		{"/api/apps/demoapp1/check", `{"head":"abc","ok":true}`, "Checked app demo for new commits", true},
		{"/api/apps/demoapp1/check", `{"error":"` + strings.Repeat("x", 5000) + `","ok":false}`, "Tried to check app demo for new commits", false},
		{"/api/s/local/nginx/test", `{"ok":true,"output":""}`, "Tested the nginx config", true},
		{"/api/s/local/nginx/test", `{"ok":false,"output":"emerg"}`, "Tested the nginx config: it has problems", false},
		{"/api/s/local/domains/dom1/probe", `[{"name":"a","ok":true}]`, "Checked whether demo.example.com reaches the server", true},
		{"/api/s/local/domains/dom1/probe", `[{"name":"a","ok":true},{"name":"b","ok":false}]`, "Checked whether demo.example.com reaches the server: not every name does", false},
		{"/api/restore", `{"apps":1,"ok":true,"servers":[{"ok":true}]}`, "Restored a settings backup", true},
		{"/api/restore", `{"apps":1,"ok":true,"servers":[{"ok":true},{"ok":false}]}`, "Restored a settings backup, but not the domains of 1 server", true},
		{"/api/s/local/docker/cleanup", `{"reclaimed":5,"volumes":[],"errors":[]}`, "Cleaned up Docker", true},
		{"/api/s/local/docker/cleanup", `{"reclaimed":5,"volumes":["db-data","` + id + `"],"errors":["volume x: in use"]}`,
			"Cleaned up Docker (1 problem), deleted 2 volumes: db-data, 0123456789ab", true},
		{"/api/s/local/docker/cleanup", `{"reclaimed":0,"volumes":[],"errors":["volume x: in use"]}`, "Tried to clean up Docker (1 problem)", false},
		{"/api/s/local/docker/cleanup", `{"reclaimed":0,"volumes":[` + many + `],"errors":[]}`, "Cleaned up Docker, deleted 100 volumes: 0123456789ab, *", true},
	} {
		h := s.record(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, x.answer) }))
		n := len(entries(t, s))
		do(h, c, "POST", x.path, "{}")
		e := newestEntry(t, s, n)
		want, long := strings.CutSuffix(x.action, "*")
		if e.OK != x.ok || e.Status != http.StatusOK || !strings.HasPrefix(e.Action, want) || !long && e.Action != want {
			t.Errorf("%s: %+v, want %q", x.path, e, x.action)
		}
	}
}

// When the client goes away, the node's calls are cut off and it answers with an error
// nobody gets, while Docker may well finish: the log must not say that it failed.
func TestActivityClientGone(t *testing.T) {
	_, s, _ := activityServer(t, context.Background())
	for _, x := range []struct {
		code   int
		action string
	}{
		{http.StatusBadGateway, "Asked to delete container demo-web"},
		{http.StatusOK, "Deleted container demo-web"},
	} {
		ctx, leave := context.WithCancel(context.Background())
		h := s.record(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			leave()
			writeJSON(w, x.code, map[string]string{})
		}))
		req := httptest.NewRequestWithContext(ctx, "DELETE", "/api/s/local/containers/0123456789ab", nil)
		req.RemoteAddr = "127.0.0.1:1234"
		req.AddCookie(&http.Cookie{Name: cookieName, Value: s.sessions.Create("admin")})
		n := len(entries(t, s))
		h.ServeHTTP(httptest.NewRecorder(), req)
		if e := newestEntry(t, s, n); e.Action != x.action || e.OK != (x.code == http.StatusOK) || !e.OK && e.Status != 0 {
			t.Errorf("%d: %+v", x.code, e)
		}
	}
}

// Answers that stream keep streaming through the recorder.
func TestActivityStreams(t *testing.T) {
	_, s, _ := activityServer(t, context.Background())
	for name, flush := range map[string]func(http.ResponseWriter){
		"Flusher":            func(w http.ResponseWriter) { w.(http.Flusher).Flush() },
		"ResponseController": func(w http.ResponseWriter) { _ = http.NewResponseController(w).Flush() },
	} {
		t.Run(name, func(t *testing.T) {
			got, done := make(chan struct{}), make(chan struct{})
			srv := httptest.NewServer(s.record(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.WriteString(w, "first\n")
				flush(w)
				select {
				case <-got:
				case <-time.After(10 * time.Second):
					t.Error("the first line was held back")
				}
				close(done)
			})))
			defer srv.Close()
			req, _ := http.NewRequest("POST", srv.URL+"/api/s/local/stream", nil)
			req.AddCookie(&http.Cookie{Name: cookieName, Value: s.sessions.Create("admin")})
			resp, err := srv.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if line, _ := bufio.NewReader(resp.Body).ReadString('\n'); line != "first\n" {
				t.Fatalf("read %q", line)
			}
			close(got)
			<-done
		})
	}
}

// Restarting the gate's own container ends the gate before Docker answers.
func TestActivityAtShutdown(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	_, s, _ := activityServer(t, ctx)
	c := &http.Cookie{Name: cookieName, Value: s.sessions.Create("admin")}
	h := s.record(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stop()
		for end := time.Now().Add(10 * time.Second); len(entries(t, s)) == 0 && time.Now().Before(end); {
			time.Sleep(time.Millisecond)
		}
	}))
	do(h, c, "POST", "/api/s/local/containers/0123456789ab/restart", "{}")
	if e := newestEntry(t, s, 0); e.Action != "Asked to restart container demo-web" || e.Status != 0 || e.OK {
		t.Fatalf("%+v", e)
	}
}

// A log that cannot be written stops no action, and the page says so.
func TestActivityCannotWrite(t *testing.T) {
	h, s, dir := activityServer(t, context.Background())
	if err := os.Mkdir(filepath.Join(dir, "activity.jsonl"), 0o700); err != nil {
		t.Fatal(err)
	}
	c := login(t, h)
	if r := do(h, c, "POST", "/api/s/local/containers/0123456789ab/stop", "{}"); r.Code != http.StatusOK {
		t.Fatalf("stop: %d %s", r.Code, r.Body)
	}
	if s.acts.log.Err() == nil {
		t.Fatal("the problem is not kept")
	}
}

func TestActivityAPI(t *testing.T) {
	h, s, _ := activityServer(t, context.Background())
	if r := do(h, nil, "GET", "/api/activity", ""); r.Code != http.StatusUnauthorized {
		t.Fatalf("without a session: %d", r.Code)
	}
	c := login(t, h)
	do(h, c, "POST", "/api/s/local/containers/0123456789ab/stop", "{}")
	do(h, c, "POST", "/api/s/local/containers/0123456789ab/start", "{}")
	get := func(q string) (out struct {
		Entries []audit.Entry
		More    bool
	}) {
		t.Helper()
		r := do(h, c, "GET", "/api/activity?"+q, "")
		if r.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", q, r.Code, r.Body)
		}
		if err := json.Unmarshal(r.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	p := get("limit=1")
	if len(p.Entries) != 1 || !p.More || p.Entries[0].Action != "Started container demo-web" {
		t.Fatalf("%+v", p)
	}
	id, _ := json.Marshal(p.Entries[0].ID)
	if p = get("server=local&q=STOP&before=" + string(id)); len(p.Entries) != 1 || p.More || p.Entries[0].Action != "Stopped container demo-web" {
		t.Fatalf("%+v", p)
	}
	if p = get("q=nothing"); p.Entries == nil || len(p.Entries) != 0 {
		t.Fatalf("no match must be an empty list: %+v", p)
	}
	for _, q := range []string{"before=x", "before=-1", "limit=x", "q=" + strings.Repeat("x", 500)} {
		if r := do(h, c, "GET", "/api/activity?"+q, ""); r.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", q, r.Code)
		}
	}
	if n := len(entries(t, s)); n != 3 {
		t.Fatalf("reading the log added to it: %d entries", n)
	}
}

// Every deed must read well once done, and be a route that exists.
func TestActivityDeeds(t *testing.T) {
	src := ""
	for _, f := range []string{"routes.go", "../node/node.go"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		src += string(b)
	}
	for _, d := range deeds {
		if verb, _, _ := strings.Cut(d.do, " "); d.do != "" && verbs[verb] == "" {
			t.Errorf("no past tense for %q", d.do)
		}
		// The variables have other names in the routes, and some routes take the action as one.
		method, path, _ := strings.Cut(d.route, " ")
		found := false
		for _, line := range strings.Split(src, "\n") {
			_, line, _ = strings.Cut(line, `m.HandleFunc("`+method+" ")
			route, _, ok := strings.Cut(line, `"`)
			a, b := strings.Split(route, "/"), strings.Split(path, "/")
			if !ok || len(a) != len(b) {
				continue
			}
			same := true
			for i := range a {
				same = same && (a[i] == b[i] || strings.HasPrefix(a[i], "{"))
			}
			found = found || same
		}
		if !found {
			t.Errorf("no route %s", d.route)
		}
	}
}

// With the real two-factor sign-in: whoever has the password but not the code must stand
// out from wrong passwords, also after strangers used up the hour's lines.
func TestActivityTwoFactorSignIn(t *testing.T) {
	r := newTFARig(t)
	r.s.acts = newActivity(context.Background(), t.TempDir())
	c, secret, _ := r.enable()
	for i := range 100 {
		r.signIn(fmt.Sprintf("192.0.2.%d", i), "wrong-password", "")
	}
	if a := r.signIn("198.51.100.9", testPass, r.wrong(secret)); a.code != http.StatusUnauthorized || !a.body.NeedCode {
		t.Fatalf("wrong code: %d %s", a.code, a.raw)
	}
	r.signIn("203.0.113.1", testPass, "")
	r.signIn("203.0.113.1", testPass, r.code(secret))
	if a := r.call("203.0.113.1", c, "POST", "/api/2fa/disable", map[string]string{"password": testPass, "code": r.code(secret)}); a.code != http.StatusOK {
		t.Fatalf("disable: %d %s", a.code, a.raw)
	}
	list := entries(t, r.s)
	find := func(ip, action string) *audit.Entry {
		for i := range list {
			if list[i].IP == ip && list[i].Action == action {
				return &list[i]
			}
		}
		return nil
	}
	if e := find("198.51.100.9", "Gave the right password, but the two-factor code was refused"); e == nil || e.User != "admin" || e.OK || e.Status != http.StatusUnauthorized {
		t.Errorf("the wrong code is not its own line: %+v", list)
	}
	if find("198.51.100.9", "Failed to sign in") != nil {
		t.Error("the wrong code is also listed as a wrong password")
	}
	for _, action := range []string{"Switched two-factor sign-in on", "Started setting up two-factor sign-in", "Switched two-factor sign-in off", "Signed in"} {
		if e := find("203.0.113.1", action); e == nil || !e.OK || e.User != "admin" {
			t.Errorf("no %q in %+v", action, list)
		}
	}
	if find("203.0.113.1", "Failed to sign in") != nil {
		t.Errorf("an ordinary two-factor sign-in is listed as a failure: %+v", list)
	}
}

// The uptime checks are named by their address, which a removed check no longer has.
func TestActivityUptime(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	h, s, _ := activityServer(t, ctx)
	_ = s.st.Update(func(st *store.State) error {
		st.Uptime = &store.UptimeSettings{Checks: []store.UptimeCheck{
			{ID: "dom1check", Kind: "domain", Server: "srv1", URL: "https://demo.example.com/"}}}
		return nil
	})
	s.StartUptime(ctx)
	c := login(t, h)
	for _, x := range []struct {
		method, path, body string
		action, server     string
	}{
		{"POST", "/api/uptime/checks", `{"url":"https://status.example.com/health?key=secret-q"}`, "Added status.example.com/health to the uptime checks", ""},
		{"POST", "/api/uptime/checks", `{"url":"ftp://status.example.com/"}`, "Tried to add an address to the uptime checks", ""},
		{"POST", "/api/uptime/watch", `{"names":[]}`, "Tried to start watching domains and sites", ""},
		{"PUT", "/api/uptime/checks/{new}", `{"mute":true}`, "Changed the uptime check of status.example.com/health", ""},
		{"DELETE", "/api/uptime/checks/{new}", "", "Stopped watching status.example.com/health", ""},
		{"DELETE", "/api/uptime/checks/{new}", "", "Tried to stop watching an address", ""},
		{"DELETE", "/api/uptime/checks/dom1check", "", "Stopped watching demo.example.com", "srv1"},
	} {
		n := len(entries(t, s))
		if strings.Contains(x.path, "{new}") {
			id := ""
			for _, v := range s.uptime.m.Status().Checks {
				if v.Kind == "url" {
					id = v.ID
				}
			}
			if id == "" {
				id = "gone1234"
			}
			x.path = strings.Replace(x.path, "{new}", id, 1)
		}
		do(h, c, x.method, x.path, x.body)
		e := newestEntry(t, s, n)
		if e.Action != x.action || e.Server != x.server || strings.Contains(e.Action, "secret") {
			t.Errorf("%s %s: %+v", x.method, x.path, e)
		}
		if x.server == "srv1" && e.Name != "web-2" {
			t.Errorf("server name: %+v", e)
		}
	}
}
