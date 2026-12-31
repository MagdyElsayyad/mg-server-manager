package alerts

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"servergate/internal/docker"
	"servergate/internal/metrics"
	"servergate/internal/store"
)

// startGate is a gate that starts with the alerts.json in dir. Nothing samples: a test calls
// finish or checkStop itself.
func startGate(t *testing.T, dir string, p *fakeChannels) *Manager {
	t.Helper()
	st, err := store.Open(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	m := New(st, metrics.NewCollector(metrics.NewHostReader(dir, dir), docker.New(filepath.Join(dir, "none.sock")),
		time.Minute, filepath.Join(dir, "m.gz")))
	m.out.send = p.send
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	m.Start(ctx, filepath.Join(dir, "alerts.json"))
	m.out.pauses = []time.Duration{time.Millisecond, time.Millisecond}
	return m
}

var hookOnly = store.AlertSettings{WebhookURL: "https://hooks.example.com/SECRET", CooldownMin: 60, ContainerDown: true}

func TestAlertsSurviveARestart(t *testing.T) {
	dir, p := t.TempDir(), &fakeChannels{}
	now := time.Now()
	down := map[string]string{"ctr.web": "web is down"}

	m := startGate(t, dir, p)
	m.finish(now, hookOnly, down)
	m.Relayed([]byte(`{"s1":{}}`), []Event{{T: now, Key: "s1/host.disk", State: "firing", Message: "Disk is full", Server: "web-1"}})
	m.Save()
	waitSent(t, m.out)

	path := filepath.Join(dir, "alerts.json")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "SECRET") {
		t.Fatalf("a setting was saved: %s", b)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode())
	}

	m = startGate(t, dir, p)
	if f := m.Firing(); len(f) != 1 || f[0].Key != "ctr.web" || !f[0].Since.Equal(now) {
		t.Fatalf("firing after the restart: %+v", f)
	}
	if e := m.Events(); len(e) != 2 || e[0].Server != "web-1" || e[1].Key != "ctr.web" {
		t.Fatalf("events after the restart: %+v", e)
	}
	if string(m.RelayState()) != `{"s1":{}}` {
		t.Fatalf("relay state %s", m.RelayState())
	}
	m.finish(now.Add(time.Minute), hookOnly, down)
	m.finish(now.Add(2*time.Minute), hookOnly, nil)
	waitSent(t, m.out)
	if got := strings.Join(p.of("webhook"), "|"); got != "web is down|Resolved: web is down" {
		t.Fatalf("sent %q", got)
	}
}

func TestDamagedFileStartsEmpty(t *testing.T) {
	for _, bad := range []string{"", "{", `{"tracker":7}`, `null`, `{"tracker":{"active":null},"stops":{"web":null},"events":null}`} {
		dir := t.TempDir()
		path := filepath.Join(dir, "alerts.json")
		if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		m := startGate(t, dir, &fakeChannels{})
		if len(m.Firing()) != 0 || len(m.Events()) != 0 {
			t.Fatalf("%q: %v %v", bad, m.Firing(), m.Events())
		}
		m.ExpectStop("db")
		m.finish(time.Now(), hookOnly, map[string]string{"ctr.web": "web is down"})
		waitSent(t, m.out)
		if again := startGate(t, dir, &fakeChannels{}); len(again.Firing()) != 1 {
			t.Fatalf("%q: not saved afterwards", bad)
		}
	}
}

func TestSavedOnlyWhenSomethingChanged(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "alerts.json")
	m := startGate(t, dir, &fakeChannels{})
	now := time.Now()
	m.finish(now, hookOnly, nil)
	if _, err := os.Stat(path); err == nil {
		t.Fatal("saved with nothing to save")
	}
	m.finish(now, hookOnly, map[string]string{"host.cpu": "CPU 91%"})
	waitSent(t, m.out)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	m.finish(now.Add(time.Minute), hookOnly, map[string]string{"host.cpu": "CPU 93%"}) // the text changes with every sample
	if _, err := os.Stat(path); err == nil {
		t.Fatal("saved again for an alert that goes on")
	}
}

func TestHistoryIsBounded(t *testing.T) {
	dir := t.TempDir()
	m := startGate(t, dir, &fakeChannels{})
	for i := range MaxEvents + 20 {
		m.Relayed(nil, []Event{{Message: fmt.Sprint(i)}})
	}
	m.Save()
	e := startGate(t, dir, &fakeChannels{}).Events()
	if len(e) != MaxEvents || e[0].Message != fmt.Sprint(MaxEvents+19) {
		t.Fatalf("%d events, newest %q", len(e), e[0].Message)
	}
}

func TestUnsentAlertIsSentAfterAPause(t *testing.T) {
	p := &fakeChannels{fail: map[string]int{"webhook": 3}}
	m := startGate(t, t.TempDir(), p)
	now := time.Now()
	down := map[string]string{"ctr.web": "web is down"}
	m.finish(now, hookOnly, down)
	waitSent(t, m.out)
	m.finish(now.Add(time.Minute), hookOnly, down)
	waitSent(t, m.out)
	if n := len(p.of("webhook")); n != 3 {
		t.Fatalf("%d tries, want 3", n)
	}
	m.finish(now.Add(failedPause), hookOnly, down) // nobody was told: the cooldown does not count
	waitSent(t, m.out)
	if n := len(p.of("webhook")); n != 4 {
		t.Fatalf("%d tries, want one more after the pause", n)
	}
}

func TestStopsFromTheGate(t *testing.T) {
	ctr := func(id, state string) docker.Container {
		return docker.Container{ID: id, Names: []string{"/web"}, State: state, Status: "Exited (137) 1 second ago"}
	}
	type look struct {
		after time.Duration // since the stop
		c     docker.Container
		pages bool
	}
	for name, looks := range map[string][]look{
		"slow to stop, stays stopped": {
			{time.Second, ctr("a", "running"), false},
			{16 * time.Second, ctr("a", "exited"), false},
			{48 * time.Hour, ctr("a", "exited"), false},
		},
		"started again, then crashes": {
			{time.Second, ctr("a", "exited"), false},
			{time.Minute, ctr("a", "running"), false},
			{2 * time.Minute, ctr("a", "exited"), true},
		},
		"never stopped, crashes much later": {
			{time.Second, ctr("a", "running"), false},
			{stopLimit + time.Second, ctr("a", "running"), false},
			{time.Hour, ctr("a", "exited"), true},
		},
		"replaced by a new container that crashes": {
			{time.Second, ctr("a", "exited"), false},
			{time.Minute, ctr("b", "exited"), true},
		},
		"samples far apart": {
			{4 * time.Minute, ctr("a", "exited"), false},
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			m := startGate(t, dir, &fakeChannels{})
			m.ExpectStop("web")
			at := m.stops["web"].At
			for i, l := range looks {
				m.checkStop(l.c, at.Add(l.after))
				if got := containerProblem(l.c, m.stops) != ""; got != l.pages {
					t.Fatalf("look %d: pages %v, want %v", i, got, l.pages)
				}
				m.Save()
				m = startGate(t, dir, &fakeChannels{}) // a restart of the gate changes nothing
			}
		})
	}
}

func TestCrashRightAfterARestartFromTheGate(t *testing.T) {
	m := startGate(t, t.TempDir(), &fakeChannels{})
	m.ExpectStop("web")
	m.ExpectRunning("web")
	m.ExpectRunning("other") // never stopped: nothing to end
	now := m.stops["web"].At
	c := docker.Container{ID: "a", Names: []string{"/web"}, State: "exited", Status: "Exited (1) 1 second ago"}
	m.checkStop(c, now.Add(time.Second))
	if containerProblem(c, m.stops) != "" {
		t.Fatal("paged for a list from before the start")
	}
	m.checkStop(c, now.Add(startGrace+time.Minute))
	if containerProblem(c, m.stops) == "" {
		t.Fatal("a container that did not come up again was not reported")
	}
}

func TestStopsOfRemovedContainersAreForgotten(t *testing.T) {
	m := startGate(t, t.TempDir(), &fakeChannels{})
	m.ExpectStop("web")
	at := m.stops["web"].At
	m.forgetStops(nil, at.Add(time.Second))
	if len(m.stops) != 1 {
		t.Fatal("forgotten at once")
	}
	m.forgetStops(nil, at.Add(stopLimit+time.Second))
	if len(m.stops) != 0 {
		t.Fatal("kept forever")
	}
}

func TestChecksThatCouldNotLook(t *testing.T) {
	m := startGate(t, t.TempDir(), &fakeChannels{}) // no sample yet: no averages, no disk size
	a := store.AlertSettings{CPUPct: 90, MemPct: 90, DiskPct: 90, ContainerDown: true, CertDays: 14}
	m.listErr = context.DeadlineExceeded
	for key, want := range map[string]bool{"host.cpu": true, "host.mem": true, "host.disk": true, "ctr.web": true, "cert.example.com": false, "later.check": true} {
		if got := m.unknown(m.began.Add(time.Minute), a)(key); got != want {
			t.Errorf("%s: unknown %v, want %v", key, got, want)
		}
		if m.unknown(m.began.Add(time.Hour), store.AlertSettings{})(key) {
			t.Errorf("%s: turned off, but its alert would stay", key)
		}
	}
}

// A send that is under way does not look at the context, like the one of an email.
func TestWaitingAlertsAreSentAfterAStopOrAKill(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "alerts.json")
	now := time.Now()
	down := map[string]string{}
	for i := range 5 {
		down[fmt.Sprint("ctr.", i)] = fmt.Sprint(i, " is down")
	}
	m := startGate(t, dir, &fakeChannels{})
	ctx, stop := context.WithCancel(context.Background())
	busy, hold := make(chan struct{}, len(down)), make(chan struct{})
	m.out.ctx = ctx
	m.out.send = func(_ context.Context, _ store.AlertSettings, _ string, e Event) error {
		if e.Key != "ctr.0" { // the first one arrives
			busy <- struct{}{}
			<-hold
		}
		return nil
	}
	m.finish(now, hookOnly, down)
	<-busy
	killed, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	stop()
	stopped, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for name, file := range map[string][]byte{"kill": killed, "stop": stopped} {
		dir, p := t.TempDir(), &fakeChannels{}
		if err := os.WriteFile(filepath.Join(dir, "alerts.json"), file, 0o600); err != nil {
			t.Fatal(err)
		}
		m := startGate(t, dir, p)
		m.finish(now.Add(time.Minute), hookOnly, down)
		m.finish(now.Add(2*time.Minute), hookOnly, down)
		waitSent(t, m.out)
		if got := strings.Join(p.of("webhook"), "|"); got != "1 is down|2 is down|3 is down|4 is down" {
			t.Errorf("after a %s: sent %q", name, got)
		}
	}
	close(hold)
	waitSent(t, m.out)
}

func TestAlertFromBeforeThereWasAChannel(t *testing.T) {
	dir, p := t.TempDir(), &fakeChannels{}
	path := filepath.Join(dir, "alerts.json")
	now := time.Now()
	none := store.AlertSettings{ContainerDown: true, CooldownMin: 60}
	down := map[string]string{"ctr.web": "web is down"}
	m := startGate(t, dir, p)
	m.finish(now, none, down)
	if len(m.Events()) != 1 || len(m.Firing()) != 1 {
		t.Fatalf("history %v, firing %v", m.Events(), m.Firing())
	}
	m = startGate(t, dir, p)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	m.finish(now.Add(time.Minute), none, down)
	m.finish(now.Add(2*time.Minute), none, down)
	if _, err := os.Stat(path); err == nil {
		t.Fatal("saved with every round while there is no channel")
	}
	m.finish(now.Add(3*time.Minute), hookOnly, down)
	waitSent(t, m.out)
	m.finish(now.Add(4*time.Minute), hookOnly, down)
	m.finish(now.Add(5*time.Minute), hookOnly, nil)
	waitSent(t, m.out)
	if got := strings.Join(p.got, "|"); got != "webhook web is down|webhook Resolved: web is down" {
		t.Fatalf("sent %q", got)
	}
}

// The collector keeps just under an hour of samples, so 60 minutes never have an average.
func TestAverageThatWillNeverComeIsNotUnknown(t *testing.T) {
	m := startGate(t, t.TempDir(), &fakeChannels{})
	a := store.AlertSettings{CPUPct: 90, MemPct: 90, ForMinutes: 60}
	m.finish(m.began, a, map[string]string{"host.cpu": "CPU averaged 95%", "host.mem": "Memory averaged 95%"})
	m.finish(m.began.Add(time.Hour), a, nil)
	if n := len(m.Firing()); n != 2 {
		t.Fatalf("%d firing while the average may still come, want 2", n)
	}
	m.finish(m.began.Add(time.Hour+checkSettle), a, nil)
	if f := m.Firing(); len(f) != 0 {
		t.Fatalf("still firing: %v", f)
	}
}

func TestNoEndForAStartThatWasLost(t *testing.T) {
	p := &fakeChannels{fail: map[string]int{"webhook": 3}} // and works from then on
	m := startGate(t, t.TempDir(), p)
	now := time.Now()
	m.finish(now, hookOnly, map[string]string{"ctr.web": "web is down"})
	m.finish(now.Add(15*time.Second), hookOnly, nil) // over while the start is still tried
	waitSent(t, m.out)
	if got := strings.Join(p.of("webhook"), "|"); got != "web is down|web is down|web is down" {
		t.Fatalf("sent %q", got)
	}
	if n := len(m.Events()); n != 2 {
		t.Fatalf("%d events in the history, want the start and the end", n)
	}
}

func TestAlertCutOffByAStopIsSentAfterTheRestart(t *testing.T) {
	dir, p := t.TempDir(), &fakeChannels{fail: map[string]int{"webhook": 1}}
	now := time.Now()
	down := map[string]string{"ctr.web": "web is down"}
	m := startGate(t, dir, p)
	ctx, stop := context.WithCancel(context.Background())
	m.out.ctx, m.out.pauses = ctx, []time.Duration{time.Hour}
	m.finish(now, hookOnly, down)
	for len(p.of("webhook")) == 0 {
		time.Sleep(time.Millisecond)
	}
	stop() // while it waits for its second try
	waitSent(t, m.out)

	m = startGate(t, dir, p)
	m.finish(now.Add(time.Minute), hookOnly, down)
	m.finish(now.Add(2*time.Minute), hookOnly, down)
	waitSent(t, m.out)
	if n := len(p.of("webhook")); n != 2 {
		t.Fatalf("%d tries, want the one before the stop and one after it", n)
	}
}

// The first sample after a start always says 0% CPU, and is averaged with the saved ones.
func TestHighCPUGoesOnAfterARestart(t *testing.T) {
	dir, p := t.TempDir(), &fakeChannels{}
	now := time.Now()
	a := store.AlertSettings{WebhookURL: "https://hooks.example.com/x", CPUPct: 90, ForMinutes: 1, CooldownMin: 60}
	m := startGate(t, dir, p)
	m.finish(now.Add(-5*time.Minute), a, map[string]string{"host.cpu": "CPU averaged 95%"})
	waitSent(t, m.out)

	// The history from before the restart, and a CPU that stays at 95%.
	f, err := os.Create(filepath.Join(dir, "m.gz"))
	if err != nil {
		t.Fatal(err)
	}
	zw := gzip.NewWriter(f)
	fmt.Fprint(zw, `{"hostRecent":{"pts":[`)
	for s := int64(600); s > 15; s -= 15 {
		fmt.Fprintf(zw, "[%d,95],", now.Unix()-s)
	}
	fmt.Fprintf(zw, "[%d,95]]}}", now.Unix()-15)
	if err := errors.Join(zw.Close(), f.Close()); err != nil {
		t.Fatal(err)
	}
	cpu := func(n int) {
		if err := os.WriteFile(filepath.Join(dir, "stat"), fmt.Appendf(nil, "cpu %d 0 0 %d\n", 95*n, 5*n), 0o600); err != nil {
			t.Error(err)
		}
	}
	cpu(1)

	m = startGate(t, dir, p)
	if err := m.st.Update(func(s *store.State) error { s.Alerts = a; return nil }); err != nil {
		t.Fatal(err)
	}
	m.col = metrics.NewCollector(metrics.NewHostReader(dir, dir), docker.New(filepath.Join(dir, "none.sock")),
		10*time.Millisecond, filepath.Join(dir, "m.gz"))
	ctx, cancel := context.WithCancel(context.Background())
	rounds, low := 0, false
	m.col.OnSample = func() {
		v, ok := m.col.HostAvg(0, time.Minute)
		low = low || ok && v < a.CPUPct
		m.Evaluate()
		if rounds++; rounds == 5 {
			cancel()
		}
		cpu(rounds + 1)
	}
	m.col.Run(ctx)
	waitSent(t, m.out)
	if !low {
		t.Fatal("the average was never too low: this tests nothing")
	}
	if got := p.of("webhook"); len(got) != 1 || len(m.Firing()) != 1 {
		t.Fatalf("sent %q, firing %v", got, m.Firing())
	}
	if !m.unknown(m.first.Add(time.Minute), a)("host.cpu") {
		t.Fatal("the first sample is still in the average")
	}
	if m.unknown(m.first.Add(time.Minute+2*time.Second), a)("host.cpu") {
		t.Fatal("the first sample has left the average: a low one is true now")
	}
}
