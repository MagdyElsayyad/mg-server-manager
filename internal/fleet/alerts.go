package fleet

// The core watches every agent. Each agent finds its own problems (CPU, memory,
// disk, containers, certificates) using the core's thresholds, which the core pushes
// to it without any webhook or email so the agent never sends anything itself. The
// core reads what is firing from the overview it polls anyway and sends it through
// its own channels, along with "this server stopped answering", which an agent
// cannot report about itself.

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"servergate/internal/alerts"
	"servergate/internal/config"
	"servergate/internal/store"
)

const (
	downKey = "server.down"
	// agentSettle is how long after its start an agent may still report no alerts because
	// it has not looked yet: its first check comes one sample after the start. An agent
	// that saves its alerts knows at once, but an older one starts with none.
	agentSettle = config.MaxSampleInterval + time.Minute
	// An overview comes from another machine: what is kept of it is bounded.
	maxAgentAlerts = 200
	maxAgentKey    = 300
)

type remote struct {
	alerts.Tracker
	downSince time.Time
	cut       bool // it reports more alerts than are kept
}

type relay struct {
	mu      sync.Mutex
	servers map[string]*remote
	pushed  map[string]string // server id -> agent version and thresholds last pushed to it
	notify  func(ctx context.Context, a store.AlertSettings, host string, e alerts.Event) error
	now     func() time.Time
	out     *alerts.Sender
	log     *alerts.Manager // keeps the state and the history; nil until it was started
}

func newRelay() *relay {
	r := &relay{servers: map[string]*remote{}, pushed: map[string]string{}, notify: alerts.NotifyAs, now: time.Now}
	r.out = alerts.NewSender(context.Background(), r.send)
	return r
}

func (r *relay) send(ctx context.Context, a store.AlertSettings, host string, e alerts.Event) error {
	return r.notify(ctx, a, host, e)
}

// attach picks up what was firing before a restart, once. r.mu is held.
func (r *relay) attach() {
	if r.log != nil {
		return
	}
	if r.log = alerts.Started(); r.log == nil {
		return
	}
	r.out = r.log.NewSender(r.send)
	if b := r.log.RelayState(); b != nil {
		saved := map[string]*remote{}
		if err := json.Unmarshal(b, &saved); err != nil {
			log.Printf("alerts: cannot read the saved alerts of the agents, starting with none: %v", err)
			return
		}
		if saved != nil { // it is after a "null"
			r.servers = saved
		}
	}
}

// record hands the state and the news to the history. r.mu is held; save comes after.
func (r *relay) record(news []alerts.Event) {
	if r.log == nil {
		return
	}
	b, err := json.Marshal(r.servers)
	if err != nil {
		log.Printf("alerts: %v", err)
		return
	}
	r.log.Relayed(b, news)
}

func (r *relay) save() {
	r.mu.Lock()
	l := r.log
	r.mu.Unlock()
	if l != nil {
		l.Save()
	}
}

// answer notes what became of the start of an alert (see Tracker.Answer).
func (r *relay) answer(id, key string, e alerts.Event, o alerts.Outcome) {
	r.mu.Lock()
	if s := r.servers[id]; s != nil && s.Answer(key, e, o) {
		r.record(nil)
	}
	r.mu.Unlock()
	r.save()
}

func (r *relay) repush(id string) {
	r.mu.Lock()
	delete(r.pushed, id)
	r.mu.Unlock()
}

// pushAlerts gives an agent the core's thresholds when it does not have them yet. An
// agent that was updated since gets them again: the older version dropped the settings it
// did not know, so the new one starts without them.
func (m *Manager) pushAlerts(ctx context.Context, a store.Agent, version string) {
	body, _ := json.Marshal(alerts.Thresholds(m.st.Snapshot().Alerts))
	want := version + "\n" + string(body)
	m.relay.mu.Lock()
	have := m.relay.pushed[a.ID]
	m.relay.mu.Unlock()
	if have == want {
		return
	}
	if _, err := m.do(ctx, a, "PUT", "/node/alerts/settings", body); err != nil {
		log.Printf("fleet: alert settings for %s: %v", a.Name, err)
		return
	}
	m.relay.mu.Lock()
	m.relay.pushed[a.ID] = want
	m.relay.mu.Unlock()
}

// watch compares what each agent reports with the last poll and sends what changed.
func (m *Manager) watch(servers []store.Agent) {
	settings := m.st.Snapshot().Alerts
	window := time.Duration(max(settings.ForMinutes, 1)) * time.Minute
	cooldown := time.Duration(settings.CooldownMin) * time.Minute
	r := m.relay
	now := r.now()
	type outgoing struct {
		id, key, host string
		e             alerts.Event
	}
	var send []outgoing
	var news []alerts.Event

	r.mu.Lock()
	r.attach()
	changed := false
	keep := map[string]bool{}
	for _, a := range servers {
		st := m.Status(a.ID)
		if !st.Paired {
			// Never linked: the Servers page already says what is wrong. Or its settings
			// were changed during this poll: the next one knows more.
			keep[a.ID] = a.AgentFP != ""
			continue
		}
		keep[a.ID] = true
		s := r.servers[a.ID]
		if s == nil {
			s = &remote{}
			r.servers[a.ID] = s
		}
		var cond map[string]string
		// While the agent does not answer, what it found before is unknown: keep it.
		unknown := func(string) bool { return true }
		if st.Online {
			s.downSince = time.Time{}
			var cut bool
			cond, unknown, cut = reported(st.Overview, s.Active, window)
			if cut && !s.cut {
				log.Printf("alerts: %s has more than %d alerts: the others wait until some of these are over", a.Name, maxAgentAlerts)
			}
			s.cut = cut
		} else {
			if s.downSince.IsZero() {
				s.downSince = now
			}
			if d := now.Sub(s.downSince); d >= window {
				cond = map[string]string{downKey: fmt.Sprintf("%s has not answered for %s: %s", a.Name, d.Round(time.Minute), st.Error)}
			}
		}

		started, told := s.Step(now, cooldown, cond, unknown)
		// The same event for the history and the channels: which server, and a plain text.
		name := func(e alerts.Event) alerts.Event {
			if e.Key == downKey && e.State == "resolved" {
				e.Message = a.Name + " is answering again"
			}
			e.Key, e.Server = a.ID+"/"+e.Key, a.Name
			return e
		}
		for _, e := range started {
			news = append(news, name(e))
		}
		for _, e := range told {
			send = append(send, outgoing{a.ID, e.Key, a.Name, name(e)})
		}
	}
	for id := range r.servers {
		if !keep[id] {
			delete(r.servers, id)
			changed = true
		}
	}
	if changed || len(news) > 0 {
		r.record(news)
	}
	out := r.out
	r.mu.Unlock()

	r.save()
	out.Use(settings)
	for _, x := range send {
		out.Send(settings, x.host, x.e, func(o alerts.Outcome) { r.answer(x.id, x.key, x.e, o) })
	}
}

// reported reads the alerts in an agent's overview, and tells which of those missing from
// it the agent cannot know about right now. active is what is known of it already: that
// comes first, and cut says that there was no room for all of the new ones.
func reported(overview json.RawMessage, active map[string]alerts.Active, window time.Duration) (cond map[string]string, unknown func(key string) bool, cut bool) {
	var ov struct {
		Gate struct {
			Uptime *float64 `json:"uptime"`
		} `json:"gate"`
		Containers struct {
			Error string `json:"error"`
		} `json:"containers"`
		Alerts []alerts.Firing `json:"alerts"`
	}
	err := json.Unmarshal(overview, &ov)
	cond = map[string]string{}
	for _, f := range ov.Alerts {
		if _, on := active[f.Key]; on {
			cond[f.Key] = f.Message
		}
	}
	room := maxAgentAlerts - len(active)
	for _, f := range ov.Alerts {
		if _, have := cond[f.Key]; have || len(f.Key) > maxAgentKey {
			continue
		}
		if room <= 0 {
			cut = true
			break
		}
		cond[f.Key] = f.Message
		room--
	}
	younger := func(d time.Duration) bool { return ov.Gate.Uptime != nil && *ov.Gate.Uptime < d.Seconds() }
	fresh := younger(agentSettle)
	return cond, func(key string) bool {
		switch {
		case key == downKey:
			return false // it just answered
		case strings.HasPrefix(key, "ctr."):
			return err != nil || fresh || ov.Containers.Error != ""
		case key == "host.cpu":
			// An older agent's average is too low until its first sample, 0%, has left it.
			return err != nil || younger(window+agentSettle)
		}
		return err != nil || fresh
	}, cut
}
