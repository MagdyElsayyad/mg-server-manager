package store

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestNormalizeOldApps: a state file from before targets had their own folders gives
// each target the app's folder, command, .env and time limit, and an ID, on open.
func TestNormalizeOldApps(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	old := `{"version":1,"apps":[{"id":"app1","name":"shop","dir":"/opt/apps/shop","command":"make up",
		"envFile":"A=app\n","timeoutMin":7,"targets":[
		{"server":"local","auto":true,"envFile":"A=local\n"},
		{"server":"web2","deployed":"abc"}]}]}`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	snap := st.Snapshot()
	a := snap.Apps[0]
	if a.LegacyDir != "" || a.LegacyCommand != "" || a.LegacyEnvFile != "" || a.LegacyTimeout != 0 {
		t.Errorf("legacy fields kept: %+v", a)
	}
	l, w := a.Targets[0], a.Targets[1]
	if l.ID == "" || w.ID == "" || l.ID == w.ID {
		t.Errorf("target ids %q %q", l.ID, w.ID)
	}
	if l.Dir != "/opt/apps/shop" || l.Command != "make up" || l.TimeoutMin != 7 || l.EnvFile != "A=local\n" || !l.Auto {
		t.Errorf("local: %+v", l)
	}
	if w.Dir != "/opt/apps/shop" || w.EnvFile != "A=app\n" || w.Deployed != "abc" {
		t.Errorf("web2: %+v", w)
	}
	// Saved migrated, and stable across opens.
	b, _ := os.ReadFile(path)
	var raw struct {
		Apps []map[string]any `json:"apps"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatal(err)
	}
	if _, ok := raw.Apps[0]["dir"]; ok || !strings.Contains(string(b), `"id": "`+l.ID+`"`) {
		t.Errorf("not saved migrated: %s", b)
	}
	st2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if s2 := st2.Snapshot(); s2.Apps[0].Targets[0].ID != l.ID {
		t.Error("target ids changed on the next open")
	}
	if snap.Normalize() {
		t.Error("a normalized state changed again")
	}
}
