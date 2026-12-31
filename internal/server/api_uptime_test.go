package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"servergate/internal/store"
	"servergate/internal/uptime"
)

// uptimeNode serves the lists a node has. "web1" is an agent that is not linked.
func uptimeNode() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /domains", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"domains":[
			{"id":"1","names":["shop.example.com","www.shop.example.com"],"https":true,"enabled":true,"cert":{"state":"pending","notAfter":"2027-05-01T00:00:00Z"}},
			{"id":"2","names":["new.example.com"],"https":true,"enabled":true,"cert":{"state":"none","notAfter":"0001-01-01T00:00:00Z"}},
			{"id":"3","names":["off.example.com"],"enabled":false}]}`)
	})
	m.HandleFunc("GET /nginx/sites", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"sites":[{"names":["blog.example.com","*.blog.example.com"],"file":"/etc/nginx/conf.d/blog.conf","https":false,"targets":[]},
			{"names":["docs.example.com","help.example.com"],"file":"/etc/nginx/conf.d/http.conf","https":false,"targets":[]},
			{"names":["docs.example.com"],"file":"/etc/nginx/conf.d/docs.conf","https":true,"targets":[]}]}`)
	})
	return m
}

func TestUptimeAPI(t *testing.T) {
	h, s := newTestServer(t)
	c := login(t, h)
	if r := do(h, c, "GET", "/api/uptime", ""); r.Code != http.StatusServiceUnavailable {
		t.Fatalf("before the start: %d", r.Code)
	}
	s.node = uptimeNode()
	_ = s.st.Update(func(st *store.State) error {
		st.Servers = []store.Agent{{ID: "web1", Name: "web-1", Address: "203.0.113.9", Port: 7443}}
		return nil
	})
	// Not running: this test looks at the API, and must not open anything.
	s.uptime.m = uptime.New(s.st, uptimeSource{s}, filepath.Join(t.TempDir(), "uptime.json.gz"), s.notifyUptime)

	for _, x := range [][2]string{{"GET", "/api/uptime"}, {"GET", "/api/uptime/names"}, {"POST", "/api/uptime/watch"}, {"POST", "/api/uptime/checks"},
		{"PUT", "/api/uptime/checks/x"}, {"DELETE", "/api/uptime/checks/x"}} {
		if r := do(h, nil, x[0], x[1], "{}"); r.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without a session: %d", x[0], x[1], r.Code)
		}
	}

	r := do(h, c, "GET", "/api/uptime/names", "")
	var names struct {
		Names  []uptime.Candidate
		Unread []uptime.Unread
	}
	if err := json.Unmarshal(r.Body.Bytes(), &names); err != nil || r.Code != 200 {
		t.Fatalf("names: %d %s", r.Code, r.Body)
	}
	got := map[string]uptime.Candidate{}
	for _, n := range names.Names {
		got[n.Name] = n
	}
	// HTTPS while the certificate is renewed, but not before there is one. A site with
	// separate blocks for HTTP and HTTPS is an HTTPS site.
	if len(got) != 6 || !got["docs.example.com"].HTTPS || got["help.example.com"].HTTPS || !got["shop.example.com"].HTTPS || got["new.example.com"].HTTPS || got["blog.example.com"].Kind != "site" ||
		got["www.shop.example.com"].Primary != "shop.example.com" {
		t.Fatalf("names: %+v", names.Names)
	}
	if len(names.Unread) != 1 || names.Unread[0].ServerName != "web-1" {
		t.Fatalf("unread: %+v", names.Unread)
	}

	r = do(h, c, "POST", "/api/uptime/watch", `{"names":[{"server":"local","name":"shop.example.com"},{"server":"local","name":"blog.example.com"}]}`)
	if r.Code != 200 || !strings.Contains(r.Body.String(), `"url":"https://shop.example.com/"`) || !strings.Contains(r.Body.String(), `"url":"http://blog.example.com/"`) {
		t.Fatalf("watch: %d %s", r.Code, r.Body)
	}
	for _, body := range []string{`{"names":[]}`, `{"names":[{"server":"local","name":"off.example.com"}]}`, `{"names":[{"server":"nope","name":"shop.example.com"}]}`, `nonsense`} {
		if r := do(h, c, "POST", "/api/uptime/watch", body); r.Code != http.StatusBadRequest {
			t.Errorf("watch %s: %d %s", body, r.Code, r.Body)
		}
	}
	for _, body := range []string{`{}`, `{"url":"ftp://example.com"}`, `{"url":"https://a:hush@example.com"}`, `{"url":"https://example.com","expect":99}`} {
		r := do(h, c, "POST", "/api/uptime/checks", body)
		if r.Code != http.StatusBadRequest || strings.Contains(r.Body.String(), "hush") {
			t.Errorf("add %s: %d %s", body, r.Code, r.Body)
		}
	}
	if r := do(h, c, "POST", "/api/uptime/checks", `{"url":"https://status.example.com/ping","expect":204}`); r.Code != 200 {
		t.Fatalf("add: %d %s", r.Code, r.Body)
	}
	checks := s.st.Snapshot().Uptime.Checks
	if len(checks) != 3 || checks[2].Expect != 204 || checks[2].Kind != "url" {
		t.Fatalf("saved: %+v", checks)
	}
	path := "/api/uptime/checks/" + checks[0].ID
	if r := do(h, c, "PUT", path, `{"path":"/health","expect":200,"mute":true,"url":"https://evil.example/"}`); r.Code != 200 {
		t.Fatalf("edit: %d %s", r.Code, r.Body)
	}
	// A watched domain keeps its host.
	if x := s.st.Snapshot().Uptime.Checks[0]; x.URL != "https://shop.example.com/health" || x.Expect != 200 || !x.Mute {
		t.Fatalf("edited: %+v", x)
	}
	if r := do(h, c, "PUT", path, `{"path":"@evil.example/"}`); r.Code != http.StatusBadRequest {
		t.Fatalf("bad path: %d", r.Code)
	}
	if r := do(h, c, "DELETE", path, ""); r.Code != 200 || strings.Contains(r.Body.String(), "shop.example.com") {
		t.Fatalf("remove: %d %s", r.Code, r.Body)
	}
	if r := do(h, c, "DELETE", path, ""); r.Code != http.StatusNotFound {
		t.Fatalf("remove twice: %d", r.Code)
	}
}

func TestUptimeBackup(t *testing.T) {
	h, s := newTestServer(t)
	c := login(t, h)
	_ = s.st.Update(func(st *store.State) error {
		st.Uptime = &store.UptimeSettings{Checks: []store.UptimeCheck{{ID: "u1", Kind: "url", URL: "https://status.example.com/"}}}
		return nil
	})
	file, err := json.Marshal(s.buildBackup(httptest.NewRequest(http.MethodGet, "/", nil)))
	if err != nil {
		t.Fatal(err)
	}
	restore := func(body string) *store.UptimeSettings {
		t.Helper()
		// Without the servers' own domains, which this test's node does not take.
		var m map[string]any
		_ = json.Unmarshal([]byte(body), &m)
		m["servers"] = map[string]any{}
		b, _ := json.Marshal(m)
		if r := do(h, c, "POST", "/api/restore", string(b)); r.Code != 200 {
			t.Fatalf("restore: %d %s", r.Code, r.Body)
		}
		return s.st.Snapshot().Uptime
	}
	// A backup from before uptime checks leaves them alone.
	if u := restore(strings.Replace(string(file), `"uptime"`, `"unknown"`, 1)); u == nil || len(u.Checks) != 1 {
		t.Fatalf("an old backup: %+v", u)
	}
	_ = s.st.Update(func(st *store.State) error { st.Uptime = nil; return nil })
	if u := restore(string(file)); u == nil || len(u.Checks) != 1 || u.Checks[0].URL != "https://status.example.com/" {
		t.Fatalf("restored: %+v", u)
	}
}

func TestStartUptime(t *testing.T) {
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer site.Close()
	h, s := newTestServer(t)
	s.cfg.DataDir = t.TempDir()
	c := login(t, h)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.StartUptime(ctx)
	if r := do(h, c, "POST", "/api/uptime/checks", `{"url":"`+site.URL+`"}`); r.Code != 200 {
		t.Fatalf("add: %d %s", r.Code, r.Body)
	}
	wait := func(what string, ok func() bool) {
		t.Helper()
		for range 500 {
			if ok() {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal(what)
	}
	wait("never checked", func() bool {
		return strings.Contains(do(h, c, "GET", "/api/uptime", "").Body.String(), `"state":"up"`)
	})
	cancel()
	wait("not saved at the end", func() bool { _, err := os.Stat(filepath.Join(s.cfg.DataDir, "uptime.json.gz")); return err == nil })
}
