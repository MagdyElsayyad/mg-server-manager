package server

import (
	"encoding/json"
	"net/http"
	"net/netip"
	"strings"
	"testing"

	"servergate/internal/store"
)

// TestTargetCheckUp: the check is off unless asked for, is saved and shown with the
// target, and a wait that cannot work is refused with a reason.
func TestTargetCheckUp(t *testing.T) {
	h, s := newTestServer(t)
	c := login(t, h)
	if err := s.st.Update(func(st *store.State) error {
		st.Apps = append(st.Apps, store.App{ID: "app1abcd", Name: "shop", Repo: "https://github.com/o/r.git", Branch: "main", Auth: "none"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	const url = "/api/apps/app1abcd/targets"
	send := func(method, url, more string) (int, string, []store.AppTarget) {
		t.Helper()
		rec := do(h, c, method, url, `{"server":"local","dir":"/opt/apps/shop","timeoutMin":5`+more+`}`)
		var v struct {
			Error   string            `json:"error"`
			Targets []store.AppTarget `json:"targets"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
			t.Fatalf("%s: %v", rec.Body, err)
		}
		return rec.Code, v.Error, v.Targets
	}
	code, msg, list := send("POST", url, "")
	if code != http.StatusCreated || len(list) != 1 || list[0].CheckUp != 0 {
		t.Fatalf("add: %d %s %+v", code, msg, list)
	}
	one := url + "/" + list[0].ID
	if code, msg, list = send("PUT", one, `,"checkUp":120`); code != http.StatusOK || list[0].CheckUp != 120 {
		t.Fatalf("turn on: %d %s %+v", code, msg, list)
	}
	for more, want := range map[string]string{`,"checkUp":5`: "10 to 600 seconds", `,"checkUp":-1`: "10 to 600 seconds", `,"checkUp":300`: "time limit", `,"checkUp":261`: "at most 260 seconds"} {
		if code, msg, _ = send("PUT", one, more); code != http.StatusBadRequest || !strings.Contains(msg, want) {
			t.Errorf("%s: %d %q", more, code, msg)
		}
	}
	snap := s.st.Snapshot()
	if got := snap.App("app1abcd").Targets[0].CheckUp; got != 120 {
		t.Errorf("a refused change was saved: %d", got)
	}
	if _, _, list = send("PUT", one, `,"checkUp":0`); list[0].CheckUp != 0 {
		t.Errorf("turn off: %+v", list)
	}
}

// A backup is held to the same rule as the form: a wait that cannot work is refused
// before anything is restored.
func TestRestoreCheckUp(t *testing.T) {
	_, s := newTestServer(t)
	for checkUp, ok := range map[int]bool{0: true, 60: true, 260: true, 261: false, 5: false} {
		in := &backupFile{Kind: backupKind, Format: backupFormat, Core: backupCore{Apps: []store.App{{ID: "app1abcd", Name: "shop",
			Targets: []store.AppTarget{{ID: "t1", Server: "local", Dir: "/opt/apps/shop", TimeoutMin: 5, CheckUp: checkUp}}}}}}
		err := s.checkBackup(in, netip.MustParseAddr("127.0.0.1"))
		if (err == nil) != ok || (err != nil && !strings.Contains(err.Error(), "app shop, folder /opt/apps/shop")) {
			t.Errorf("checkUp %d: %v", checkUp, err)
		}
	}
}
