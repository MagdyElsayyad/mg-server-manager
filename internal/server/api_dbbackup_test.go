package server

import (
	"context"
	"io"
	"net/http"
	"path/filepath"
	"testing"
	"testing/fstest"

	"servergate/internal/auth"
	"servergate/internal/config"
	"servergate/internal/fleet"
	"servergate/internal/store"
)

// TestDBBackupPasswordAsksAgain: a session alone does not show the password of a server's
// database backups, and the admin's password does not travel on to the server.
func TestDBBackupPasswordAsksAgain(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	hash, _ := auth.HashPassword("test-password-123")
	_ = st.Update(func(s *store.State) error { s.Users = []store.User{{Name: "admin", PassHash: hash}}; return nil })
	fl, err := fleet.New(st, "test")
	if err != nil {
		t.Fatal(err)
	}
	calls, body := 0, ""
	api := http.NewServeMux()
	api.HandleFunc("POST /db-backups/password", func(w http.ResponseWriter, r *http.Request) {
		calls++
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		io.WriteString(w, `{"password":"repo-secret"}`)
	})
	s := New(context.Background(), Deps{Config: &config.Config{}, Store: st, Node: api, Fleet: fl,
		ACME: func(http.ResponseWriter, *http.Request) {}, Static: fstest.MapFS{"index.html": {Data: []byte("ui")}}, Version: "test"})
	h := s.Handler()
	c := login(t, h)

	for _, in := range []string{``, `{}`, `{"password":"wrong-password"}`} {
		if rec := do(h, c, http.MethodPost, "/api/s/local/db-backups/password", in); rec.Code == http.StatusOK || calls != 0 {
			t.Fatalf("%q: HTTP %d, the server was asked %d times", in, rec.Code, calls)
		}
	}
	rec := do(h, c, http.MethodPost, "/api/s/local/db-backups/password", `{"password":"test-password-123"}`)
	if rec.Code != http.StatusOK || calls != 1 {
		t.Fatalf("right password: HTTP %d %s, the server was asked %d times", rec.Code, rec.Body, calls)
	}
	if body != "" {
		t.Errorf("the server got %q: the admin's password must stay on the core", body)
	}
}
