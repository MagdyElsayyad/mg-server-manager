package alerts

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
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

// ctrSim is a container the way Docker keeps it.
type ctrSim struct {
	id, name           string
	created            time.Time
	started, ended     time.Time
	state              string
	restarts, exitCode int
	oomKilled          bool
	labels             map[string]string
	policy, startErr   string // "" is "always"
	maxRetries         int
}

type dockerSim struct {
	mu       sync.Mutex
	now      time.Time
	ctrs     []*ctrSim
	events   []string
	inspects int
	broken   bool // inspecting fails
	listErr  error
}

func ago(d time.Duration) string {
	switch s := int(d.Seconds()); {
	case s < 1:
		return "Less than a second"
	case s == 1:
		return "1 second"
	case s < 60:
		return fmt.Sprintf("%d seconds", s)
	case s < 120:
		return "About a minute"
	case s < 3600:
		return fmt.Sprintf("%d minutes", s/60)
	}
	return fmt.Sprintf("%d hours", int(d.Hours()+0.5))
}

func (d *dockerSim) list() ([]docker.Container, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []docker.Container
	for _, c := range d.ctrs {
		st := "Up " + ago(d.now.Sub(c.started))
		switch c.state {
		case "restarting":
			st = fmt.Sprintf("Restarting (%d) %s ago", c.exitCode, ago(d.now.Sub(c.ended)))
		case "exited":
			st = fmt.Sprintf("Exited (%d) %s ago", c.exitCode, ago(d.now.Sub(c.ended)))
		}
		out = append(out, docker.Container{ID: c.id, Names: []string{"/" + c.name}, State: c.state, Status: st, Created: c.created.Unix(), Labels: c.labels})
	}
	return out, d.listErr
}

func (d *dockerSim) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if r.URL.Path == "/events" {
		q := r.URL.Query()
		if q.Get("since") == "" || q.Get("until") == "" || !strings.Contains(q.Get("filters"), `"oom"`) {
			http.Error(w, "bad query", http.StatusBadRequest)
			return
		}
		for _, e := range d.events {
			fmt.Fprintln(w, e)
		}
		return
	}
	for _, c := range d.ctrs {
		if r.URL.Path == "/containers/"+c.id+"/json" {
			d.inspects++
			if d.broken {
				break
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"RestartCount": c.restarts,
				"State":      map[string]any{"Running": c.state != "exited", "Restarting": c.state == "restarting", "ExitCode": c.exitCode, "OOMKilled": c.oomKilled, "Error": c.startErr},
				"HostConfig": map[string]any{"Memory": 256 << 20, "RestartPolicy": map[string]any{"Name": cmp.Or(c.policy, "always"), "MaximumRetryCount": c.maxRetries}}})
			return
		}
	}
	http.Error(w, `{"message":"no"}`, http.StatusInternalServerError)
}

// crash is what Docker does under a restart policy when a container ends.
func (d *dockerSim) crash(c *ctrSim, code int, oom bool) {
	if oom {
		d.events = append(d.events, fmt.Sprintf(`{"Type":"container","Action":"oom","Actor":{"ID":%q}}`, c.id))
	}
	d.events = append(d.events, fmt.Sprintf(`{"Type":"container","Action":"die","Actor":{"ID":%q,"Attributes":{"exitCode":"%d"}}}`, c.id, code))
	c.restarts++
	c.state, c.started, c.exitCode, c.oomKilled = "running", d.now, 0, false
}

func newSim(t *testing.T) (*dockerSim, *crashWatch) {
	t.Helper()
	dir, err := os.MkdirTemp("", "dk") // short: a socket's path has a limit
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Skipf("no unix sockets here: %v", err)
	}
	d := &dockerSim{now: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	srv := httptest.NewUnstartedServer(d)
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
	return d, &crashWatch{dc: docker.New(sock), list: d.list, pm2Watch: pm2Watch{procs: metrics.NewPM2Watch(dir)}}
}

func (d *dockerSim) add(id string, age time.Duration) *ctrSim {
	c := &ctrSim{id: id, name: "demo-" + id, state: "running", created: d.now.Add(-age), started: d.now.Add(-age)}
	d.ctrs = append(d.ctrs, c)
	return c
}

// sample moves the clock and evaluates, with what the alert about a container's state says
// already in place, as in Evaluate.
func (d *dockerSim) sample(w *crashWatch, step time.Duration) map[string]string {
	d.now = d.now.Add(step)
	cond := map[string]string{}
	list, err := d.list()
	if err == nil {
		for _, c := range list {
			if msg := containerProblem(c, nil); msg != "" {
				cond["ctr."+c.Name()] = msg
			}
		}
	}
	w.check(true, d.now, cond)
	return cond
}

func keys(m map[string]string) string { return strings.Join(slices.Sorted(maps.Keys(m)), " ") }

const tick = 15 * time.Second

func TestContainerCrashLoop(t *testing.T) {
	d, w := newSim(t)
	c := d.add("web", 48*time.Hour)
	c.restarts = 40 // long ago: not part of this
	d.sample(w, tick)
	// It crashes after 50 seconds each time, and looks healthy at every sample.
	var got map[string]string
	for i := range 6 {
		for range 3 {
			if got = d.sample(w, tick); i < 5 && len(got) > 0 {
				t.Fatalf("alert after %d restarts: %v", i, got)
			}
		}
		if i < 5 {
			d.now = d.now.Add(5 * time.Second)
			d.crash(c, 1, false)
		}
	}
	if want := "Container demo-web restarted 5 times in 10 minutes (last exit code 1)"; got["ctr.demo-web"] != want || len(got) != 1 {
		t.Fatalf("got %v, want %q", got, want)
	}
	// It stays open while it is quiet, for 15 minutes from the last restart.
	for range 56 {
		if got = d.sample(w, tick); len(got) != 1 {
			t.Fatalf("closed after %s: %v", d.now.Sub(c.started), got)
		}
	}
	for range 4 {
		got = d.sample(w, tick)
	}
	if len(got) != 0 {
		t.Errorf("still open after %s: %v", d.now.Sub(c.started), got)
	}
}

func TestSlowAndManualRestarts(t *testing.T) {
	d, w := newSim(t)
	slow, manual, redeployed := d.add("slow", 48*time.Hour), d.add("manual", 48*time.Hour), d.add("v0", 48*time.Hour)
	manual.restarts = 9
	d.sample(w, tick)
	for i := range 240 { // an hour
		if i%12 == 0 { // every 3 minutes
			d.crash(slow, 1, false)
		}
		if i%3 == 0 {
			manual.restarts, manual.started = 0, d.now // docker restart
			// docker compose up with a new image: a new container with the old name
			redeployed.id, redeployed.created, redeployed.started, redeployed.restarts = fmt.Sprint("v", i+1), d.now, d.now, 1
		}
		if got := d.sample(w, tick); len(got) > 0 {
			t.Fatalf("sample %d: %v", i, got)
		}
	}
	if len(w.ctrs) != 3 {
		t.Errorf("%d containers are remembered", len(w.ctrs))
	}
}

// A container that crashes at once is caught waiting to restart at one sample and running
// at the next: that is one alert from start to end.
func TestCrashLoopIsOneAlert(t *testing.T) {
	d, w := newSim(t)
	c := d.add("web", 48*time.Hour)
	d.sample(w, tick)
	for i := range 20 {
		c.restarts += 2
		c.state, c.exitCode, c.ended, c.started = "restarting", 3, d.now.Add(tick-2*time.Second), d.now.Add(tick-time.Second)
		if i%2 == 1 {
			c.state, c.exitCode = "running", 0
		}
		got := d.sample(w, tick)
		if keys(got) != "ctr.demo-web" {
			t.Fatalf("sample %d: %v", i, got)
		}
		if i == 4 && got["ctr.demo-web"] != "Container demo-web restarted 5 times in 10 minutes (last exit code 3)" {
			t.Errorf("sample %d: %v", i, got)
		}
	}
	// Someone stops it: there is no loop any more.
	c.state, c.exitCode, c.ended = "exited", 0, d.now
	if got := d.sample(w, tick); len(got) > 0 {
		t.Errorf("stopped: %v", got)
	}
}

// Stopping a container that crashes in a loop ends the alert, also when it ignores the
// signal and ends with 137, or is stopped while Docker waits to start it again. When Docker
// gave up on it, the alert stays.
func TestStoppedCrashLoop(t *testing.T) {
	for _, tc := range []struct {
		name     string
		end      func(*ctrSim)
		restarts int
		open     bool
	}{
		{"stopped", func(c *ctrSim) { c.exitCode = 137 }, 5, false},
		{"stopped between two starts", func(c *ctrSim) { c.exitCode, c.ended = 3, c.ended.Add(-50*time.Second) }, 5, false},
		{"stopped before the last try", func(c *ctrSim) { c.exitCode, c.policy, c.maxRetries = 137, "on-failure", 9 }, 5, false},
		{"last try failed", func(c *ctrSim) { c.exitCode, c.policy, c.maxRetries = 3, "on-failure", 5 }, 5, true},
		{"cannot start any more", func(c *ctrSim) { c.exitCode, c.startErr = 3, "the bind source does not exist" }, 5, true},
	} {
		d, w := newSim(t)
		c := d.add("web", 48*time.Hour)
		d.sample(w, tick)
		for range tc.restarts {
			d.crash(c, 3, false)
			d.sample(w, tick)
		}
		if got := d.sample(w, tick); len(got) != 1 {
			t.Fatalf("%s: no alert to begin with: %v", tc.name, got)
		}
		c.state, c.ended = "exited", d.now
		tc.end(c)
		for i := range 100 {
			if got := d.sample(w, tick); (len(got) == 1) != tc.open {
				t.Fatalf("%s: sample %d: %v", tc.name, i, got)
			}
		}
		// Started again, it is watched like before.
		c.state, c.startErr, c.started, c.restarts = "running", "", d.now, 0
		d.sample(w, tick)
		for range crashLimit {
			d.crash(c, 3, false)
			d.sample(w, tick)
		}
		if got := d.sample(w, tick); len(got) != 1 {
			t.Errorf("%s: a new loop is not reported: %v", tc.name, got)
		}
	}
}

// A container created a moment ago crashes from the start, before it was ever looked at.
func TestNewContainerCrashLoop(t *testing.T) {
	d, w := newSim(t)
	d.sample(w, tick)
	c := d.add("web", 0)
	c.restarts = 6
	if got := d.sample(w, tick); !strings.Contains(got["ctr.demo-web"], "restarted 6 times") {
		t.Errorf("got %v", got)
	}
	// Replaced by a version that works: a new container starts from zero.
	c.id, c.restarts, c.created, c.started = "web2", 0, d.now, d.now
	if got := d.sample(w, tick); len(got) > 0 {
		t.Errorf("after the new version: %v", got)
	}
}

func TestOutOfMemory(t *testing.T) {
	d, w := newSim(t)
	c, job := d.add("web", 48*time.Hour), d.add("job", 48*time.Hour)
	d.sample(w, tick)
	d.now = d.now.Add(tick - 2*time.Second)
	d.crash(c, 137, true)
	job.state, job.exitCode, job.oomKilled, job.ended = "exited", 137, true, d.now
	got := d.sample(w, 2*time.Second)
	if want := "Container demo-web ran out of memory and was killed (its limit is 256 MB)"; got["oom.demo-web"] != want || len(got) != 2 {
		t.Errorf("got %v, want %q", got, want)
	}
	// Without a restart policy it stays down, which has an alert of its own already.
	if msg := got["ctr.demo-job"]; !strings.HasPrefix(msg, "Container demo-job stopped with exit code 137") || !strings.HasSuffix(msg, "ran out of memory") {
		t.Errorf("job: %q", msg)
	}
	d.events = nil
	for range 61 {
		got = d.sample(w, tick)
	}
	if keys(got) != "ctr.demo-job" {
		t.Errorf("after 15 quiet minutes: %v", got)
	}
}

// The collector reads all stats between the list and the inspect, so a container listed as
// restarting can be running again by then, and Docker has forgotten how it ended.
func TestListIsOlderThanInspect(t *testing.T) {
	d, w := newSim(t)
	c := d.add("web", 48*time.Hour)
	d.sample(w, tick)
	var old []docker.Container
	w.list = func() ([]docker.Container, error) { return old, nil }
	look := func(oom, remembered bool) map[string]string {
		d.now = d.now.Add(tick)
		c.state, c.exitCode, c.ended = "restarting", 3, d.now.Add(-time.Second)
		old, _ = d.list()
		d.crash(c, 3, oom)
		if !remembered {
			d.events = nil
		}
		cond := map[string]string{}
		w.check(true, d.now, cond)
		return cond
	}
	for range 4 {
		look(false, true)
	}
	// Docker remembers only some events, but the list still has the exit code.
	if got := look(false, false)["ctr.demo-web"]; got != "Container demo-web restarted 5 times in 10 minutes (last exit code 3)" {
		t.Errorf("got %q", got)
	}
	if got := look(true, true); got["oom.demo-web"] == "" {
		t.Errorf("no alert about the lack of memory: %v", got)
	}
}

func TestDockerErrorsKeepState(t *testing.T) {
	d, w := newSim(t)
	c := d.add("web", 5*time.Minute)
	c.restarts, c.started = 5, d.now
	if got := d.sample(w, tick); len(got) != 1 {
		t.Fatalf("got %v", got)
	}
	d.listErr = fmt.Errorf("docker is restarting")
	for range 100 {
		if got := d.sample(w, tick); len(got) != 1 {
			t.Fatalf("Docker does not answer, and the alert is gone: %v", got)
		}
	}
	d.listErr = nil
	if got := d.sample(w, tick); len(got) != 0 {
		t.Errorf("it ran for %s: %v", d.now.Sub(c.started), got)
	}

	// A container that could not be read is read again later, however old it is by then.
	d.crash(c, 1, false)
	d.broken = true
	for range 10 {
		d.sample(w, tick)
	}
	d.broken = false
	d.sample(w, tick)
	if got := w.ctrs["web"]; got.count != 6 || got.r.count(d.now) != 1 {
		t.Errorf("after the failed reads: %+v", got)
	}
}

func TestCrashWatchCost(t *testing.T) {
	d, w := newSim(t)
	for i := range 100 {
		d.add(fmt.Sprint("c", i), time.Duration(i+2)*time.Minute).restarts = i
	}
	runner := d.add("runner", 0)
	runner.labels = map[string]string{docker.LabelPM2: "list"}
	for range 20 {
		if got := d.sample(w, tick); len(got) > 0 {
			t.Fatal(got)
		}
	}
	if d.inspects != 0 {
		t.Errorf("%d inspect calls for 100 steady containers", d.inspects)
	}
	d.ctrs[0].started = d.now // started again: read once or twice, not at every sample
	for range 20 {
		d.sample(w, tick)
	}
	if d.inspects < 1 || d.inspects > 3 {
		t.Errorf("%d inspect calls for one start", d.inspects)
	}
	w.check(false, d.now, nil)
	if w.ctrs != nil || w.apps != nil {
		t.Error("switched off, it still remembers")
	}
}

// Through the collector and Evaluate, as in the binaries.
func TestEvaluateFindsCrashLoop(t *testing.T) {
	d, w := newSim(t)
	d.now = time.Now()
	c := d.add("web", time.Hour)
	c.created, c.started, c.restarts = d.now, d.now, 5
	mux := http.NewServeMux()
	mux.HandleFunc("GET /containers/json", func(rw http.ResponseWriter, r *http.Request) {
		list, _ := d.list()
		_ = json.NewEncoder(rw).Encode(list)
	})
	mux.Handle("/", d)
	dir, err := os.MkdirTemp("", "dk")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	ln, err := net.Listen("unix", filepath.Join(dir, "d.sock"))
	if err != nil {
		t.Skip(err)
	}
	srv := httptest.NewUnstartedServer(mux)
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
	w.dc = docker.New(ln.Addr().String())

	st, err := store.Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	_ = st.Update(func(s *store.State) error { s.Alerts = store.AlertSettings{ContainerDown: true}; return nil })
	col := metrics.NewCollector(metrics.NewHostReader(dir, dir), w.dc, 10*time.Millisecond, filepath.Join(t.TempDir(), "m.gz"))
	m := New(st, col)
	col.OnSample = m.Evaluate
	m.WatchCrashes(w.dc)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); col.Run(ctx) }()
	defer func() { cancel(); <-done }()
	for range 500 {
		if f := m.Firing(); len(f) > 0 {
			if f[0].Key != "ctr.demo-web" || !strings.Contains(f[0].Message, "restarted 5 times") {
				t.Errorf("got %+v", f)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Error("no alert")
}
