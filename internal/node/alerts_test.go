package node

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"servergate/internal/alerts"
	"servergate/internal/docker"
	"servergate/internal/store"
)

// The page shows how long events are kept from this answer.
func TestAlertsSayHowManyEventsAreKept(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	al := alerts.New(st, nil)
	al.Relayed(nil, []alerts.Event{{Key: "s1/server.down", State: "firing", Message: "web-1 has not answered", Server: "web-1"}})
	w := httptest.NewRecorder()
	(&Node{st: st, al: al}).getAlerts(w, httptest.NewRequest(http.MethodGet, "/alerts", nil))
	var out struct {
		Events     []struct{ Server string } `json:"events"`
		EventsKept int                       `json:"eventsKept"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.EventsKept != alerts.MaxEvents || len(out.Events) != 1 || out.Events[0].Server != "web-1" {
		t.Fatalf("answer: %s", w.Body)
	}
}

// A crash after a restart from the panel must page, one after a stop must not: only the
// restart ends the mark that keeps the alert back, also when Docker failed.
func TestContainerActionsMarkTheStop(t *testing.T) {
	dir, err := os.MkdirTemp("", "dk") // t.TempDir is too long for a socket's path
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	ln, err := net.Listen("unix", filepath.Join(dir, "d.sock"))
	if err != nil {
		t.Skipf("no unix sockets here: %v", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /containers/{name}/json", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"Id": r.PathValue("name"), "Name": "/" + r.PathValue("name")})
	})
	mux.HandleFunc("POST /containers/{name}/{action}", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.PathValue("name"), "broken") {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"message":"no"}`)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })

	st, err := store.Open(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	al := alerts.New(st, nil)
	al.Start(ctx, filepath.Join(dir, "alerts.json"))
	n := &Node{st: st, al: al, dc: docker.New(filepath.Join(dir, "d.sock"))}
	for _, c := range []struct {
		name, action string
		ok           bool
		ends         bool // the mark does
	}{
		{"web", "stop", true, false},
		{"api", "restart", true, true},
		{"broken-api", "restart", false, true},
		{"web", "start", true, true}, // after the stop above
	} {
		r := httptest.NewRequest(http.MethodPost, "/", nil)
		r.SetPathValue("id", c.name)
		r.SetPathValue("action", c.action)
		w := httptest.NewRecorder()
		n.postContainerAction(w, r)
		if (w.Code == http.StatusOK) != c.ok {
			t.Fatalf("%s %s: HTTP %d %s", c.action, c.name, w.Code, w.Body)
		}
		b, err := os.ReadFile(filepath.Join(dir, "alerts.json"))
		if err != nil {
			t.Fatal(err)
		}
		var saved struct {
			Stops map[string]struct{ At, End time.Time } `json:"stops"`
		}
		if err := json.Unmarshal(b, &saved); err != nil {
			t.Fatal(err)
		}
		if m := saved.Stops[c.name]; m.At.IsZero() || m.End.IsZero() == c.ends {
			t.Errorf("%s %s: mark %+v, want an end: %v", c.action, c.name, m, c.ends)
		}
	}
}
