package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTOTPReset(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	// A state file from before two-factor sign-in.
	old := `{"version":1,"users":[{"name":"admin","passHash":"h","created":"2026-01-02T03:04:05Z"}]}`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if u := st.Snapshot().Users[0]; u.TOTP != nil || u.PassHash != "h" {
		t.Fatalf("old state: %+v", u)
	}
	if done, err := st.HonourTOTPReset(); done || err != nil {
		t.Fatalf("without a marker: %v %v", done, err)
	}
	if err := st.Update(func(s *State) error { s.Alerts.CPUPct = 1; return nil }); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); strings.Contains(string(b), "totp") {
		t.Fatal("two-factor written while it is off")
	}

	if err := st.Update(func(s *State) error {
		s.Users[0].TOTP = &TOTP{Secret: "S", LastStep: 7, Recovery: []string{"a"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := RequestTOTPReset(dir); err != nil {
		t.Fatal(err)
	}
	if done, err := st.HonourTOTPReset(); !done || err != nil {
		t.Fatalf("with a marker: %v %v", done, err)
	}
	if u := st.Snapshot().Users[0]; u.TOTP != nil || u.PassHash != "h" {
		t.Fatalf("after the reset: %+v", u)
	}
	if done, err := st.HonourTOTPReset(); done || err != nil {
		t.Fatalf("the marker is used once: %v %v", done, err)
	}
	again, err := Open(path)
	if err != nil || again.Snapshot().Users[0].TOTP != nil {
		t.Fatalf("reset not saved: %v", err)
	}
}
