package fleet

import (
	"context"
	"encoding/json"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"servergate/internal/alerts"
	"servergate/internal/store"
)

const diskFull = `[{"key":"host.disk","message":"Disk is 91% full"}]`

// relayRig feeds the relay what an agent's overview says, without an agent.
type relayRig struct {
	t *testing.T
	m *Manager

	mu  sync.Mutex
	now time.Time
	got []string
}

func newRelayRig(t *testing.T) *relayRig {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "s.json"))
	if err != nil {
		t.Fatal(err)
	}
	_ = st.Update(func(s *store.State) error {
		s.Alerts = store.DefaultAlerts() // a cooldown of 60 minutes
		s.Alerts.WebhookURL = "https://hooks.example.com/x"
		return nil
	})
	m, err := New(st, "test")
	if err != nil {
		t.Fatal(err)
	}
	r := &relayRig{t: t, m: m, now: time.Now()}
	m.relay.now = func() time.Time { return r.now }
	m.relay.notify = func(_ context.Context, _ store.AlertSettings, host string, e alerts.Event) error {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.got = append(r.got, host+" "+e.State+": "+e.Message)
		return nil
	}
	return r
}

// poll is one poll after the given time; an empty overview is an agent that does not answer.
func (r *relayRig) poll(after time.Duration, overview string) {
	r.now = r.now.Add(after)
	st := Status{Paired: true, Error: "no answer"}
	if overview != "" {
		st = Status{Paired: true, Online: true, Overview: json.RawMessage(overview)}
	}
	r.m.mu.Lock()
	r.m.status["s1"] = st
	r.m.mu.Unlock()
	r.m.watch([]store.Agent{{ID: "s1", Name: "web-1", AgentFP: "ab"}})
}

func (r *relayRig) want(msgs ...string) {
	r.t.Helper()
	var got []string
	for range 200 {
		r.mu.Lock()
		got = slices.Clone(r.got)
		r.mu.Unlock()
		if len(got) >= len(msgs) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond) // for one too many
	r.mu.Lock()
	defer r.mu.Unlock()
	if !slices.Equal(r.got, msgs) {
		r.t.Fatalf("sent %q, want %q", r.got, msgs)
	}
}

// start is a restart of the core: a new relay, and the alerts read from the file.
func (r *relayRig) start(path string) (al *alerts.Manager, stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	al = alerts.New(r.m.st, nil)
	al.Start(ctx, path)
	now, notify := r.m.relay.now, r.m.relay.notify
	r.m.relay = newRelay()
	r.m.relay.now, r.m.relay.notify = now, notify
	return al, func() {
		cancel()
		for alerts.Started() != nil { // the other tests have no history
			time.Sleep(time.Millisecond)
		}
	}
}

// saved waits until n alerts are in the file as sent: that comes just after the sending.
func (r *relayRig) saved(al *alerts.Manager, n int) {
	r.t.Helper()
	for range 1000 {
		if strings.Count(string(al.RelayState()), `"sent":true`) == n {
			al.Save() // or waits for the one under way
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	r.t.Fatalf("want %d alerts saved as sent: %s", n, al.RelayState())
}

func agentSays(uptime, firing string) string {
	return `{"gate":{"uptime":` + uptime + `},"containers":{"error":""},"alerts":` + firing + `}`
}

func TestAgentRestartKeepsItsAlerts(t *testing.T) {
	r := newRelayRig(t)
	r.poll(0, agentSays("90000", diskFull))
	r.want("web-1 firing: Disk is 91% full")
	r.poll(15*time.Second, agentSays("3", `[]`)) // just started: it has not looked yet
	r.poll(15*time.Second, agentSays("18", diskFull))
	r.want("web-1 firing: Disk is 91% full")
	r.poll(time.Hour, agentSays("3600", `[]`))
	r.want("web-1 firing: Disk is 91% full", "web-1 resolved: Resolved: Disk is 91% full")
}

func TestAgentAlertInsideCooldownIsAnnouncedLater(t *testing.T) {
	r := newRelayRig(t)
	r.poll(0, agentSays("90000", diskFull))
	r.poll(time.Minute, agentSays("90060", `[]`))
	r.want("web-1 firing: Disk is 91% full", "web-1 resolved: Resolved: Disk is 91% full")
	r.poll(time.Minute, agentSays("90120", diskFull))
	r.want("web-1 firing: Disk is 91% full", "web-1 resolved: Resolved: Disk is 91% full")
	r.poll(time.Hour, agentSays("93720", diskFull))
	r.want("web-1 firing: Disk is 91% full", "web-1 resolved: Resolved: Disk is 91% full", "web-1 firing: Disk is 91% full")
}

func TestAgentDockerErrorKeepsContainerAlerts(t *testing.T) {
	r := newRelayRig(t)
	r.poll(0, agentSays("90000", `[{"key":"ctr.web","message":"Container web is unhealthy"},{"key":"host.disk","message":"Disk is 91% full"}]`))
	r.poll(time.Minute, `{"gate":{"uptime":90060},"containers":{"error":"docker: timeout"},"alerts":[]}`)
	r.want("web-1 firing: Container web is unhealthy", "web-1 firing: Disk is 91% full",
		"web-1 resolved: Resolved: Disk is 91% full")
}

func TestAgentAlertsSurviveARestartOfTheCore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "alerts.json")
	r := newRelayRig(t)
	al, stop := r.start(path)
	r.poll(0, agentSays("90000", diskFull))
	r.poll(time.Minute, "")
	r.poll(10*time.Minute, "")
	want := []string{"web-1 firing: Disk is 91% full", "web-1 firing: web-1 has not answered for 10m0s: no answer"}
	r.want(want...)
	r.saved(al, 2)
	stop()

	al, stop = r.start(path)
	defer func() { stop() }()
	r.poll(time.Minute, "") // still down: known already, and not "answering again"
	r.want(want...)
	r.poll(time.Minute, agentSays("90720", diskFull))
	want = append(want, "web-1 resolved: web-1 is answering again")
	r.want(want...)

	ev := al.Events()
	if len(ev) != 3 || ev[2].Key != "s1/host.disk" || ev[1].Key != "s1/server.down" || ev[0].State != "resolved" {
		t.Fatalf("history: %+v", ev)
	}
	for _, e := range ev {
		if e.Server != "web-1" {
			t.Fatalf("no server name: %+v", e)
		}
	}

	r.m.watch(nil) // the server was removed: nothing of it stays
	if s := string(al.RelayState()); s != "{}" {
		t.Fatalf("state after the server was removed: %s", s)
	}
}

func TestDamagedRelayStateStartsEmpty(t *testing.T) {
	for _, bad := range []string{`null`, `7`, `{"s1":null}`, `{"s1":{"active":null,"told":null}}`} {
		path := filepath.Join(t.TempDir(), "alerts.json")
		if err := os.WriteFile(path, []byte(`{"tracker":{},"relay":`+bad+`}`), 0o600); err != nil {
			t.Fatal(err)
		}
		r := newRelayRig(t)
		al, stop := r.start(path)
		r.poll(0, agentSays("90000", diskFull))
		r.want("web-1 firing: Disk is 91% full")
		r.saved(al, 1)
		stop()
	}
}

func TestOverviewIsBounded(t *testing.T) {
	var many []alerts.Firing
	for i := range maxAgentAlerts * 2 {
		many = append(many, alerts.Firing{Key: "ctr." + strconv.Itoa(i)})
	}
	many[0].Key = strings.Repeat("k", maxAgentKey+1)
	b, _ := json.Marshal(map[string]any{"alerts": many})
	cond, unknown, cut := reported(b, nil, time.Minute)
	if _, long := cond[many[0].Key]; len(cond) != maxAgentAlerts || long || !cut {
		t.Fatalf("%d alerts taken, cut %v", len(cond), cut)
	}
	if unknown("host.disk") {
		t.Fatal("an overview without an uptime is not from an agent that just started")
	}
	if _, unknown, _ = reported([]byte(`{"alerts":`), nil, time.Minute); !unknown("host.disk") {
		t.Fatal("an unreadable overview says nothing about the alerts")
	}
}

// An older agent lists alerts from the same moment in a new order every time.
func TestMoreAlertsThanAreKept(t *testing.T) {
	r := newRelayRig(t)
	var list []alerts.Firing
	for i := range maxAgentAlerts + 60 {
		list = append(list, alerts.Firing{Key: "ctr." + strconv.Itoa(i), Message: strconv.Itoa(i) + " is down"})
	}
	poll := func() {
		rand.Shuffle(len(list), func(i, j int) { list[i], list[j] = list[j], list[i] })
		b, _ := json.Marshal(list)
		r.poll(15*time.Second, agentSays("90000", string(b)))
	}
	// count waits for as many messages, and looks at them.
	count := func(firing, resolved int) {
		t.Helper()
		var f, over int
		for range 400 {
			f, over = 0, 0
			r.mu.Lock()
			for _, g := range r.got {
				if strings.Contains(g, " firing: ") {
					f++
				} else {
					over++
				}
			}
			r.mu.Unlock()
			if f+over >= firing+resolved {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if f != firing || over != resolved {
			t.Fatalf("sent %d firing and %d resolved, want %d and %d", f, over, firing, resolved)
		}
	}
	for range 5 {
		poll()
	}
	count(maxAgentAlerts, 0)
	r.m.relay.mu.Lock()
	sent := r.m.relay.servers["s1"].Firing()[0].Key
	r.m.relay.mu.Unlock()
	list = slices.DeleteFunc(list, func(f alerts.Firing) bool { return f.Key == sent })
	poll() // one of those that were sent is over, which makes room for another
	poll()
	count(maxAgentAlerts+1, 1)
	r.m.relay.mu.Lock()
	defer r.m.relay.mu.Unlock()
	if n := len(r.m.relay.servers["s1"].Active); n != maxAgentAlerts {
		t.Fatalf("%d alerts kept", n)
	}
}

// Older agents start with no alerts, and with a CPU average that is too low for a while.
func TestAgentRestartKeepsHighCPU(t *testing.T) {
	r := newRelayRig(t)
	_ = r.m.st.Update(func(s *store.State) error { s.Alerts.ForMinutes = 10; return nil })
	const highCPU = `[{"key":"host.cpu","message":"CPU averaged 95%"}]`
	r.poll(0, agentSays("90000", highCPU))
	r.poll(10*time.Minute, agentSays("590", `[]`))
	r.poll(15*time.Second, agentSays("605", highCPU))
	r.want("web-1 firing: CPU averaged 95%")
	r.poll(time.Hour, agentSays("4205", `[]`))
	r.want("web-1 firing: CPU averaged 95%", "web-1 resolved: Resolved: CPU averaged 95%")
}

func TestAgentAlertsThatWaitedAreSentAfterTheRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "alerts.json")
	r := newRelayRig(t)
	deliver := r.m.relay.notify
	busy, hold := make(chan struct{}, 2), make(chan struct{})
	defer close(hold)
	r.m.relay.notify = func(context.Context, store.AlertSettings, string, alerts.Event) error {
		busy <- struct{}{}
		<-hold
		return context.Canceled
	}
	_, stop := r.start(path)
	two := agentSays("90000", `[{"key":"ctr.web","message":"web is down"},{"key":"host.disk","message":"Disk is 91% full"}]`)
	r.poll(0, two)
	<-busy
	stop()

	r.m.relay.notify = deliver
	al, stop := r.start(path)
	defer stop()
	r.poll(time.Minute, two)
	r.poll(time.Minute, two)
	r.want("web-1 firing: web is down", "web-1 firing: Disk is 91% full")
	r.saved(al, 2)
}

func TestAgentAlertFromBeforeThereWasAChannel(t *testing.T) {
	r := newRelayRig(t)
	hook := func(url string) {
		_ = r.m.st.Update(func(s *store.State) error { s.Alerts.WebhookURL = url; return nil })
	}
	hook("")
	r.poll(0, agentSays("90000", diskFull))
	r.poll(time.Minute, agentSays("90060", diskFull))
	r.want()
	hook("https://hooks.example.com/x")
	r.poll(time.Minute, agentSays("90120", diskFull))
	r.poll(time.Minute, agentSays("90180", `[]`))
	r.want("web-1 firing: Disk is 91% full", "web-1 resolved: Resolved: Disk is 91% full")
}
