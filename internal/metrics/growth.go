package metrics

import (
	"cmp"
	"time"

	"servergate/internal/docker"
)

// Memory that keeps growing. Each container keeps the lowest memory of every hour for a
// week: what it holds between two garbage collections or busy moments. When that floor
// rises for more than a day, the container is worth a look. Why it grows (a leak, a cache
// without a limit) is not something these numbers can tell.

const (
	lowCap = 7 * 24 // hours kept

	// The last 30 hours are compared as five blocks of six, so the first and the last cover
	// the same time of day: a load that comes back every day does not count as growth.
	growBlock  = 6
	growBlocks = 5
	growWindow = growBlock * growBlocks
	growSeen   = growBlock / 2 // hours a block needs data for
	growSkip   = 2             // hours left out at the start: a program holds little until it is ready

	growBytes = 100 << 20 // the least growth from one day to the next that counts, and
	growShare = 0.20      // its share of what the container held before
	growKeep  = 0.25      // a container already growing needs only this part of both

	growEvery  = 5 * time.Minute
	growForget = 2 * time.Hour // an older answer does not count as already growing
)

// memLow is a container's hourly low points since it last started.
type memLow struct {
	ID  string   `json:"id"`
	CPU uint64   `json:"cpu"` // CPU time used so far: starts over when the container restarts
	End int64    `json:"end"` // hour of the last value, counted from 1970
	V   []uint64 `json:"v"`   // bytes, one per hour, oldest first; 0 for an hour without samples
}

// ownMem is a container's memory without what the kernel gives back when memory is needed:
// a program that reads many files would otherwise seem to grow. docker stats, and so the
// charts, leave out only the part of the file cache that was not used lately.
func ownMem(st *docker.Stats) uint64 {
	m, s := st.MemUsed(), st.MemoryStats.Stats
	if cache := cmp.Or(s["total_active_file"], s["active_file"]) + s["slab_reclaimable"]; cache < m {
		return m - cache
	}
	return m
}

// add takes one sample. It reports whether the container was started or created anew since
// the last one, which drops what was kept: memory starts over then.
func (l *memLow) add(id string, cpu uint64, t int64, mem uint64) (restarted bool) {
	if mem == 0 {
		return false // the container stopped while Docker was asked
	}
	hour := t / 3600
	gap := hour - l.End
	// A clock set back by a moment is no reason to start over; one set back further is.
	if len(l.V) == 0 || id != l.ID || cpu < l.CPU || gap < -1 || gap >= lowCap {
		restarted = l.ID != ""
		*l = memLow{ID: id, End: hour, V: []uint64{mem}}
	} else if gap <= 0 {
		if v := &l.V[len(l.V)-1]; *v == 0 || mem < *v {
			*v = mem
		}
	} else {
		for range gap - 1 {
			l.V = append(l.V, 0)
		}
		l.V = lastHours(append(l.V, mem))
		l.End = hour
	}
	l.CPU = cpu
	return restarted
}

func lastHours(v []uint64) []uint64 {
	if len(v) > lowCap {
		v = v[:copy(v, v[len(v)-lowCap:])]
	}
	return v
}

// complete returns the low points up to the last full hour before now.
func (l *memLow) complete(now int64) []uint64 {
	gap := now/3600 - l.End
	if len(l.V) == 0 || gap >= lowCap {
		return nil
	}
	if gap <= 0 {
		return l.V[:len(l.V)-1]
	}
	return append(append([]uint64(nil), l.V...), make([]uint64, gap-1)...)
}

// MemGrowth says how a container's memory grew.
type MemGrowth struct {
	From    uint64  `json:"from"` // bytes
	To      uint64  `json:"to"`
	Hours   float64 `json:"hours"` // between From and To
	PerHour float64 `json:"perHour"`
	// The container's own memory limit, and the hours until it is reached at this rate.
	// Both are left out for a container without one.
	Limit   uint64   `json:"limit,omitempty"`
	LimitIn *float64 `json:"limitIn,omitempty"`

	age int    // full hours since To
	max uint64 // the limit in the last sample: the host's memory for a container without one
}

// grew reports whether going from a to b is growth that counts; part scales what that takes.
func grew(a, b uint64, part float64) bool {
	return b > a && float64(b-a) >= part*growBytes && float64(b-a) >= part*growShare*float64(a)
}

// floor returns the lowest value that is not 0, where it is, and how many there are.
func floor(v []uint64) (low uint64, at, n int) {
	for i, x := range v {
		if x == 0 {
			continue
		}
		if n++; low == 0 || x < low {
			low, at = x, i
		}
	}
	return low, at, n
}

// findGrowth looks for a steady rise in a container's hourly low points, oldest first.
// growing says it found one the last time. Then less is asked, so that a quiet night does
// not end what goes on the next morning.
func findGrowth(low []uint64, growing bool) (g MemGrowth, ok bool) {
	start := len(low) - growWindow
	if start < growSkip {
		return g, false
	}
	win := low[start:]
	var f [growBlocks]uint64 // the floor of each block
	from := 0
	for i := range f {
		v, at, n := floor(win[i*growBlock:][:growBlock])
		if n < growSeen {
			return g, false
		}
		if f[i] = v; i == 0 {
			from = at
		}
	}
	const recent = 2
	now, at, n := floor(win[growWindow-recent:])
	if n == 0 {
		return g, false
	}
	first, last := f[0], f[growBlocks-1]
	part := 1.0
	if growing {
		part = growKeep
	}
	if !grew(first, last, part) {
		return g, false
	}
	at += growWindow - recent
	g = MemGrowth{From: first, To: now, Hours: float64(at - from), age: growWindow - 1 - at}
	g.PerHour = float64(now-first) / g.Hours
	if growing {
		return g, true
	}

	// Steady: every block goes up. One may stand still, as at night when nobody uses the
	// app. A single jump, or a start that levels off, has more of those.
	step := float64(last-first) / (growBlocks - 1)
	still := 0
	for i := 1; i < growBlocks; i++ {
		switch d := float64(f[i]) - float64(f[i-1]); {
		case d < -step/4:
			return g, false
		case d < step/4:
			still++
		}
	}
	if still > 1 {
		return g, false
	}
	// Still going on: since the last block began, at no less than half the usual pace.
	if float64(now-last) < step/2*(growBlock-recent)/growBlock {
		return g, false
	}
	// New: it was not this large before in the week, as after a quiet weekend.
	for end := start; end >= growBlock+growSkip; end -= growBlock {
		if v, _, n := floor(low[end-growBlock : end]); n >= growSeen && !grew(v, last, growKeep) {
			return g, false
		}
	}
	return g, true
}

// growState keeps the last answer: it changes once an hour, and is asked for with every sample.
type growState struct {
	at time.Time
	by map[string]MemGrowth // by container name
}

// MemGrowth returns the running containers whose memory keeps growing, by name.
func (c *Collector) MemGrowth() map[string]MemGrowth { return c.memGrowth(time.Now()) }

func (c *Collector) memGrowth(now time.Time) map[string]MemGrowth {
	c.mu.Lock()
	defer c.mu.Unlock()
	// The first samples may be still to come, or Docker may not answer, as happens when
	// memory runs short. Nothing new is known then, so the last answer stands.
	age := now.Sub(c.growth.at).Abs()
	if (c.growth.by == nil || age >= growEvery) && len(c.latestCtr) > 0 {
		by := map[string]MemGrowth{}
		for _, ct := range c.containers {
			name := ct.Name()
			was, growing := c.growth.by[name]
			_, sampled := c.latestCtr[name]
			h := c.ctrs[name]
			if h == nil || !sampled && !growing {
				continue
			}
			if g, ok := findGrowth(h.Low.complete(now.Unix()), growing && age < growForget); ok {
				g.max = was.max
				by[name] = g
			}
		}
		c.growth = growState{at: now, by: by}
	}
	out := make(map[string]MemGrowth, len(c.growth.by))
	for _, ct := range c.containers {
		name := ct.Name()
		g, ok := c.growth.by[name]
		if !ok {
			continue
		}
		if h := c.ctrs[name]; ct.State != "running" || h == nil || h.Low.ID != ct.ID {
			delete(c.growth.by, name) // stopped or created anew since
			continue
		}
		if s, ok := c.latestCtr[name]; ok {
			g.max = s.MemLimit
			c.growth.by[name] = g
		}
		// Without a limit of its own a container reports the host's memory.
		if g.max > 0 && g.max < c.latest.MemTotal {
			in := 0.0
			if g.max > g.To {
				in = max(0, float64(g.max-g.To)/g.PerHour-float64(g.age))
			}
			g.Limit, g.LimitIn = g.max, &in
		}
		out[name] = g
	}
	return out
}
