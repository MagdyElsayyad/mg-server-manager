package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"servergate/internal/auth"
	"servergate/internal/config"
	"servergate/internal/fleet"
	"servergate/internal/store"
)

// A settings backup carries the Telegram and ntfy settings, and only encrypted.
func TestBackupCarriesChannels(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	hash, _ := auth.HashPassword("test-password-123")
	want := store.AlertSettings{TelegramToken: "123456:not-a-real-token-only-for-tests", TelegramChat: "42",
		NtfyURL: "https://ntfy.example.com/t", NtfyToken: "tk_madeupfortests"}
	_ = st.Update(func(s *store.State) error {
		s.Users, s.Alerts = []store.User{{Name: "admin", PassHash: hash}}, want
		return nil
	})
	fl, err := fleet.New(st, "test")
	if err != nil {
		t.Fatal(err)
	}
	api := http.NewServeMux()
	api.HandleFunc("GET /backup", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, `{"domains":[]}`) })
	api.HandleFunc("PUT /backup", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, `{"ok":true}`) })
	h := New(context.Background(), Deps{Config: &config.Config{}, Store: st, Node: api, Fleet: fl,
		ACME: func(http.ResponseWriter, *http.Request) {}, Static: fstest.MapFS{"index.html": {}}, Version: "test"}).Handler()
	c := login(t, h)

	const pass = "correct horse battery"
	rec := do(h, c, http.MethodPost, "/api/backup", `{"password":"test-password-123","passphrase":"`+pass+`"}`)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "not-a-real-token") || strings.Contains(rec.Body.String(), want.NtfyToken) {
		t.Fatalf("backup: %d %s", rec.Code, rec.Body)
	}
	var dl struct {
		File map[string]any `json:"file"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &dl); err != nil {
		t.Fatal(err)
	}
	_ = st.Update(func(s *store.State) error { s.Alerts = store.AlertSettings{}; return nil })
	dl.File["passphrase"] = pass
	b, _ := json.Marshal(dl.File)
	if rec := do(h, c, http.MethodPost, "/api/restore", string(b)); rec.Code != http.StatusOK {
		t.Fatalf("restore: %d %s", rec.Code, rec.Body)
	}
	if got := st.Snapshot().Alerts; got != want {
		t.Fatalf("restored %+v", got)
	}
}
