package uptime

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"log"
	"math"
	"os"
	"time"

	"servergate/internal/store"
)

// Results are kept as sums in two fixed rings, so a check costs the same memory after a
// minute and after a year: 24 hours in slots of 10 minutes, and 30 days (UTC).
const (
	slotLen  = 600
	slots    = 24 * 3600 / slotLen
	dayLen   = 24 * 3600
	days     = 30
	barSlots = 3 // slots in one bar of the panel: half an hour
	bars     = slots / barSlots
)

// slot adds up what the tries of one stretch of time found. OK and Fail are seconds:
// a site that is failing is tried more often, and counting tries would exaggerate it.
type slot struct {
	At   uint32 // unix time / length of the slot; which one this is
	OK   uint32
	Fail uint32
	N    uint32 // good answers, and
	Ms   uint32 // their total time
}

type history struct {
	recent [slots]slot
	daily  [days]slot
}

func (h *history) add(at time.Time, secs uint32, ok bool, took time.Duration) {
	for _, s := range []*slot{
		pick(h.recent[:], at.Unix()/slotLen), pick(h.daily[:], at.Unix()/dayLen),
	} {
		if !ok {
			s.Fail += secs
			continue
		}
		s.OK += secs
		if took > 0 { // not for time added without a try
			s.N++
			s.Ms += uint32(took.Milliseconds())
		}
	}
}

// pick returns the ring's slot for this stretch, emptied when it still held an old one.
func pick(ring []slot, at int64) *slot {
	s := &ring[at%int64(len(ring))]
	if s.At != uint32(at) {
		*s = slot{At: uint32(at)}
	}
	return s
}

// sum adds up the slots from (inclusive) to to (inclusive).
func sum(ring []slot, from, to int64) slot {
	var out slot
	for _, s := range ring {
		if int64(s.At) >= from && int64(s.At) <= to {
			out.OK, out.Fail, out.N, out.Ms = out.OK+s.OK, out.Fail+s.Fail, out.N+s.N, out.Ms+s.Ms
		}
	}
	return out
}

// pct is the share of time that was up, or -1 when nothing was measured. It is rounded
// down, so only a time without any failure is 100.
func (s slot) pct() float64 {
	if s.OK+s.Fail == 0 {
		return -1
	}
	return math.Floor(1e5*float64(s.OK)/float64(s.OK+s.Fail)) / 1e3
}

// ---- the file ------------------------------------------------------------------------

// record is what the file holds of one check: its history, and what was already told,
// so that a restart neither repeats an alert nor forgets to say that a site is back.
type record struct {
	Target  string      `json:"target"`
	Recent  [][5]uint32 `json:"recent,omitempty"`
	Daily   [][5]uint32 `json:"daily,omitempty"`
	Gone    bool        `json:"gone,omitempty"`
	Checked time.Time   `json:"checked,omitzero"`
	Status  int         `json:"status,omitempty"`
	Ms      int64       `json:"ms,omitempty"`
	Reason  string      `json:"reason,omitempty"`
	CertEnd time.Time   `json:"certEnd,omitzero"`
	CertFor time.Time   `json:"certFor,omitzero"`
	Down    notice      `json:"down"`
	Cert    notice      `json:"cert"`
}

type file struct {
	Version int               `json:"version"`
	Offline notice            `json:"offline"`
	Checks  map[string]record `json:"checks"`
}

func pack(ring []slot) [][5]uint32 {
	var out [][5]uint32
	for _, s := range ring {
		if s.OK+s.Fail > 0 {
			out = append(out, [5]uint32{s.At, s.OK, s.Fail, s.N, s.Ms})
		}
	}
	return out
}

func unpack(ring []slot, list [][5]uint32) {
	for _, v := range list {
		s := &ring[int(v[0])%len(ring)]
		if v[0] >= s.At {
			*s = slot{v[0], v[1], v[2], v[3], v[4]}
		}
	}
}

func (m *Manager) save() {
	m.mu.Lock()
	m.dirty, m.saved = false, m.now()
	f := file{Version: 1, Offline: m.offline.saved(), Checks: map[string]record{}}
	for id, c := range m.checks {
		f.Checks[id] = c.record()
	}
	m.mu.Unlock()
	if m.path == "" {
		return
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	err := json.NewEncoder(zw).Encode(f)
	if cerr := zw.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = store.WriteFileAtomic(m.path, buf.Bytes(), 0o600)
	}
	if err != nil {
		log.Printf("uptime: save: %v", err)
	}
}

// load reads the file. A missing or damaged one only costs the history.
func (m *Manager) load() {
	if m.path == "" {
		return
	}
	b, err := os.ReadFile(m.path)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	var f file
	if err == nil {
		var zr *gzip.Reader
		if zr, err = gzip.NewReader(bytes.NewReader(b)); err == nil {
			err = json.NewDecoder(io.LimitReader(zr, 32<<20)).Decode(&f)
		}
	}
	if err != nil {
		log.Printf("uptime: starting without history: %v", err)
		return
	}
	m.mu.Lock()
	m.offline, m.old = f.Offline, f.Checks
	m.mu.Unlock()
}
