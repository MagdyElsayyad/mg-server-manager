package uptime

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"servergate/internal/alerts"
	"servergate/internal/store"
)

// outage is what TestServerWithManySitesDies measures, from the moment the server dies.
type outage struct {
	first, last time.Duration // until the first and the last site was told about
	gap         time.Duration // the longest time between two tries of a healthy site
	most        int           // tries at the same time
	looks       int           // at the clock per try: many would mean that it spins
	back        time.Duration // until every site is up again, once the server is
	lowest      float64       // uptime of the healthy sites
}

// die runs the real scheduler in fake time: a server with many sites stops answering
// next to healthy sites elsewhere. Opening a dead site takes until its time limit. how
// is "gone" (nothing accepts a connection), "hangs" (it does, but no answer comes) or
// "typed" (gone, and typed by hand, so the core only knows their IP).
func die(t *testing.T, how string, dead, healthy int) (out outage) {
	synctest.Test(t, func(t *testing.T) {
		st, err := store.Open(filepath.Join(t.TempDir(), "state.json"))
		if err != nil {
			t.Fatal(err)
		}
		r := &rig{t: t, names: map[string][]Name{}, offline: map[string]bool{}}
		_ = st.Update(func(s *store.State) error {
			s.Servers = []store.Agent{{ID: "web1", Name: "web-1"}, {ID: "web2", Name: "web-2"}}
			s.Uptime = &store.UptimeSettings{}
			for i := range dead + healthy {
				server, name := "web1", fmt.Sprintf("dead%03d.example.com", i)
				if i >= dead {
					server, name = "web2", fmt.Sprintf("fine%03d.example.com", i)
				}
				r.names[server] = append(r.names[server], domain(name))
				s.Uptime.Checks = append(s.Uptime.Checks, store.UptimeCheck{ID: name, Kind: KindDomain, Server: server, URL: "https://" + name + "/"})
				if how == "typed" {
					s.Uptime.Checks[i].Kind, s.Uptime.Checks[i].Server = KindURL, ""
				}
			}
			return nil
		})
		var (
			mu       sync.Mutex
			diedAt   time.Time
			busy     int
			lastTry  = map[string]time.Time{}
			told     []time.Duration
			backAt   time.Time
			tries    int
			looks    atomic.Int64
			sleeping = func(d time.Duration) { mu.Unlock(); time.Sleep(d); mu.Lock() }
		)
		m := New(st, r, "", func(_ context.Context, _ string, _ store.AlertSettings, e alerts.Event) error {
			mu.Lock()
			defer mu.Unlock()
			if e.State == "firing" {
				told = append(told, time.Since(diedAt))
			} else {
				out.back = time.Since(backAt)
			}
			return nil
		})
		m.now = func() time.Time { looks.Add(1); return time.Now() }
		m.answers = func(context.Context, string, bool) bool { return true }
		m.probe = func(ctx context.Context, u string, _ int, quick bool) result {
			host := hostOf(u)
			mu.Lock()
			defer mu.Unlock()
			busy++
			tries++
			defer func() { busy-- }()
			out.most = max(out.most, busy)
			if !diedAt.IsZero() && strings.HasPrefix(host, "fine") {
				out.gap = max(out.gap, time.Since(lastTry[host]))
			}
			lastTry[host] = time.Now()
			addr := "203.0.113.5" // each server has its own
			if strings.HasPrefix(host, "fine") {
				addr = "203.0.113.6"
			}
			if !diedAt.IsZero() && backAt.IsZero() && strings.HasPrefix(host, "dead") {
				if quick {
					sleeping(quickConnect)
				} else {
					sleeping(probeTimeout)
				}
				return result{reason: "no answer in time", noConn: how != "hangs", addr: addr}
			}
			sleeping(200 * time.Millisecond)
			return result{status: 200, took: 200 * time.Millisecond, addr: addr}
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { m.Run(ctx); close(done) }()
		// Not on the minute: a check is due then, and whether it runs just before or
		// after the server dies would be a matter of chance.
		time.Sleep(5*time.Minute - time.Second)
		mu.Lock()
		diedAt = time.Now()
		mu.Unlock()
		r.mu.Lock()
		r.offline["web1"] = true
		r.mu.Unlock()
		time.Sleep(20 * time.Minute)
		mu.Lock()
		backAt = time.Now()
		if len(told) != dead {
			t.Fatalf("%d alerts for %d dead sites", len(told), dead)
		}
		out.first, out.last = told[0], told[len(told)-1]
		mu.Unlock()
		time.Sleep(10 * time.Minute)
		out.lowest = 100
		for _, v := range m.Status().Checks {
			if v.State != "up" {
				t.Fatalf("%s is still %s", v.Name, v.State)
			}
			if v.AvgMs != 200 {
				t.Errorf("%s took %d ms on average, want 200", v.Name, v.AvgMs)
			}
			if strings.HasPrefix(v.Name, "fine") {
				out.lowest = min(out.lowest, v.Day)
			} else if mins := time.Duration((100 - v.Day) / 100 * 35 * float64(time.Minute)); mins > 22*time.Minute || mins < 19*time.Minute-out.last {
				t.Errorf("%s was down for %s of 20 minutes, told after at most %s", v.Name, mins, out.last)
			}
		}
		cancel()
		<-done
		time.Sleep(probeTimeout) // for what was still running
		out.looks = int(looks.Load()) / tries
	})
	return out
}

func TestServerWithManySitesDies(t *testing.T) {
	for _, x := range []struct {
		how         string
		dead        int
		first, last time.Duration // at the latest
	}{{"gone", 1, time.Minute, time.Minute}, {"gone", 10, time.Minute, 90 * time.Second}, {"gone", 50, time.Minute, 210 * time.Second},
		{"gone", 150, time.Minute, 8 * time.Minute}, {"hangs", 50, time.Minute, 5 * time.Minute}, {"hangs", 150, time.Minute, 14 * time.Minute},
		{"typed", 150, time.Minute, 10 * time.Minute}} {
		o := die(t, x.how, x.dead, 50)
		t.Logf("%s %3d dead: first alert after %s, last after %s, healthy sites every %s at the longest, %d at once, back in %s, %d looks",
			x.how, x.dead, o.first.Round(time.Second), o.last.Round(time.Second), o.gap.Round(time.Second), o.most, o.back.Round(time.Second), o.looks)
		if o.first > x.first || o.last > x.last {
			t.Errorf("%s %d dead: first alert after %s, last after %s", x.how, x.dead, o.first, o.last)
		}
		if o.gap > 75*time.Second || o.lowest < 100 {
			t.Errorf("%s %d dead: healthy sites were tried every %s, uptime %.2f%%", x.how, x.dead, o.gap, o.lowest)
		}
		if o.most > atOnce || o.looks > 20 || o.back > 90*time.Second {
			t.Errorf("%s %d dead: %d at once, %d looks at the clock per try, back after %s", x.how, x.dead, o.most, o.looks, o.back)
		}
	}
}

// A check that had to wait behind others: the time it waited counts as what it was
// before, not as what the late try finds.
func TestLongWaitCountsAsBefore(t *testing.T) {
	r := newRig(t)
	c := &check{UptimeCheck: store.UptimeCheck{URL: "https://a.example.com/"}}
	c.down.open(r.now())
	try := func(after time.Duration, reason string) {
		r.clock = r.clock.Add(after)
		r.m.take(c, result{began: r.clock, at: r.clock, reason: reason, took: time.Millisecond})
	}
	want := func(ok, fail uint32) {
		t.Helper()
		if s := sum(c.hist.recent[:], 0, 1<<40); s.OK != ok || s.Fail != fail {
			t.Fatalf("up %d s, down %d s, want %d and %d", s.OK, s.Fail, ok, fail)
		}
	}
	try(time.Minute, "the connection was refused")
	want(0, 60)
	try(8*time.Minute, "")
	want(60, 60+7*60)
	try(3*time.Hour, "") // the core slept: only this minute is known
	want(120, 60+7*60)
}
