package alerts

import (
	"bytes"
	"encoding/json"
	"log"
	"slices"
	"strings"
	"time"

	"servergate/internal/metrics"
	"servergate/internal/pm2"
)

// Counting restarts starts over with the gate, but an open alert must not: without its
// restarts it would look over at the first sample, while the app still crashes. So what
// an open alert is about is kept in alerts.json, next to the alert.

type savedCrashes struct {
	Ctrs []savedCtr `json:"ctrs,omitempty"`
	Apps []savedApp `json:"apps,omitempty"`
}

type savedCtr struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Msg   string `json:"msg,omitempty"`
	Loop  bool   `json:"loop,omitempty"`
	OOM   bool   `json:"oom,omitempty"`
	Limit int64  `json:"limit,omitempty"`
}

type savedApp struct {
	Daemon pm2.Daemon      `json:"daemon"`
	Proc   metrics.PM2Proc `json:"proc"`
	Cmds   []uint64        `json:"cmds,omitempty"`
	Name   string          `json:"name,omitempty"`
	Key    string          `json:"key"`
	Msg    string          `json:"msg"`
	Seen   time.Time       `json:"seen,omitzero"`
	Gone   time.Time       `json:"gone,omitzero"`
	GaveUp bool            `json:"gaveUp,omitempty"`
}

// save returns what the open alerts are about, nil without any. It changes only when an
// alert opens or closes, or its app restarts: not with every sample.
func (w *crashWatch) save() json.RawMessage {
	var s savedCrashes
	for id, c := range w.ctrs {
		if c.r.msg != "" || !c.oom.IsZero() {
			s.Ctrs = append(s.Ctrs, savedCtr{id, c.name, c.r.msg, c.loop, !c.oom.IsZero(), c.limit})
		}
	}
	slices.SortFunc(s.Ctrs, func(a, b savedCtr) int { return strings.Compare(a.ID, b.ID) })
	for _, a := range w.apps {
		if a.r.msg == "" {
			continue
		}
		seen := a.seen
		if a.gone.IsZero() {
			seen = a.r.last // a.seen moves with every sample
		}
		s.Apps = append(s.Apps, savedApp{a.daemon, a.proc, a.cmds, a.name, a.key, a.r.msg, seen, a.gone, a.gaveUp})
	}
	if len(s.Ctrs)+len(s.Apps) == 0 {
		return nil
	}
	b, _ := json.Marshal(s)
	return b
}

// restore takes over the alerts that were open before a restart. What happened meanwhile
// is unknown, so their quiet time starts now.
func (w *crashWatch) restore(b json.RawMessage, now time.Time) {
	var s savedCrashes
	if len(b) == 0 {
		return
	}
	if err := json.Unmarshal(b, &s); err != nil {
		log.Printf("alerts: cannot read the saved crash alerts: %v", err)
		return
	}
	w.ctrs = map[string]*ctrCrash{}
	for _, x := range s.Ctrs {
		c := &ctrCrash{name: x.Name, count: -1, loop: x.Loop, limit: x.Limit, r: restarts{last: now, msg: x.Msg}}
		if x.OOM {
			c.oom = now
		}
		w.ctrs[x.ID] = c
	}
	for _, x := range s.Apps {
		w.apps = append(w.apps, &pm2App{daemon: x.Daemon, proc: x.Proc, cmds: x.Cmds, name: x.Name, key: x.Key,
			born: x.Seen, seen: x.Seen, gone: x.Gone, gaveUp: x.GaveUp, looks: 2, r: restarts{last: now, msg: x.Msg}})
	}
	w.restored = len(s.Apps) > 0
}

// checkCrashes adds the apps that crash and come back to cond.
func (m *Manager) checkCrashes(on bool, now time.Time, cond map[string]string) {
	if m.crash.list == nil {
		return
	}
	m.mu.Lock()
	saved := m.crashes
	m.mu.Unlock()
	if !m.crash.began {
		m.crash.began = true
		m.crash.restore(saved, now)
	}
	m.crash.check(on, now, cond)
	if b := m.crash.save(); !bytes.Equal(b, saved) {
		m.mu.Lock()
		m.crashes, m.dirty = b, true // written by finish, together with the alerts
		m.mu.Unlock()
	}
}
