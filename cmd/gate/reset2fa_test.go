package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"servergate/internal/auth"
	"servergate/internal/store"
)

func openWith2FA(t *testing.T) (*store.Store, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := syncAdmin(st, "admin", "first-password-1"); err != nil {
		t.Fatal(err)
	}
	if err := st.Update(func(s *store.State) error {
		s.Users[0].Created = time.Unix(1000, 0)
		s.Users[0].TOTP = &store.TOTP{Secret: "SECRET", LastStep: 9, Recovery: []string{"h1", "h2"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return st, dir
}

// A new password in .env keeps two-factor sign-in; another user name does not.
func TestSyncAdminTwoFactor(t *testing.T) {
	st, _ := openWith2FA(t)
	if err := syncAdmin(st, "admin", "second-password-2"); err != nil {
		t.Fatal(err)
	}
	u := st.Snapshot().Users[0]
	if !auth.CheckPassword(u.PassHash, "second-password-2") || !u.Created.Equal(time.Unix(1000, 0)) {
		t.Fatalf("password change: %+v", u)
	}
	if u.TOTP == nil || u.TOTP.Secret != "SECRET" || u.TOTP.LastStep != 9 || len(u.TOTP.Recovery) != 2 {
		t.Fatalf("two-factor lost with the password change: %+v", u.TOTP)
	}
	if err := syncAdmin(st, "root", "second-password-2"); err != nil {
		t.Fatal(err)
	}
	if us := st.Snapshot().Users; len(us) != 1 || us[0].Name != "root" || us[0].TOTP != nil {
		t.Fatalf("another user name: %+v", us)
	}
}

// The command only leaves a request: state.json belongs to the running gate.
func TestReset2FACommand(t *testing.T) {
	st, dir := openWith2FA(t)
	t.Setenv("GATE_DATA_DIR", dir)
	before, _ := os.ReadFile(filepath.Join(dir, "state.json"))
	if code := subcommand("reset-2fa", nil); code != 0 {
		t.Fatalf("exit code %d", code)
	}
	if after, _ := os.ReadFile(filepath.Join(dir, "state.json")); string(after) != string(before) {
		t.Fatal("the command changed state.json")
	}
	// At start-up, with nothing changed in .env.
	if err := syncAdmin(st, "admin", "first-password-1"); err != nil {
		t.Fatal(err)
	}
	if st.Snapshot().Users[0].TOTP != nil {
		t.Fatal("still on after the reset")
	}
	if e, _ := os.ReadDir(dir); len(e) != 1 {
		t.Fatalf("files left: %v", e)
	}

	t.Setenv("GATE_DATA_DIR", filepath.Join(dir, "missing"))
	if code := subcommand("reset-2fa", nil); code == 0 {
		t.Fatal("no data folder, but the command says it worked")
	}
}
