package alerts

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"servergate/internal/docker"
	"servergate/internal/store"
)

// MaxEvents is how many events the history keeps.
const MaxEvents = 500

const (
	// stopLimit is how long after a stop from the gate a container may still be seen
	// running: Docker gives it 15 seconds, the gate waits 45 for Docker.
	stopLimit = 2 * time.Minute
	// startGrace is how long the mark of a stop outlives a start from the gate: the
	// container list being looked at may be from before the start.
	startGrace = 30 * time.Second
	// checkSettle is how long after a start a check may need before it can tell that an alert
	// from before the restart is over.
	checkSettle = 10 * time.Minute
)

// savedAlerts is alerts.json. It never holds settings, which have secrets.
type savedAlerts struct {
	Tracker Tracker             `json:"tracker"`
	Stops   map[string]stopMark `json:"stops,omitempty"`
	Relay   json.RawMessage     `json:"relay,omitempty"`
	Crashes json.RawMessage     `json:"crashes,omitempty"`
	Events  []Event             `json:"events,omitempty"` // oldest first
}

// started is the process's manager, for package fleet (see Started).
var started atomic.Pointer[Manager]

// Started returns the manager that Start was called on, nil before that and after its
// context ended. The core's relay of its agents' alerts keeps its state and history there.
func Started() *Manager { return started.Load() }

// Start loads what was firing, the history and the stops from path, and saves them there
// from now on. Call it before the first Evaluate. When ctx ends, waiting messages are
// given up.
func (m *Manager) Start(ctx context.Context, path string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.path, m.began = path, time.Now()
	m.out = NewSender(ctx, m.out.send)
	b, err := os.ReadFile(path)
	if err == nil {
		var s savedAlerts
		if err = json.Unmarshal(b, &s); err == nil {
			m.tracker, m.events, m.relay, m.crashes = s.Tracker, s.Events, s.Relay, s.Crashes
			if s.Stops != nil {
				m.stops = s.Stops
			}
		}
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Printf("alerts: cannot read the saved alerts, starting with none: %v", err)
	}
	started.Store(m)
	context.AfterFunc(ctx, func() { started.CompareAndSwap(m, nil) })
}

// Save writes the file if something changed since the last time.
func (m *Manager) Save() {
	m.saveMu.Lock() // the last to read the state is the last to write it
	defer m.saveMu.Unlock()
	m.mu.Lock()
	if !m.dirty || m.path == "" {
		m.mu.Unlock()
		return
	}
	b, err := json.Marshal(savedAlerts{m.tracker, m.stops, m.relay, m.crashes, m.events})
	m.dirty = false
	m.mu.Unlock()
	if err == nil {
		err = store.WriteFileAtomic(m.path, b, 0o600)
	}
	if err != nil {
		if !m.saveFailed { // tried again with every sample: say it once
			log.Printf("alerts: cannot save alerts: %v", err)
		}
		m.mu.Lock()
		m.dirty = true
		m.mu.Unlock()
	}
	m.saveFailed = err != nil
}

// record adds an event to the history. m.mu is held.
func (m *Manager) record(e Event) {
	m.events = append(m.events, e)
	if len(m.events) > MaxEvents {
		m.events = m.events[len(m.events)-MaxEvents:]
	}
	m.dirty = true
}

// finish compares what is wrong now with the last round, then saves and sends the news.
func (m *Manager) finish(now time.Time, a store.AlertSettings, cond map[string]string) {
	m.mu.Lock()
	if m.first.IsZero() {
		m.first = now
	}
	news, send := m.tracker.Step(now, time.Duration(a.CooldownMin)*time.Minute, cond, m.unknown(now, a))
	for _, e := range news {
		m.record(e)
	}
	m.mu.Unlock()
	m.Save()
	m.out.Use(a)
	for _, e := range send {
		m.out.Send(a, "", e, func(o Outcome) {
			m.mu.Lock()
			m.dirty = m.tracker.Answer(e.Key, e, o) || m.dirty
			m.mu.Unlock()
			m.Save()
		})
	}
}

// unknown tells which alerts this round could not check: those stay as they are.
func (m *Manager) unknown(now time.Time, a store.AlertSettings) func(key string) bool {
	window := time.Duration(max(a.ForMinutes, 1)) * time.Minute
	// Later than this, a missing average will not come: the collector keeps just under an
	// hour of samples, so there is none for the longest window.
	filling := now.Sub(m.began) < window+checkSettle
	noAvg := func(field int) bool {
		_, ok := m.col.HostAvg(field, window)
		return !ok && filling
	}
	// The first sample after a start, just before the first round, always says 0% CPU. The
	// average is too low until that sample has left it (samples count in whole seconds).
	lowCPU := now.Sub(m.first) <= window+time.Second
	return func(key string) bool {
		kind, _, _ := strings.Cut(key, ".")
		switch {
		case key == "host.cpu":
			return a.CPUPct > 0 && (lowCPU || noAvg(0))
		case key == "host.mem":
			return a.MemPct > 0 && noAvg(1)
		case key == "host.disk":
			return a.DiskPct > 0 && m.col.Latest().DiskTotal == 0
		case kind == "ctr":
			return a.ContainerDown && m.listErr != nil
		case kind == "cert":
			return false
		}
		return now.Sub(m.began) < checkSettle // a check that has to watch for a while first
	}
}

// Relayed records what the core found out about its agents: events for the history, and
// the relay's own state, handed back by RelayState after a restart. Save writes it.
func (m *Manager) Relayed(state json.RawMessage, news []Event) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.relay, m.dirty = state, true
	for _, e := range news {
		m.record(e)
	}
}

func (m *Manager) RelayState() json.RawMessage {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.relay
}

// NewSender returns a sender that stops when the manager's does.
func (m *Manager) NewSender(send func(ctx context.Context, a store.AlertSettings, host string, e Event) error) *Sender {
	return NewSender(m.out.ctx, send)
}

// ---- containers stopped from the gate ---------------------------------------------------

// stopMark marks a container that was stopped or restarted from the gate: that it goes down
// is not an incident.
type stopMark struct {
	At   time.Time `json:"at"`
	ID   string    `json:"id,omitempty"`  // the container, once it is known to have stopped
	Down time.Time `json:"down,omitzero"` // when Docker said so; zero if it was only seen
	End  time.Time `json:"end,omitzero"`  // it was started again: from then on a stop is a crash
}

// ExpectStop marks a container as deliberately stopped so it does not page anyone. The
// mark holds until the container runs again, also after a restart of the gate.
func (m *Manager) ExpectStop(name string) {
	m.mu.Lock()
	m.stops[name] = stopMark{At: time.Now()}
	m.dirty = true
	m.mu.Unlock()
	m.Save()
}

// Stopped notes that the stop which ExpectStop announced is done: a container that runs
// after this was started again, also when that was not done from the gate.
func (m *Manager) Stopped(name, id string) {
	m.mu.Lock()
	if s, ok := m.stops[name]; ok {
		s.ID, s.Down = id, time.Now()
		m.stops[name] = s
		m.dirty = true
	}
	m.mu.Unlock()
	m.Save()
}

// ExpectRunning ends the mark of ExpectStop: the container was started again, or should
// have been, so a crash right after that is not taken for the stop.
func (m *Manager) ExpectRunning(name string) {
	m.mu.Lock()
	if s, ok := m.stops[name]; ok {
		s.End = time.Now().Add(startGrace)
		m.stops[name] = s
		m.dirty = true
	}
	m.mu.Unlock()
	m.Save()
}

// checkStop keeps the mark of c up to date with what is seen of it: a mark that is left
// while c is down means that this is no incident. m.mu is held.
func (m *Manager) checkStop(c docker.Container, now time.Time) {
	s, ok := m.stops[c.Name()]
	if !ok {
		return
	}
	up := c.State == "running" || c.State == "restarting"
	down := c.State == "exited" || c.State == "dead"
	stale := now.Sub(s.Down) <= startGrace // the list may be from before the stop was done
	switch {
	case !s.End.IsZero() && now.After(s.End),
		up && s.ID != "" && !stale,         // was down, and runs again
		up && now.Sub(s.At) > stopLimit,    // never went down
		down && s.ID != "" && s.ID != c.ID: // another container with that name
		delete(m.stops, c.Name())
		m.dirty = true
	case down && s.ID == "":
		s.ID = c.ID
		m.stops[c.Name()] = s
		m.dirty = true
	}
}

// forgetStops drops the marks of containers that are gone. m.mu is held.
func (m *Manager) forgetStops(list []docker.Container, now time.Time) {
	if len(m.stops) == 0 {
		return
	}
	here := map[string]bool{}
	for _, c := range list {
		here[c.Name()] = true
	}
	for name, s := range m.stops {
		if !here[name] && (s.ID != "" || now.Sub(s.At) > stopLimit) {
			delete(m.stops, name)
			m.dirty = true
		}
	}
}
