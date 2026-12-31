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

// A gate that went back to a version without two-factor rewrites state.json without the
// fields it does not know. Two-factor lives in its own file, so it is on again after the
// next update, and state.json never holds the secret.
func TestTwoFactorSurvivesOlderVersion(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	on := &TOTP{Secret: "SECRETSECRET", LastStep: 9, Recovery: []string{"h1"}}
	if err := st.Update(func(s *State) error {
		s.Users = []User{{Name: "admin", PassHash: "h", TOTP: on}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); strings.Contains(string(b), "SECRETSECRET") || strings.Contains(string(b), "totp") {
		t.Fatalf("state.json holds two-factor: %s", b)
	}
	fi, err := os.Stat(filepath.Join(dir, twoFactorFile))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("%s: %v %v", twoFactorFile, fi, err)
	}

	// What the older version saves: the same users, nothing about two-factor.
	old := `{"version":1,"users":[{"name":"admin","passHash":"h2","created":"2026-01-02T03:04:05Z"}]}`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	again, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	u := again.Snapshot().Users[0]
	if u.PassHash != "h2" || u.TOTP == nil || u.TOTP.Secret != "SECRETSECRET" || u.TOTP.LastStep != 9 {
		t.Fatalf("after the older version: %+v %+v", u, u.TOTP)
	}

	// Turned off: the file goes, and stays gone at the next start.
	if err := again.Update(func(s *State) error { s.Users[0].TOTP = nil; return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, twoFactorFile)); !os.IsNotExist(err) {
		t.Fatalf("%s left after turning off: %v", twoFactorFile, err)
	}
	if third, err := Open(path); err != nil || third.Snapshot().Users[0].TOTP != nil {
		t.Fatalf("off after a restart: %v", err)
	}
}

// When state.json cannot be written, Update keeps the old state, and twofactor.json must
// not keep the new one either: it would win at the next start.
func TestTwoFactorFileRolledBack(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Update(func(s *State) error { s.Users = []User{{Name: "admin", PassHash: "h"}}; return nil }); err != nil {
		t.Fatal(err)
	}
	// A folder in its place makes the rename over state.json fail.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(path, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	err = st.Update(func(s *State) error { s.Users[0].TOTP = &TOTP{Secret: "S"}; return nil })
	if err == nil {
		t.Fatal("saving over a folder worked")
	}
	if _, err := os.Stat(filepath.Join(dir, twoFactorFile)); !os.IsNotExist(err) {
		t.Fatalf("%s kept after a failed save: %v", twoFactorFile, err)
	}
	if st.Snapshot().Users[0].TOTP != nil {
		t.Fatal("state changed by a failed save")
	}
}

// A damaged twofactor.json stops the start rather than turning two-factor off.
func TestTwoFactorFileDamaged(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	if err := os.WriteFile(path, []byte(`{"version":1,"users":[{"name":"admin"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, twoFactorFile), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path); err == nil {
		t.Fatal("opened with a damaged two-factor file")
	}
}
