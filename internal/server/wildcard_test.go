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
	"servergate/internal/node"
	"servergate/internal/store"
)

// TestBackupCallerIsTheCore: a server puts its DNS token in the backup only for the core,
// so the core must say who it is and a signed-in user must not be able to.
func TestBackupCallerIsTheCore(t *testing.T) {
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
	var caller string
	api := http.NewServeMux()
	api.HandleFunc("GET /overview", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, `{}`) })
	api.HandleFunc("GET /backup", func(w http.ResponseWriter, r *http.Request) {
		caller = r.Header.Get(node.UserHeader)
		io.WriteString(w, `{"domains":[]}`)
	})
	s := New(context.Background(), Deps{Config: &config.Config{}, Store: st, Node: api, Fleet: fl,
		ACME: func(http.ResponseWriter, *http.Request) {}, Static: fstest.MapFS{"index.html": {Data: []byte("ui")}}, Version: "test"})

	if err := (nodeCaller{s}).Call(context.Background(), fleet.LocalID, http.MethodGet, "/backup", nil, nil); err != nil || caller != node.CoreUser {
		t.Errorf("the core calls as %q: %v", caller, err)
	}
	h := s.Handler()
	c := login(t, h)
	if rec := do(h, c, http.MethodGet, "/api/s/local/backup", ""); rec.Code != http.StatusOK || caller != "admin" {
		t.Errorf("a browser calls as %q (HTTP %d)", caller, rec.Code)
	}
}
