package alerts

import (
	"errors"
	"strings"
	"testing"
	"time"

	"servergate/internal/metrics"
	"servergate/internal/store"
)

// restart is what a restart of the gate leaves of w: only what was saved.
func (w *crashWatch) restart(now time.Time, proc string) {
	b := w.save()
	*w = crashWatch{dc: w.dc, list: w.list, pm2Watch: pm2Watch{procs: metrics.NewPM2Watch(proc), ask: w.ask}}
	w.restore(b, now)
}

func TestContainerLoopOutlivesARestart(t *testing.T) {
	for _, tc := range []struct {
		name string
		then func(d *dockerSim, c *ctrSim) // while the gate is away
		open bool
	}{
		{"still running", func(*dockerSim, *ctrSim) {}, true},
		{"crashed again", func(d *dockerSim, c *ctrSim) { d.crash(c, 1, false) }, true},
		{"list fails", func(d *dockerSim, _ *ctrSim) { d.listErr = errors.New("no answer") }, true},
		{"gave up", func(d *dockerSim, c *ctrSim) {
			c.state, c.exitCode, c.ended, c.policy, c.maxRetries = "exited", 1, d.now, "on-failure", 5
		}, true},
		{"stopped", func(d *dockerSim, c *ctrSim) { c.state, c.exitCode, c.ended = "exited", 137, d.now }, false},
		{"removed", func(d *dockerSim, _ *ctrSim) { d.ctrs = nil }, false},
		{"replaced", func(d *dockerSim, c *ctrSim) { c.id, c.restarts, c.created, c.started = "new", 0, d.now, d.now }, false},
	} {
		d, w := newSim(t)
		c := d.add("web", 48*time.Hour)
		d.sample(w, tick)
		for range crashLimit {
			d.crash(c, 1, false)
			d.sample(w, tick)
		}
		d.now = d.now.Add(5 * time.Minute)
		tc.then(d, c)
		w.restart(d.now, t.TempDir())
		if got := d.sample(w, tick); (got["ctr.demo-web"] != "") != tc.open {
			t.Errorf("%s: %v", tc.name, got)
		}
	}
}

func TestCrashAlertsCloseAfterARestart(t *testing.T) {
	d, w := newSim(t)
	c := d.add("web", 48*time.Hour)
	d.sample(w, tick)
	for range crashLimit {
		d.now = d.now.Add(time.Second)
		d.crash(c, 137, true)
		d.sample(w, tick)
	}
	if got := d.sample(w, tick); keys(got) != "ctr.demo-web oom.demo-web" {
		t.Fatalf("to begin with: %v", got)
	}
	d.now = d.now.Add(time.Hour) // a long time away is not a quiet time
	w.restart(d.now, t.TempDir())
	for i := range 59 {
		if got := d.sample(w, tick); keys(got) != "ctr.demo-web oom.demo-web" || !strings.Contains(got["oom.demo-web"], "256 MB") {
			t.Fatalf("sample %d: %v", i, got)
		}
	}
	d.sample(w, tick)
	if got := d.sample(w, tick); len(got) != 0 || w.save() != nil {
		t.Errorf("after 15 quiet minutes: %v, saved %s", got, w.save())
	}
}

func TestPM2AlertsOutliveARestart(t *testing.T) {
	for _, tc := range []struct {
		name string
		then func(p *pm2Sim, i int) // while the gate is away
		open bool                   // 20 minutes later
	}{
		{"steady again", func(*pm2Sim, int) {}, false},
		{"restarted meanwhile", func(p *pm2Sim, i int) { p.restart(i, api) }, false},
		{"given up meanwhile", func(p *pm2Sim, i int) { p.down(i, "errored") }, true},
	} {
		p := newPM2Sim(t)
		i := p.app("demo-api", api)
		p.app("demo-web", web) // the only other one: it must not be taken for demo-api
		p.quiet(20)
		for range crashLimit {
			p.restart(i, api)
			p.sample()
		}
		if got := p.sample(); keys(got) != "pm2.1000.demo-api" {
			t.Fatalf("%s: to begin with: %v", tc.name, got)
		}
		p.now = p.now.Add(5 * time.Minute)
		tc.then(p, i)
		p.w.restart(p.now, p.dir)
		var got map[string]string
		for n := range 80 {
			if got = p.sample(); n < 58 && keys(got) != "pm2.1000.demo-api" {
				t.Fatalf("%s: sample %d: %v", tc.name, n, got)
			}
		}
		if (len(got) == 1) != tc.open {
			t.Errorf("%s: 20 minutes later: %v", tc.name, got)
		}
	}
}

// PM2 gave up on an app before the restart: no process of it is left to see.
func TestPM2GaveUpOutlivesARestart(t *testing.T) {
	p := newPM2Sim(t)
	i := p.app("demo-api", api)
	p.app("demo-web", web)
	p.quiet(20)
	p.restart(i, api) // PM2 tried again just before
	p.quiet(1)
	p.down(i, "errored")
	var got map[string]string
	for range 10 {
		got = p.sample()
	}
	if !strings.Contains(got["pm2.1000.demo-api"], "PM2 stopped restarting it") {
		t.Fatalf("to begin with: %v", got)
	}
	p.w.restart(p.now, p.dir)
	for n := range 200 {
		if got = p.sample(); len(got) != 1 {
			t.Fatalf("sample %d: %v", n, got)
		}
	}
	p.restart(i, api) // fixed
	p.apps[i].Status = "online"
	for range 62 {
		got = p.sample()
	}
	if len(got) != 0 {
		t.Errorf("still open after it was fixed: %v", got)
	}
}

// Through alerts.json, as in the binaries: nobody is told that it is over.
func TestRestartDoesNotResolveACrashLoop(t *testing.T) {
	d, w := newSim(t)
	d.now = time.Now()
	c := d.add("web", 48*time.Hour)
	dir, p := t.TempDir(), &fakeChannels{}
	a := store.AlertSettings{ContainerDown: true, CooldownMin: 60, WebhookURL: "https://hooks.example.com/x"}
	round := func(m *Manager) {
		d.now = d.now.Add(tick)
		cond := map[string]string{}
		m.checkCrashes(true, d.now, cond)
		m.finish(d.now, a, cond)
		waitSent(t, m.out)
	}
	start := func() *Manager {
		m := startGate(t, dir, p)
		m.crash.dc, m.crash.list, m.crash.procs = w.dc, w.list, metrics.NewPM2Watch(dir)
		return m
	}
	m := start()
	round(m)
	for range crashLimit {
		d.crash(c, 1, false)
		round(m)
	}
	for range 3 {
		m = start()
		round(m)
		round(m)
	}
	if got := p.of("webhook"); len(got) != 1 || len(m.Firing()) != 1 {
		t.Fatalf("sent %q, firing %v", got, m.Firing())
	}
	for range 62 {
		round(m)
	}
	if got := p.of("webhook"); len(got) != 2 || !strings.HasPrefix(got[1], "Resolved: ") || m.crashes != nil {
		t.Fatalf("after 15 quiet minutes: sent %q, saved %s", got, m.crashes)
	}
}
