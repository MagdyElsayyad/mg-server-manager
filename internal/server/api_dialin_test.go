package server

import (
	"encoding/json"
	"net/http"
	"net/netip"
	"strings"
	"testing"

	"servergate/internal/fleet"
	"servergate/internal/store"
)

func TestDialInServers(t *testing.T) {
	h, s := newTestServer(t)
	c := login(t, h)
	add := func(name string) store.Agent {
		t.Helper()
		r := do(h, c, "POST", "/api/servers", `{"name":"`+name+`","dialIn":true}`)
		if r.Code != http.StatusCreated || !strings.Contains(r.Body.String(), "-connect ") || strings.Contains(r.Body.String(), "-allow") {
			t.Fatalf("add %s: %d %s", name, r.Code, r.Body)
		}
		snap := s.st.Snapshot()
		return snap.Servers[len(snap.Servers)-1]
	}

	// Off on this core: refused, with what to do about it.
	if r := do(h, c, "POST", "/api/servers", `{"name":"home","dialIn":true}`); r.Code != http.StatusBadRequest || !strings.Contains(r.Body.String(), "GATE_LINK_LISTEN") {
		t.Fatalf("link port off: %d %s", r.Code, r.Body)
	}
	s.cfg.LinkListen = ":7555"
	a, b := add("home"), add("office") // no address, twice: not a duplicate
	if !a.DialIn || a.Address != fleet.LinkAddress(a.ID) || a.Address == b.Address {
		t.Fatalf("stored %+v and %+v", a, b)
	}
	var tok struct {
		Command, Connect string
		DialIn           bool
	}
	_ = json.Unmarshal(do(h, c, "GET", "/api/servers/"+a.ID+"/token", "").Body.Bytes(), &tok)
	if !tok.DialIn || !strings.HasSuffix(tok.Connect, ":7555") || !strings.Contains(tok.Command, "-connect '"+tok.Connect+"'") {
		t.Fatalf("token: %+v", tok)
	}
	// The stand-in address is not shown.
	if r := do(h, c, "GET", "/api/servers", ""); !strings.Contains(r.Body.String(), `"dialIn":true`) || strings.Contains(r.Body.String(), ".invalid") {
		t.Fatalf("list: %s", r.Body)
	}

	// A backup with such servers passes the check a restore starts with.
	snap := s.st.Snapshot()
	in := backupFile{Kind: backupKind, Format: backupFormat, Core: backupCore{Servers: snap.Servers}}
	if err := s.checkBackup(&in, netip.MustParseAddr("127.0.0.1")); err != nil || !in.Core.Servers[0].DialIn {
		t.Fatalf("restore: %v", err)
	}

	// Renaming works while the port is off; switching another server over does not.
	s.cfg.LinkListen = ""
	if r := do(h, c, "PUT", "/api/servers/"+a.ID, `{"name":"home-2","dialIn":true}`); r.Code != http.StatusOK {
		t.Fatalf("rename: %d %s", r.Code, r.Body)
	}
	if r := do(h, c, "PUT", "/api/servers/"+b.ID, `{"name":"office","address":"203.0.113.9","port":7443}`); r.Code != http.StatusOK {
		t.Fatalf("to the usual way: %d %s", r.Code, r.Body)
	}
	snap = s.st.Snapshot()
	if x := snap.Server(b.ID); x.DialIn || x.Address != "203.0.113.9" || x.Secret != b.Secret {
		t.Fatalf("stored %+v", x)
	}
	// The steps shown after a switch are made from these.
	for id, want := range map[string]string{a.ID: `"connect":"`, b.ID: `"port":7443`} {
		if r := do(h, c, "GET", "/api/servers/"+id+"/token", ""); !strings.Contains(r.Body.String(), want) || !strings.Contains(r.Body.String(), `"image":"`+AgentImage+`"`) {
			t.Fatalf("token of %s: %s", id, r.Body)
		}
	}
	if r := do(h, c, "PUT", "/api/servers/"+b.ID, `{"name":"office","dialIn":true}`); r.Code != http.StatusBadRequest {
		t.Fatalf("switched while the port is off: %d %s", r.Code, r.Body)
	}
}
