package metrics

import (
	"context"
	"encoding/json"
	"time"

	"servergate/internal/docker"
)

// Container peaks keep only a value and its time per metric, in fixed-size buckets:
// a server can run many containers, so nothing here may grow with what they run.
// They hold the ContainerFields, in that order.
const ctrMetrics = 4

const ctrPeakKeep = 7 * 24 * 3600 // seconds a container's peaks outlive its last one

type ctrBucket struct {
	Start int64
	At    [ctrMetrics]uint16 // seconds after Start
	V     [ctrMetrics]float64
}

// MarshalJSON writes a flat array, like Point: [start, at, v, at, v, ...].
func (b ctrBucket) MarshalJSON() ([]byte, error) {
	p := Point{T: b.Start, V: make([]float64, 0, 2*ctrMetrics)}
	for i := range b.V {
		p.V = append(p.V, float64(b.At[i]), b.V[i])
	}
	return p.MarshalJSON()
}

func (b *ctrBucket) UnmarshalJSON(raw []byte) error {
	var p Point
	if err := json.Unmarshal(raw, &p); err != nil {
		return err
	}
	*b = ctrBucket{Start: p.T}
	for i := 0; i < ctrMetrics && 2*i+1 < len(p.V); i++ {
		b.At[i], b.V[i] = uint16(p.V[2*i]), p.V[2*i+1]
	}
	return nil
}

// ctrPeaks has the same two tiers as Peaks: 5-minute buckets for a day, hourly for a week.
type ctrPeaks struct {
	Fine   []ctrBucket `json:"fine"`
	Hourly []ctrBucket `json:"hourly"`
}

const (
	fineSize, fineCap     = 300, 24 * 12
	hourlySize, hourlyCap = 3600, 7 * 24
)

func (p *ctrPeaks) add(t int64, v [ctrMetrics]float64) {
	p.Fine = addCtrPeak(p.Fine, fineSize, fineCap, t, v)
	p.Hourly = addCtrPeak(p.Hourly, hourlySize, hourlyCap, t, v)
}

func addCtrPeak(bs []ctrBucket, size int64, limit int, t int64, v [ctrMetrics]float64) []ctrBucket {
	start := t - t%size
	if n := len(bs); n == 0 || bs[n-1].Start != start {
		if n >= limit {
			bs = bs[:copy(bs, bs[n-limit+1:])]
		}
		bs = append(bs, ctrBucket{Start: start})
	}
	b := &bs[len(bs)-1]
	for i, x := range v {
		if x = round(x); x > b.V[i] {
			b.At[i], b.V[i] = uint16(t-start), x
		}
	}
	return bs
}

func (p *ctrPeaks) last() int64 {
	if n := len(p.Hourly); n > 0 {
		return p.Hourly[n-1].Start
	}
	return 0
}

// recordCtrPeaks takes one round of samples, one per container.
func (c *Collector) recordCtrPeaks(ctx context.Context, round []CtrSample) {
	if len(round) == 0 || (c.PeaksPaused != nil && c.PeaksPaused(ctx)) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, s := range round {
		p := c.ctrPeaks[s.Name]
		if p == nil {
			p = &ctrPeaks{}
			c.ctrPeaks[s.Name] = p
		}
		p.add(s.T, [ctrMetrics]float64{s.CPU, float64(s.Mem), s.NetRx, s.NetTx})
	}
}

// keepsPeaks is false for deploy runners: each is a new, short-lived container.
func keepsPeaks(ct docker.Container) bool { return ct.Labels[docker.LabelDeploy] == "" }

// ContainerPeaks returns, per metric, up to n of a container's highest peaks within d.
// The mem peaks are in bytes.
func (c *Collector) ContainerPeaks(name string, d time.Duration, n int) map[string][]Peak {
	since := time.Now().Add(-d).Unix()
	c.mu.RLock()
	defer c.mu.RUnlock()
	var bs []ctrBucket
	if p := c.ctrPeaks[name]; p != nil {
		bs = p.Hourly
		if d <= 24*time.Hour {
			bs = p.Fine
		}
	}
	out := make(map[string][]Peak, ctrMetrics)
	for i, m := range ContainerFields {
		var list []Peak
		for _, b := range bs {
			if t := b.Start + int64(b.At[i]); b.V[i] > 0 && t >= since {
				list = append(list, Peak{T: t, V: b.V[i]})
			}
		}
		out[m] = highest(list, n)
	}
	return out
}

// ClearContainerPeaks forgets the peaks of one container, or of all when name is empty.
// Like ClearPeaks it saves at once.
func (c *Collector) ClearContainerPeaks(name string) {
	c.mu.Lock()
	if name == "" {
		c.ctrPeaks = map[string]*ctrPeaks{}
	} else {
		delete(c.ctrPeaks, name)
	}
	c.mu.Unlock()
	c.save()
}
