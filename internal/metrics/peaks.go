package metrics

import (
	"sort"
	"time"
)

// PeakMetrics are the resources whose peaks are kept, in the order the API lists them.
var PeakMetrics = []string{"cpu", "mem", "netRx", "netTx"}

const topN = 5 // processes or containers kept with each peak

// CtrUse is one container at a moment; network peaks name containers because
// /proc has no per-process traffic counters.
type CtrUse struct {
	Name  string  `json:"name"`
	CPU   float64 `json:"cpu"`
	Mem   uint64  `json:"mem"`
	NetRx float64 `json:"netRx"`
	NetTx float64 `json:"netTx"`
}

// Peak is the highest sample of one metric within a bucket, with what was using
// the resource at that moment. Bytes is memory used, for the mem metric.
type Peak struct {
	T          int64     `json:"t"`
	V          float64   `json:"v"`
	Bytes      uint64    `json:"bytes,omitempty"`
	Procs      []ProcUse `json:"procs,omitempty"`
	Containers []CtrUse  `json:"containers,omitempty"`
}

type peakBucket struct {
	Start int64            `json:"start"`
	P     map[string]*Peak `json:"p"`
}

// peakTier is a ring of buckets of one size, oldest first.
type peakTier struct {
	Size int64        `json:"size"`
	Cap  int          `json:"cap"`
	B    []peakBucket `json:"b"`
}

func (t *peakTier) current(now int64) *peakBucket {
	start := now - now%t.Size
	if n := len(t.B); n > 0 && t.B[n-1].Start == start {
		return &t.B[n-1]
	}
	if len(t.B) >= t.Cap {
		t.B = append(t.B[:0], t.B[len(t.B)-t.Cap+1:]...)
	}
	t.B = append(t.B, peakBucket{Start: start, P: map[string]*Peak{}})
	return &t.B[len(t.B)-1]
}

// Peaks keeps 5-minute buckets for a day and hourly ones for a week, so short
// ranges stay precise without a week of fine buckets.
type Peaks struct {
	Fine   peakTier `json:"fine"`
	Hourly peakTier `json:"hourly"`
}

func newPeaks() Peaks {
	return Peaks{
		Fine:   peakTier{Size: 300, Cap: 24 * 12},
		Hourly: peakTier{Size: 3600, Cap: 7 * 24},
	}
}

// beats reports which metrics in vals would set a new peak in either tier.
func (p *Peaks) beats(t int64, vals map[string]float64) []string {
	var out []string
	for _, m := range PeakMetrics {
		v := vals[m]
		if v <= 0 {
			continue
		}
		for _, tier := range []*peakTier{&p.Fine, &p.Hourly} {
			if cur := tier.current(t).P[m]; cur == nil || v > cur.V {
				out = append(out, m)
				break
			}
		}
	}
	return out
}

func (p *Peaks) record(m string, pk Peak) {
	for _, tier := range []*peakTier{&p.Fine, &p.Hourly} {
		b := tier.current(pk.T)
		if cur := b.P[m]; cur == nil || pk.V > cur.V {
			cp := pk
			b.P[m] = &cp
		}
	}
}

// Top lists, per metric, the highest peaks within d, highest first, one per
// bucket and at most n. Up to a day it reads 5-minute buckets, beyond that hourly.
func (p *Peaks) Top(d time.Duration, n int) map[string][]Peak {
	since := time.Now().Add(-d).Unix()
	tier := &p.Hourly
	if d <= 24*time.Hour {
		tier = &p.Fine
	}
	out := make(map[string][]Peak, len(PeakMetrics))
	for _, m := range PeakMetrics {
		var list []Peak
		for _, b := range tier.B {
			if pk := b.P[m]; pk != nil && pk.T >= since {
				list = append(list, *pk)
			}
		}
		out[m] = highest(list, n)
	}
	return out
}

// highest sorts list and returns up to n peaks, highest first, never nil.
func highest(list []Peak, n int) []Peak {
	sort.SliceStable(list, func(i, j int) bool { return list[i].V > list[j].V })
	// A burst that spans a bucket boundary lands in both buckets, seconds
	// apart; peaks under a minute apart are taken as one event.
	keep := []Peak{}
	for _, pk := range list {
		near := false
		for _, k := range keep {
			if abs(pk.T-k.T) < 60 {
				near = true
				break
			}
		}
		if !near {
			keep = append(keep, pk)
			if len(keep) == n {
				break
			}
		}
	}
	return keep
}

func abs(x int64) int64 {
	if x < 0 {
		return -x
	}
	return x
}

func (p *Peaks) restore(s Peaks) {
	for _, pair := range [][2]*peakTier{{&p.Fine, &s.Fine}, {&p.Hourly, &s.Hourly}} {
		dst, src := pair[0], pair[1]
		if src.Size != dst.Size { // bucket size changed: drop rather than mislabel
			continue
		}
		b := src.B
		if len(b) > dst.Cap {
			b = b[len(b)-dst.Cap:]
		}
		for i := range b {
			if b[i].P == nil {
				b[i].P = map[string]*Peak{}
			}
		}
		dst.B = b
	}
}
