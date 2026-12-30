package uptime

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"servergate/internal/auth"
	"servergate/internal/store"
)

// InputError is a mistake in what was asked for, in words for the panel.
type InputError struct{ Msg string }

func (e *InputError) Error() string { return e.Msg }

// ErrNotFound is a check that is not there (any more).
var ErrNotFound = errors.New("this check does not exist any more")

func bad(format string, a ...any) error { return &InputError{fmt.Sprintf(format, a...)} }

// Input is what the panel sends for one check. A nil field stays as it is.
type Input struct {
	URL    *string `json:"url"`  // an address typed by hand
	Path   *string `json:"path"` // a watched domain keeps its host
	Expect *int    `json:"expect"`
	Mute   *bool   `json:"mute"`
	Off    *bool   `json:"off"`
}

func (in Input) apply(c *store.UptimeCheck) error {
	if in.URL != nil && c.Kind == KindURL {
		u, err := CheckURL(*in.URL)
		if err != nil {
			return bad("%s", err)
		}
		c.URL = u
	}
	if in.Path != nil && c.Kind != KindURL {
		p, err := CheckPath(*in.Path)
		if err != nil {
			return bad("%s", err)
		}
		c.URL = strings.TrimSuffix(c.URL, pathOf(c.URL)) + p
	}
	if in.Expect != nil {
		if err := checkExpect(*in.Expect); err != nil {
			return bad("%s", err)
		}
		c.Expect = *in.Expect
	}
	if in.Mute != nil {
		c.Mute = *in.Mute
	}
	if in.Off != nil {
		c.Off = *in.Off
	}
	return nil
}

// update changes the saved checks and takes the change over at once.
func (m *Manager) update(fn func([]store.UptimeCheck) ([]store.UptimeCheck, error)) error {
	err := m.st.Update(func(s *store.State) error {
		var list []store.UptimeCheck
		if s.Uptime != nil {
			list = s.Uptime.Checks
		}
		before := len(list)
		list, err := fn(list)
		if err != nil {
			return err
		}
		// A restored backup may hold more: then removing one must still work.
		if len(list) > max(MaxChecks, before) {
			return bad("the core checks at most %d addresses", MaxChecks)
		}
		s.Uptime = &store.UptimeSettings{Checks: list}
		return nil
	})
	if err != nil {
		return err
	}
	m.reload()
	return nil
}

func sameURL(list []store.UptimeCheck, u, but string) bool {
	return slices.ContainsFunc(list, func(c store.UptimeCheck) bool { return c.ID != but && target(c.URL) == target(u) })
}

// Add watches an address typed by hand.
func (m *Manager) Add(in Input) error {
	c := store.UptimeCheck{ID: auth.RandomToken(9), Kind: KindURL, Created: m.now()}
	if in.URL == nil {
		return bad("enter the address to check")
	}
	if err := in.apply(&c); err != nil {
		return err
	}
	return m.change(func(list []store.UptimeCheck) ([]store.UptimeCheck, error) {
		if sameURL(list, c.URL, "") {
			return nil, bad("this address is checked already")
		}
		return append(list, c), nil
	})
}

// change is update followed by a round, so the panel soon shows a first result.
func (m *Manager) change(fn func([]store.UptimeCheck) ([]store.UptimeCheck, error)) error {
	err := m.update(fn)
	if err == nil {
		m.Kick()
	}
	return err
}

// Pick is a name on a server, chosen from the candidates.
type Pick struct {
	Server string `json:"server"`
	Name   string `json:"name"`
}

// Watch starts checking names the servers serve.
func (m *Manager) Watch(ctx context.Context, picks []Pick) error {
	if len(picks) == 0 {
		return bad("choose at least one name")
	}
	if len(picks) > MaxChecks {
		return bad("the core checks at most %d addresses: choose the ones that matter", MaxChecks)
	}
	servers := map[string]bool{}
	for _, p := range picks {
		if m.serverName(p.Server) == "" {
			return bad("this server does not exist any more")
		}
		servers[p.Server] = true
	}
	m.readAll(ctx, servers, namesEvery)
	var add []store.UptimeCheck
	m.mu.Lock()
	for _, p := range picks {
		n, ok := m.lookup(p.Server, p.Name)
		if !ok {
			where := m.nameOf(p.Server)
			m.mu.Unlock()
			return bad("%q is not served by %s any more", p.Name, where)
		}
		add = append(add, store.UptimeCheck{ID: auth.RandomToken(9), Kind: n.Kind, Server: p.Server,
			URL: scheme(n.HTTPS) + n.Name + "/", Created: m.now()})
	}
	m.mu.Unlock()
	return m.change(func(list []store.UptimeCheck) ([]store.UptimeCheck, error) {
		for _, c := range add {
			if !sameURL(list, c.URL, "") {
				list = append(list, c)
			}
		}
		return list, nil
	})
}

// Edit changes one check.
func (m *Manager) Edit(id string, in Input) error {
	return m.change(func(list []store.UptimeCheck) ([]store.UptimeCheck, error) {
		i := slices.IndexFunc(list, func(c store.UptimeCheck) bool { return c.ID == id })
		if i < 0 {
			return nil, ErrNotFound
		}
		if err := in.apply(&list[i]); err != nil {
			return nil, err
		}
		if sameURL(list, list[i].URL, id) {
			return nil, bad("this address is checked already")
		}
		return list, nil
	})
}

// Remove stops checking an address and forgets its history.
func (m *Manager) Remove(id string) error {
	return m.change(func(list []store.UptimeCheck) ([]store.UptimeCheck, error) {
		i := slices.IndexFunc(list, func(c store.UptimeCheck) bool { return c.ID == id })
		if i < 0 {
			return nil, ErrNotFound
		}
		return slices.Delete(list, i, i+1), nil
	})
}

// ---- what the panel shows ----------------------------------------------------------------

// View is one check with its state.
type View struct {
	ID         string `json:"id"`
	Kind       string `json:"kind"`
	Server     string `json:"server,omitempty"`
	ServerName string `json:"serverName,omitempty"`
	Name       string `json:"name"`
	URL        string `json:"url"`
	Path       string `json:"path"`
	Expect     int    `json:"expect"`
	Mute       bool   `json:"mute"`
	Off        bool   `json:"off"`

	State    string    `json:"state"` // up | down | failing | waiting | unknown | gone | off
	Since    time.Time `json:"since,omitzero"`
	Fails    int       `json:"fails,omitempty"`
	Reason   string    `json:"reason,omitempty"`
	Status   int       `json:"status,omitempty"`
	Ms       int64     `json:"ms"`
	Checked  time.Time `json:"checked,omitzero"`
	CertEnd  time.Time `json:"certEnd,omitzero"`
	CertSoon bool      `json:"certSoon,omitempty"`

	// Shares of time in percent; -1 where nothing was measured.
	Day   float64   `json:"day"`
	Month float64   `json:"month"`
	AvgMs int64     `json:"avgMs"`
	Bars  []float64 `json:"bars"` // the last 24 hours in half hours, oldest first
	Days  []float64 `json:"days"` // the last 30 days (UTC), oldest first
}

// Status is everything the Uptime page shows.
type Status struct {
	Checks    []View    `json:"checks"`
	Offline   time.Time `json:"offline,omitzero"` // since when the core has no network
	BarsStart int64     `json:"barsStart"`        // unix time of the first bar
	BarSecs   int       `json:"barSecs"`
	Max       int       `json:"max"`
}

func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	lastSlot, today := now.Unix()/slotLen, now.Unix()/dayLen
	first := lastSlot - slots + 1
	out := Status{Checks: []View{}, BarsStart: first * slotLen, BarSecs: barSlots * slotLen, Max: MaxChecks}
	if m.offline.Open {
		out.Offline = m.offline.Since
	}
	for _, c := range m.checks {
		certSoon, _ := m.certSoon(c, now)
		v := View{ID: c.ID, Kind: c.Kind, Name: label(c.URL), URL: c.URL, Path: pathOf(c.URL), Expect: c.Expect, Mute: c.Mute, Off: c.Off,
			State: m.state(c), Fails: c.fails, Reason: c.reason, Status: c.status, Ms: c.took.Milliseconds(), Checked: c.checked,
			CertEnd: c.certEnd, CertSoon: certSoon}
		if c.Kind != KindURL {
			v.Server, v.ServerName = c.Server, m.nameOf(c.Server)
		}
		if c.down.Open {
			v.Since = c.down.Since
		}
		day := sum(c.hist.recent[:], first, lastSlot)
		v.Day, v.Month = day.pct(), sum(c.hist.daily[:], today-days+1, today).pct()
		if day.N > 0 {
			v.AvgMs = int64(day.Ms / day.N)
		}
		for i := range int64(bars) {
			v.Bars = append(v.Bars, sum(c.hist.recent[:], first+i*barSlots, first+(i+1)*barSlots-1).pct())
		}
		for i := range int64(days) {
			v.Days = append(v.Days, sum(c.hist.daily[:], today-days+1+i, today-days+1+i).pct())
		}
		out.Checks = append(out.Checks, v)
	}
	slices.SortFunc(out.Checks, func(a, b View) int { return strings.Compare(a.Name+a.ID, b.Name+b.ID) })
	return out
}

func (m *Manager) state(c *check) string {
	switch {
	case c.Off:
		return "off"
	case c.gone:
		return "gone"
	case c.down.Open:
		return "down"
	case m.offline.Open:
		return "unknown"
	case c.checked.IsZero():
		return "waiting"
	case c.reason != "":
		return "failing"
	}
	return "up"
}
