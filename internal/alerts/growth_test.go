package alerts

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"servergate/internal/docker"
	"servergate/internal/metrics"
	"servergate/internal/store"
)

const mib = 1 << 20

// TestMemGrowthAlert runs the collector on a week of kept low points and a fake Docker.
func TestMemGrowthAlert(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "meminfo"), []byte("MemTotal: 8000000 kB\nMemAvailable: 4000000 kB\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	low := make([]uint64, 100) // 10 MB more every hour, 1290 MB now
	for i := range low {
		low[i] = uint64(300+10*i) * mib
	}
	file := filepath.Join(dir, "m.gz")
	f, err := os.Create(file)
	if err != nil {
		t.Fatal(err)
	}
	zw := gzip.NewWriter(f)
	_ = json.NewEncoder(zw).Encode(map[string]any{"ctrs": map[string]any{"web": map[string]any{"lastSeen": time.Now().Unix(),
		"low": map[string]any{"id": "web1", "cpu": 1000, "end": time.Now().Unix()/3600 - 1, "v": low}}}})
	zw.Close()
	f.Close()

	sockDir, err := os.MkdirTemp("", "mg") // t.TempDir is too long for a socket
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(sockDir)
	ln, err := net.Listen("unix", filepath.Join(sockDir, "d.sock"))
	if err != nil {
		t.Fatal(err)
	}
	var cpu atomic.Int64
	cpu.Store(2000)
	var noList atomic.Bool
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/stats") {
			fmt.Fprintf(w, `{"cpu_stats":{"cpu_usage":{"total_usage":%d}},"memory_stats":{"usage":%d,"limit":%d}}`, cpu.Load(), 1300*mib, 2048*mib)
			return
		}
		if noList.Load() {
			http.Error(w, "busy", http.StatusInternalServerError)
			return
		}
		fmt.Fprint(w, `[{"Id":"web1","Names":["/web"],"State":"running","Status":"Up 4 days"}]`)
	}))
	srv.Listener = ln
	srv.Start()
	defer srv.Close()

	st, _ := store.Open(filepath.Join(dir, "state.json"))
	col := metrics.NewCollector(metrics.NewHostReader(dir, dir), docker.New(filepath.Join(sockDir, "d.sock")), 10*time.Millisecond, file)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); col.Run(ctx) }()
	defer func() { cancel(); <-done }()
	until := func(what string, ok func() bool) {
		t.Helper()
		for range 2500 {
			if ok() {
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s", what)
	}
	until("the first samples", func() bool { return len(col.MemGrowth()) == 1 && col.Latest().MemTotal > 0 })

	m := New(st, col)
	set := func(on bool) {
		t.Helper()
		if err := st.Update(func(s *store.State) error { s.Alerts = store.AlertSettings{MemGrowth: on}; return nil }); err != nil {
			t.Fatal(err)
		}
	}
	if store.DefaultAlerts().MemGrowth {
		t.Error("on by default")
	}
	set(false)
	if m.Evaluate(); len(m.Firing()) != 0 {
		t.Fatalf("firing while off: %+v", m.Firing())
	}
	set(true)
	m.Evaluate()
	got := m.Firing()
	if len(got) != 1 || got[0].Key != "memgrow.web" {
		t.Fatalf("firing %+v", got)
	}
	for _, s := range []string{"container web keeps growing", "about 10 MB an hour", "limit of 2.0 GB around 20"} {
		if !strings.Contains(got[0].Message, s) {
			t.Errorf("%q does not say %q", got[0].Message, s)
		}
	}

	// Docker is slow or down for a moment, as on a server short of memory: nothing ended.
	for _, down := range []bool{true, false, true, false} {
		noList.Store(down)
		until("the list", func() bool { m.Evaluate(); _, _, err := col.Containers(); return (err != nil) == down })
		until("the samples", func() bool { m.Evaluate(); _, s, _ := col.Containers(); return (len(s) == 0) == down })
	}
	if ev := m.Events(); len(ev) != 1 {
		t.Fatalf("after Docker did not answer: %+v", ev)
	}

	cpu.Store(5) // CPU time starts over: the container was restarted
	until("the restart", func() bool { return len(col.MemGrowth()) == 0 })
	m.Evaluate()
	if ev := m.Events(); len(m.Firing()) != 0 || len(ev) != 2 || ev[0].State != "resolved" {
		t.Errorf("after a restart: firing %+v, events %+v", m.Firing(), ev)
	}
}

func TestGrowthMessage(t *testing.T) {
	in := func(h float64) *float64 { return &h }
	now := time.Date(2026, 3, 1, 12, 20, 0, 0, time.FixedZone("", 2*3600))
	for _, c := range []struct {
		g    metrics.MemGrowth
		want string
	}{
		{metrics.MemGrowth{From: 512 * mib, To: 1536 * mib, Hours: 28, PerHour: 36.6 * mib},
			"Memory of container web keeps growing: from 512 MB to 1.5 GB in 28 hours, about 37 MB an hour"},
		{metrics.MemGrowth{From: 100 * mib, To: 300 * mib, Hours: 28, PerHour: 7 * mib, Limit: 512 * mib, LimitIn: in(30.2)},
			"Memory of container web keeps growing: from 100 MB to 300 MB in 28 hours, about 7 MB an hour. At this rate it reaches its limit of 512 MB around 2026-03-02 17:00 UTC"},
		{metrics.MemGrowth{From: 100 * mib, To: 300 * mib, Hours: 28, PerHour: 7 * mib, Limit: 301 * mib, LimitIn: in(0)},
			"Memory of container web keeps growing: from 100 MB to 300 MB in 28 hours, about 7 MB an hour. At this rate it reaches its limit of 301 MB around 2026-03-01 11:00 UTC"},
	} {
		cond := map[string]string{}
		growthProblems(map[string]metrics.MemGrowth{"web": c.g}, now, cond)
		if cond["memgrow.web"] != c.want {
			t.Errorf("got  %q\nwant %q", cond["memgrow.web"], c.want)
		}
	}
}

// Agents get the check from the core; an old one ignores it.
func TestThresholdsPassMemGrowth(t *testing.T) {
	for _, on := range []bool{true, false} {
		b, _ := json.Marshal(Thresholds(store.AlertSettings{MemGrowth: on}))
		if strings.Contains(string(b), `"memGrowth":true`) != on {
			t.Errorf("on=%v: agents get %s", on, b)
		}
	}
}
