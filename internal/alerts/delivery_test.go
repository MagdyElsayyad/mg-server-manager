package alerts

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"servergate/internal/docker"
	"servergate/internal/metrics"
	"servergate/internal/store"
)

// gateRig runs the real collector and alert manager against a fake Docker socket with one
// container, web, and a fake webhook.
type gateRig struct {
	t  *testing.T
	st *store.Store
	m  *Manager

	mu    sync.Mutex
	ctr   string // the container list's answer; "" is an error
	lists int    // how often the list was asked for
	sent  []string
}

const (
	webUp   = `[{"Id":"abcdef0123456789","Names":["/web"],"State":"running","Status":"Up 1 minute"}]`
	webDead = `[{"Id":"abcdef0123456789","Names":["/web"],"State":"exited","Status":"Exited (137) 1 second ago"}]`
)

func newGateRig(t *testing.T, prepare func(*Manager)) *gateRig {
	t.Helper()
	r := &gateRig{t: t, ctr: webUp}
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		var b struct{ State, Message string }
		_ = json.NewDecoder(q.Body).Decode(&b)
		r.mu.Lock()
		r.sent = append(r.sent, b.State+": "+b.Message)
		r.mu.Unlock()
	}))
	t.Cleanup(hook.Close)

	dir, err := os.MkdirTemp("", "dk") // t.TempDir is too long for a socket's path
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	ln, err := net.Listen("unix", filepath.Join(dir, "d.sock"))
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /containers/json", func(w http.ResponseWriter, q *http.Request) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.lists++
		if r.ctr == "" {
			http.Error(w, "daemon down", http.StatusInternalServerError)
			return
		}
		fmt.Fprint(w, r.ctr)
	})
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })

	if r.st, err = store.Open(filepath.Join(dir, "state.json")); err != nil {
		t.Fatal(err)
	}
	r.settings(func(a *store.AlertSettings) {
		*a = store.DefaultAlerts() // a cooldown of 60 minutes
		a.CPUPct, a.MemPct, a.DiskPct = 0, 0, 0
		a.WebhookURL = hook.URL
	})
	col := metrics.NewCollector(metrics.NewHostReader(dir, dir), docker.New(filepath.Join(dir, "d.sock")),
		10*time.Millisecond, filepath.Join(dir, "m.gz"))
	r.m = New(r.st, col)
	if prepare != nil {
		prepare(r.m)
	}
	col.OnSample = r.m.Evaluate
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); col.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	r.rounds()
	return r
}

func (r *gateRig) settings(fn func(*store.AlertSettings)) {
	r.t.Helper()
	if err := r.st.Update(func(s *store.State) error { fn(&s.Alerts); return nil }); err != nil {
		r.t.Fatal(err)
	}
}

// rounds waits until what Docker says now was looked at at least twice.
func (r *gateRig) rounds() {
	r.t.Helper()
	r.mu.Lock()
	from := r.lists
	r.mu.Unlock()
	r.until("samples", func() bool { return r.lists >= from+4 })
}

func (r *gateRig) set(ctr string) {
	r.t.Helper()
	r.mu.Lock()
	r.ctr = ctr
	r.mu.Unlock()
	r.rounds()
}

func (r *gateRig) until(what string, ok func() bool) {
	r.t.Helper()
	for range 1000 {
		r.mu.Lock()
		done := ok()
		r.mu.Unlock()
		if done {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.t.Fatalf("no %s; sent so far: %q", what, r.sent)
}

// wantSent waits for these notifications and fails on any other.
func (r *gateRig) wantSent(states ...string) {
	r.t.Helper()
	r.until(fmt.Sprintf("notifications %q", states), func() bool { return len(r.sent) >= len(states) })
	r.mu.Lock()
	defer r.mu.Unlock()
	var got []string
	for _, s := range r.sent {
		state, _, _ := strings.Cut(s, ":")
		got = append(got, state)
	}
	if !slices.Equal(got, states) {
		r.t.Fatalf("sent %q, want %q", r.sent, states)
	}
}

func (r *gateRig) wantHistory(states ...string) {
	r.t.Helper()
	var got []string
	for _, e := range r.m.Events() {
		got = append([]string{e.State}, got...)
	}
	if !slices.Equal(got, states) {
		r.t.Fatalf("history %q, want %q", got, states)
	}
}

func TestSecondOutageIsAnnouncedAfterCooldown(t *testing.T) {
	r := newGateRig(t, nil)
	r.set(webDead)
	r.wantSent("firing")
	r.set(webUp)
	r.wantSent("firing", "resolved")
	r.set(webDead) // inside the cooldown: quiet for now
	r.wantSent("firing", "resolved")
	r.settings(func(a *store.AlertSettings) { a.CooldownMin = 0 }) // the cooldown is over
	r.wantSent("firing", "resolved", "firing")
	r.rounds()
	r.wantSent("firing", "resolved", "firing")
	r.wantHistory("firing", "resolved", "firing")
}

func TestOutageNobodyHeardOfIsNotResolved(t *testing.T) {
	r := newGateRig(t, nil)
	r.set(webDead)
	r.set(webUp)
	r.wantSent("firing", "resolved")
	r.set(webDead)
	r.set(webUp) // came and went inside the cooldown
	r.wantHistory("firing", "resolved", "firing", "resolved")
	r.wantSent("firing", "resolved")
}

func TestDockerErrorKeepsContainerAlerts(t *testing.T) {
	r := newGateRig(t, nil)
	r.set(webDead)
	r.wantSent("firing")
	r.set("")
	if f := r.m.Firing(); len(f) != 1 || f[0].Key != "ctr.web" {
		t.Fatalf("firing while Docker cannot be asked: %v", f)
	}
	r.wantSent("firing")
	r.set(webUp)
	r.wantSent("firing", "resolved")
}

func TestSlowStopFromThePanelDoesNotPage(t *testing.T) {
	r := newGateRig(t, nil)
	r.m.ExpectStop("web")
	r.rounds() // docker stop waits for the app: samples still see it running
	r.set(webDead)
	r.wantHistory()
	r.set(webUp) // started again: from now on a stop is a crash
	r.set(webDead)
	r.wantSent("firing")
}
