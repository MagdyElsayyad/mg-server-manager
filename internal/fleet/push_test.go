package fleet

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"sync"
	"testing"

	"servergate/internal/agent"
	"servergate/internal/link"
	"servergate/internal/store"
)

// An agent that was updated starts without the settings its older version did not know:
// the core has to push the thresholds again, not only when they change on the core.
func TestUpdatedAgentGetsThresholdsAgain(t *testing.T) {
	dir := t.TempDir()
	cst, _ := store.Open(filepath.Join(dir, "core.json"))
	if err := cst.Update(func(s *store.State) error {
		s.Alerts = store.DefaultAlerts()
		s.Alerts.MemGrowth = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	core, _ := New(cst, "test")

	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	a := store.Agent{ID: "srv1", Name: "web-1", Address: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, Secret: NewSecret()}
	_ = cst.Update(func(s *store.State) error { s.Servers = append(s.Servers, a); return nil })
	tok, _ := link.ParseToken(core.Token(a))
	ast, _ := store.Open(filepath.Join(dir, "agent.json"))
	allow, _ := agent.NewAllowlist([]string{"127.0.0.1"})

	var mu sync.Mutex
	version, pushes := "1.0.0", 0
	var pushed store.AlertSettings
	api := http.NewServeMux()
	api.HandleFunc("GET /overview", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		io.WriteString(w, `{"host":{"hostname":"h"},"gate":{"version":"`+version+`"}}`)
	})
	api.HandleFunc("PUT /alerts/settings", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		pushes++
		pushed = store.AlertSettings{}
		_ = json.NewDecoder(r.Body).Decode(&pushed)
		io.WriteString(w, `{"ok":true}`)
	})
	as := &agent.Server{Token: tok, Allow: allow, Node: api, Version: "test", Hostname: func() string { return "h" }}
	if err := as.LoadCert(ast); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go as.Serve(ctx, ln)

	current := func() store.Agent {
		snap := cst.Snapshot()
		return *snap.Server(a.ID)
	}
	expect := func(when string, n int) {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		if pushes != n || !pushed.MemGrowth {
			t.Fatalf("%s: pushed %d times, want %d: %+v", when, pushes, n, pushed)
		}
	}

	core.check(ctx, a)
	expect("first check", 1)
	core.check(ctx, current())
	expect("same version", 1)

	mu.Lock()
	version = "1.1.0"
	mu.Unlock()
	core.check(ctx, current())
	expect("after the agent was updated", 2)
	core.check(ctx, current())
	expect("updated agent, checked again", 2)
}
