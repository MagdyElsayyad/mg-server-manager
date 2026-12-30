package node

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"servergate/internal/alerts"
	"servergate/internal/dbbackup"
	"servergate/internal/docker"
	"servergate/internal/store"
)

// TestDBBackupAPI: what the panel gets never holds a secret, except the password when it
// is made or asked for.
func TestDBBackupAPI(t *testing.T) {
	dir, err := os.MkdirTemp("", "dk")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Skipf("no unix sockets here: %v", err)
	}
	fake := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `[{"Id":"0123456789abcdef","Names":["/shop-db"],"Image":"postgres:16","State":"running"}]`)
	}))
	fake.Listener = ln
	fake.Start()
	t.Cleanup(fake.Close)
	st, err := store.Open(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	s := &Node{st: st, dc: docker.New(sock), bg: context.Background()}
	s.dbs = dbbackup.New(dbbackup.Deps{Docker: s.dc, Store: st, DataDir: dir})
	h := s.Handler()
	call := func(method, path, body string, want int) string {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
		if w.Code != want {
			t.Fatalf("%s %s: HTTP %d %s", method, path, w.Code, w.Body)
		}
		return w.Body.String()
	}

	call("PUT", "/db-backups/databases/shop-db", `{"on":true}`, 400) // no destination yet
	call("POST", "/db-backups/password", ``, 409)
	call("PUT", "/db-backups/settings", `{"kind":"folder","dir":"/etc","at":"03:00","keepDaily":7}`, 400)
	const in = `{"kind":"s3","endpoint":"https://s3.example.com","bucket":"demo-bucket","keyId":"KEYID","secret":"S3SECRET","at":"03:00","keepDaily":7,"keepWeekly":4}`
	first := call("PUT", "/db-backups/settings", in, 200)
	password := st.Snapshot().DBBackup.Password
	if password == "" || !strings.Contains(first, password) {
		t.Fatalf("the new password was not shown: %s", first)
	}
	if again := call("PUT", "/db-backups/settings", in, 200); strings.Contains(again, password) {
		t.Error("the password was shown again after a later save")
	}
	call("PUT", "/db-backups/databases/shop-db", `{"on":true,"at":"04:15"}`, 200)
	call("PUT", "/db-backups/databases/a%20b", `{"on":true}`, 400)
	// The page offers only what it found; the API takes nothing else either.
	call("PUT", "/db-backups/databases/shop-app", `{"on":true}`, 409)
	call("POST", "/db-backups/databases/shop-app/backup", ``, 409)
	if got := call("GET", "/db-backups/databases/shop-app", "", 200); strings.Contains(got, "failed") {
		t.Errorf("a run was recorded for a container that is no database: %s", got)
	}
	_ = st.Update(func(s *store.State) error {
		s.DBBackup.Passwords = map[string]string{"/var/backups/earlier": "EARLIERPW"}
		return nil
	})
	for _, path := range []string{"/db-backups", "/db-backups/databases/shop-db"} {
		if got := call("GET", path, "", 200); strings.Contains(got, password) || strings.Contains(got, "S3SECRET") || strings.Contains(got, "EARLIERPW") {
			t.Errorf("%s holds a secret: %s", path, got)
		}
	}
	if got := call("GET", "/db-backups", "", 200); !strings.Contains(got, `"at":"04:15"`) || !strings.Contains(got, `"hasSecret":true`) {
		t.Errorf("overview: %s", got)
	}
	if got := call("POST", "/db-backups/password", "", 200); !strings.Contains(got, password) {
		t.Error("the password was not shown when asked for")
	}
	call("POST", "/db-backups/databases/shop-db/erase", "", 404)
	call("GET", "/db-backups/job/logs", "", 404)
}

// TestFailedNotificationHidesTheWebhook: the URL is the webhook's secret and must not get
// into the log.
func TestFailedNotificationHidesTheWebhook(t *testing.T) {
	a := store.AlertSettings{WebhookURL: "http://127.0.0.1:1/services/SECRETTOKEN", SMTPHost: "127.0.0.1", SMTPPort: 1, SMTPTo: "demo@example.com"}
	err := alerts.NotifyAs(context.Background(), a, "demo", alerts.Event{T: time.Now(), Message: "x"})
	if err == nil || !strings.Contains(err.Error(), "SECRETTOKEN") {
		t.Fatalf("nothing to hide: %v", err)
	}
	if got := withoutURLs(err); strings.Contains(got, "SECRETTOKEN") || !strings.Contains(got, "webhook: dial tcp") || !strings.Contains(got, "email: ") {
		t.Errorf("logged: %s", got)
	}
}

// TestDBBackupSettingsDoNotBlock: saving the settings while the history is saved must not
// leave the two waiting for each other. The history looks at the settings only when it
// holds many databases.
func TestDBBackupSettingsDoNotBlock(t *testing.T) {
	dir := t.TempDir()
	recs := map[string]dbbackup.Record{}
	for i := range 300 {
		recs[fmt.Sprintf("db-%d", i)] = dbbackup.Record{Alert: "failed"}
	}
	b, err := json.Marshal(recs)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "dbbackups.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	// Switched on, so that none is dropped and every save looks at the settings.
	_ = st.Update(func(s *store.State) error {
		s.DBBackup = &store.DBBackup{Kind: "folder", Dir: "/var/backups/databases", At: "03:00", KeepDaily: 7, Password: "x", DBs: map[string]store.DBBackupDB{}}
		for name := range recs {
			s.DBBackup.DBs[name] = store.DBBackupDB{}
		}
		return nil
	})
	s := &Node{st: st, bg: context.Background()}
	s.dbs = dbbackup.New(dbbackup.Deps{Store: st, DataDir: dir})
	h := s.Handler()
	done := make(chan struct{}, 2)
	go func() {
		for name := range recs {
			s.dbs.Forget(name)
		}
		done <- struct{}{}
	}()
	go func() {
		for range 100 {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest("PUT", "/db-backups/settings", strings.NewReader(`{"kind":"folder","dir":"/var/backups/databases","at":"03:00","keepDaily":7}`)))
			if w.Code != http.StatusOK {
				t.Errorf("HTTP %d %s", w.Code, w.Body)
				break
			}
		}
		done <- struct{}{}
	}()
	for range 2 {
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Fatal("saving the settings and saving the history wait for each other")
		}
	}
}
