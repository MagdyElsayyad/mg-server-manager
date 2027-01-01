package metrics

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"time"

	"servergate/internal/docker"
)

// Host fields stored in history, in order.
var HostFields = []string{"cpu", "memPct", "memUsed", "swapUsed", "load1", "netRx", "netTx", "diskRead", "diskWrite", "diskPct"}

// Container fields stored in history, in order.
var ContainerFields = []string{"cpu", "mem", "netRx", "netTx"}

const bucket = 5 * 60 // seconds per long-term point

// Point is one sample: unix time plus values in field order. It encodes as a flat
// JSON array to keep the history file and API responses small.
type Point struct {
	T int64
	V []float64
}

func (p Point) MarshalJSON() ([]byte, error) {
	b := make([]byte, 0, 16+len(p.V)*8)
	b = append(b, '[')
	b = strconv.AppendInt(b, p.T, 10)
	for _, v := range p.V {
		b = append(b, ',')
		b = strconv.AppendFloat(b, round(v), 'f', -1, 64)
	}
	return append(b, ']'), nil
}

func (p *Point) UnmarshalJSON(b []byte) error {
	var a []float64
	if err := json.Unmarshal(b, &a); err != nil || len(a) == 0 {
		return err
	}
	p.T, p.V = int64(a[0]), a[1:]
	return nil
}

func round(v float64) float64 {
	if v > 1000 {
		return float64(int64(v + 0.5))
	}
	return float64(int64(v*100+0.5)) / 100
}

// Series is a bounded list of points, oldest first.
type Series struct {
	Cap int     `json:"cap"`
	Pts []Point `json:"pts"`
}

func (s *Series) Add(p Point) {
	if s.Cap <= 0 {
		return
	}
	if len(s.Pts) >= s.Cap {
		n := copy(s.Pts, s.Pts[len(s.Pts)-s.Cap+1:])
		s.Pts = s.Pts[:n]
	}
	s.Pts = append(s.Pts, p)
}

func (s *Series) Since(t int64) []Point {
	for i, p := range s.Pts {
		if p.T >= t {
			out := make([]Point, len(s.Pts)-i)
			copy(out, s.Pts[i:])
			return out
		}
	}
	return nil
}

// agg averages raw samples into bucket-sized points for long-term history.
type agg struct {
	Start int64     `json:"start"`
	Sum   []float64 `json:"sum"`
	N     int       `json:"n"`
}

func (a *agg) add(p Point, out *Series) {
	b := p.T - p.T%bucket
	if a.N > 0 && b != a.Start {
		v := make([]float64, len(a.Sum))
		for i := range a.Sum {
			v[i] = a.Sum[i] / float64(a.N)
		}
		out.Add(Point{T: a.Start, V: v})
		a.N = 0
	}
	if a.N == 0 {
		a.Start = b
		a.Sum = make([]float64, len(p.V))
	}
	for i, v := range p.V {
		if i < len(a.Sum) {
			a.Sum[i] += v
		}
	}
	a.N++
}

type ctrHist struct {
	Recent   Series `json:"recent"`
	Long     Series `json:"long"`
	Agg      agg    `json:"agg"`
	LastSeen int64  `json:"lastSeen"`
	Low      memLow `json:"low,omitzero"`
}

type CtrSample struct {
	ID       string  `json:"id"`
	Name     string  `json:"name"`
	T        int64   `json:"t"`
	CPU      float64 `json:"cpu"`
	Mem      uint64  `json:"mem"`
	MemLimit uint64  `json:"memLimit"`
	NetRx    float64 `json:"netRx"`
	NetTx    float64 `json:"netTx"`
}

type ctrPrev struct {
	t        time.Time
	cpu, sys uint64
	rx, tx   uint64
}

type Collector struct {
	mu         sync.RWMutex
	host       *HostReader
	procs      *ProcReader // used only by Run's goroutine
	dc         *docker.Client
	interval   time.Duration
	path       string
	hostRecent Series
	hostLong   Series
	hostAgg    agg
	ctrs       map[string]*ctrHist
	latest     HostSample
	latestCtr  map[string]CtrSample
	prev       map[string]ctrPrev
	containers []docker.Container
	listErr    error
	peaks      Peaks
	ctrPeaks   map[string]*ctrPeaks // by container name
	growth     growState
	svcCPU     map[string]svcMark // by service name, for the picked ones
	// OnSample runs after each host sample, outside the lock (alerts hook in here).
	OnSample func()
	// PeaksPaused, when set, is asked before a new peak is recorded; true drops it.
	// Set it before Run.
	PeaksPaused func(context.Context) bool
	// ServicesShown, when set, names the services to measure. Set it before Run.
	ServicesShown func() []string
}

func NewCollector(h *HostReader, dc *docker.Client, interval time.Duration, path string) *Collector {
	if interval <= 0 {
		interval = 15 * time.Second
	}
	recent := max(1, int(time.Hour/interval))
	return &Collector{
		host: h, procs: NewProcReader(h.proc), dc: dc, interval: interval, path: path,
		peaks:      newPeaks(),
		hostRecent: Series{Cap: recent},
		hostLong:   Series{Cap: 7 * 24 * 3600 / bucket},
		ctrs:       map[string]*ctrHist{},
		ctrPeaks:   map[string]*ctrPeaks{},
		latestCtr:  map[string]CtrSample{},
		prev:       map[string]ctrPrev{},
	}
}

func (c *Collector) Run(ctx context.Context) {
	c.load()
	defer c.save()
	t := time.NewTicker(c.interval)
	defer t.Stop()
	c.sampleHost(ctx, time.Now())
	c.sampleContainers(ctx)
	saveEvery := max(1, int((5*time.Minute)/c.interval))
	for i := 1; ; i++ {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			c.sampleHost(ctx, now)
			// Container stats cost a Docker API call each, so they run at half rate.
			if i%2 == 0 {
				c.sampleContainers(ctx)
			} else {
				c.refreshList(ctx)
			}
			if c.OnSample != nil {
				c.OnSample()
			}
			if i%saveEvery == 0 {
				c.save()
			}
		}
	}
}

func (c *Collector) sampleHost(ctx context.Context, now time.Time) {
	s := c.host.Sample(now)
	procs := c.procs.Sample()
	c.sampleServices(now, s.CPUs)
	p := Point{T: s.T, V: []float64{s.CPU, s.MemPct, float64(s.MemUsed), float64(s.SwapUsed), s.Load1,
		s.NetRx, s.NetTx, s.DiskRead, s.DiskWrite, s.DiskPct}}
	c.mu.Lock()
	c.latest = s
	c.hostRecent.Add(p)
	c.hostAgg.add(p, &c.hostLong)
	need := c.peaks.beats(s.T, map[string]float64{"cpu": s.CPU, "mem": s.MemPct, "netRx": s.NetRx, "netTx": s.NetTx})
	var names map[string]string
	var ctrs []CtrUse
	if len(need) > 0 {
		names = make(map[string]string, len(c.containers))
		for _, ct := range c.containers {
			names[ct.ID] = ct.Name()
		}
		for _, cs := range c.latestCtr {
			ctrs = append(ctrs, CtrUse{Name: cs.Name, CPU: cs.CPU, Mem: cs.Mem, NetRx: cs.NetRx, NetTx: cs.NetTx})
		}
	}
	c.mu.Unlock()
	if len(need) == 0 || (c.PeaksPaused != nil && c.PeaksPaused(ctx)) {
		return
	}
	// A new peak: note what was using the resource. Command lines and cgroups are
	// read only here, for the few processes that make the list.
	found := make(map[string]Peak, len(need))
	for _, m := range need {
		pk := Peak{T: s.T}
		switch m {
		case "cpu":
			pk.V = s.CPU
			pk.Procs = c.procs.Top(procs, topN, func(p ProcUse) float64 { return p.CPU }, names)
		case "mem":
			pk.V, pk.Bytes = s.MemPct, s.MemUsed
			pk.Procs = c.procs.Top(procs, topN, func(p ProcUse) float64 { return float64(p.Mem) }, names)
		case "netRx":
			pk.V = s.NetRx
			pk.Containers = topCtrs(ctrs, func(x CtrUse) float64 { return x.NetRx })
		case "netTx":
			pk.V = s.NetTx
			pk.Containers = topCtrs(ctrs, func(x CtrUse) float64 { return x.NetTx })
		}
		found[m] = pk
	}
	c.mu.Lock()
	for m, pk := range found {
		c.peaks.record(m, pk)
	}
	c.mu.Unlock()
}

func topCtrs(all []CtrUse, key func(CtrUse) float64) []CtrUse {
	var s []CtrUse
	for _, x := range all {
		if key(x) > 0 {
			s = append(s, x)
		}
	}
	sort.Slice(s, func(i, j int) bool { return key(s[i]) > key(s[j]) })
	if len(s) > topN {
		s = s[:topN]
	}
	return s
}

func (c *Collector) refreshList(ctx context.Context) []docker.Container {
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	list, err := c.dc.Containers(cctx, true)
	c.mu.Lock()
	c.listErr = err
	if err == nil {
		c.containers = list
	}
	c.mu.Unlock()
	return list
}

func (c *Collector) sampleContainers(ctx context.Context) {
	list := c.refreshList(ctx)
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	var rmu sync.Mutex
	var round []CtrSample
	for _, ct := range list {
		if ct.State != "running" {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(ct docker.Container) {
			defer wg.Done()
			defer func() { <-sem }()
			sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			st, err := c.dc.Stats(sctx, ct.ID)
			if err != nil {
				return
			}
			if s, ok := c.recordCtr(ct, st); ok && keepsPeaks(ct) {
				rmu.Lock()
				round = append(round, s)
				rmu.Unlock()
			}
		}(ct)
	}
	wg.Wait()
	c.recordCtrPeaks(ctx, round)
	c.prune(list)
}

// recordCtr adds a sample to a container's history. ok is false for its first sample,
// which has nothing to measure CPU and traffic against.
func (c *Collector) recordCtr(ct docker.Container, st *docker.Stats) (s CtrSample, ok bool) {
	now := time.Now()
	var rx, tx uint64
	for _, n := range st.Networks {
		rx += n.RxBytes
		tx += n.TxBytes
	}
	cur := ctrPrev{t: now, cpu: st.CPUStats.CPUUsage.TotalUsage, sys: st.CPUStats.SystemUsage, rx: rx, tx: tx}
	name := ct.Name()
	s = CtrSample{ID: ct.ID, Name: name, T: now.Unix(), Mem: st.MemUsed(), MemLimit: st.MemoryStats.Limit}

	c.mu.Lock()
	defer c.mu.Unlock()
	pv, had := c.prev[ct.ID]
	c.prev[ct.ID] = cur
	if had {
		if ds := cur.sys - pv.sys; ds > 0 && cur.sys > pv.sys && cur.cpu >= pv.cpu {
			// Normalised so 100% = the whole machine, matching the host CPU figure
			// (docker stats would show up to N*100% on N cores).
			s.CPU = float64(cur.cpu-pv.cpu) / float64(ds) * 100
		}
		if sec := now.Sub(pv.t).Seconds(); sec > 0 {
			s.NetRx = rate(rx, pv.rx, sec)
			s.NetTx = rate(tx, pv.tx, sec)
		}
	}
	c.latestCtr[name] = s
	h := c.ctrs[name]
	if h == nil {
		h = &ctrHist{Recent: Series{Cap: max(1, int(time.Hour/(2*c.interval)))}, Long: Series{Cap: 24 * 3600 / bucket}}
		c.ctrs[name] = h
	}
	h.LastSeen = s.T
	if !ct.ShortLived() && h.Low.add(ct.ID, cur.cpu, s.T, ownMem(st)) {
		delete(c.growth.by, name)
	}
	if had {
		p := Point{T: s.T, V: []float64{s.CPU, float64(s.Mem), s.NetRx, s.NetTx}}
		h.Recent.Add(p)
		h.Agg.add(p, &h.Long)
	}
	return s, had
}

// prune drops data for containers that are gone (stats), unseen for a day (history) or
// for a week (peaks).
func (c *Collector) prune(list []docker.Container) {
	alive := map[string]bool{}
	names := map[string]bool{}
	for _, ct := range list {
		if ct.State == "running" {
			alive[ct.ID] = true
			names[ct.Name()] = true
		}
	}
	cut := time.Now().Add(-24 * time.Hour).Unix()
	c.mu.Lock()
	defer c.mu.Unlock()
	for id := range c.prev {
		if !alive[id] {
			delete(c.prev, id)
		}
	}
	for n := range c.latestCtr {
		if !names[n] {
			delete(c.latestCtr, n)
		}
	}
	for n, h := range c.ctrs {
		if h.LastSeen < cut {
			delete(c.ctrs, n)
		}
	}
	cut = time.Now().Unix() - ctrPeakKeep
	for n, p := range c.ctrPeaks {
		if p.last() < cut {
			delete(c.ctrPeaks, n)
		}
	}
}

// ---- reads ------------------------------------------------------------------

func (c *Collector) Latest() HostSample {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.latest
}

func (c *Collector) Containers() ([]docker.Container, map[string]CtrSample, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	list := append([]docker.Container(nil), c.containers...)
	st := make(map[string]CtrSample, len(c.latestCtr))
	for k, v := range c.latestCtr {
		st[k] = v
	}
	return list, st, c.listErr
}

// HostHistory returns points within d; the last hour comes at full resolution.
func (c *Collector) HostHistory(d time.Duration) []Point {
	since := time.Now().Add(-d).Unix()
	c.mu.RLock()
	defer c.mu.RUnlock()
	if d <= time.Hour {
		return c.hostRecent.Since(since)
	}
	return c.hostLong.Since(since)
}

func (c *Collector) ContainerHistory(name string, d time.Duration) []Point {
	since := time.Now().Add(-d).Unix()
	c.mu.RLock()
	defer c.mu.RUnlock()
	h := c.ctrs[name]
	if h == nil {
		return nil
	}
	if d <= time.Hour {
		return h.Recent.Since(since)
	}
	return h.Long.Since(since)
}

// PeakList returns, per metric, up to n of the highest peaks within d.
func (c *Collector) PeakList(d time.Duration, n int) map[string][]Peak {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.peaks.Top(d, n)
}

// ClearPeaks forgets the host's recorded peaks, so recording starts over from now.
// It saves at once so a restart does not bring the old peaks back.
func (c *Collector) ClearPeaks() {
	c.mu.Lock()
	c.peaks = newPeaks()
	c.mu.Unlock()
	c.save()
}

// HostAvg averages one host field over the last d of full-resolution samples.
func (c *Collector) HostAvg(field int, d time.Duration) (float64, bool) {
	since := time.Now().Add(-d).Unix()
	c.mu.RLock()
	defer c.mu.RUnlock()
	pts := c.hostRecent.Pts
	if len(pts) == 0 || pts[0].T > since { // not enough history yet
		return 0, false
	}
	var sum float64
	n := 0
	for i := len(pts) - 1; i >= 0 && pts[i].T >= since; i-- {
		if field < 0 || field >= len(pts[i].V) {
			continue
		}
		sum += pts[i].V[field]
		n++
	}
	if n == 0 {
		return 0, false
	}
	return sum / float64(n), true
}

// ---- persistence ------------------------------------------------------------

type saved struct {
	HostRecent Series               `json:"hostRecent"`
	HostLong   Series               `json:"hostLong"`
	HostAgg    agg                  `json:"hostAgg"`
	Ctrs       map[string]*ctrHist  `json:"ctrs"`
	Peaks      *Peaks               `json:"peaks,omitempty"`
	CtrPeaks   map[string]*ctrPeaks `json:"ctrPeaks,omitempty"`
}

func (c *Collector) save() {
	c.mu.RLock()
	b, err := json.Marshal(saved{c.hostRecent, c.hostLong, c.hostAgg, c.ctrs, &c.peaks, c.ctrPeaks})
	c.mu.RUnlock()
	if err != nil {
		log.Printf("metrics: encode: %v", err)
		return
	}
	f, err := os.CreateTemp(filepath.Dir(c.path), ".metrics-*")
	if err != nil {
		log.Printf("metrics: save: %v", err)
		return
	}
	zw := gzip.NewWriter(f)
	_, err = zw.Write(b)
	if cerr := zw.Close(); err == nil {
		err = cerr
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), c.path)
	}
	if err != nil {
		os.Remove(f.Name())
		log.Printf("metrics: save: %v", err)
	}
}

func (c *Collector) load() {
	f, err := os.Open(c.path)
	if err != nil {
		return
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return
	}
	var s saved
	if err := json.NewDecoder(zr).Decode(&s); err != nil {
		log.Printf("metrics: ignoring unreadable history: %v", err)
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	// Keep current capacities (the sample interval may have changed).
	c.hostRecent.Pts = trim(s.HostRecent.Pts, c.hostRecent.Cap)
	c.hostLong.Pts = trim(s.HostLong.Pts, c.hostLong.Cap)
	c.hostAgg = s.HostAgg
	if s.Peaks != nil {
		c.peaks.restore(*s.Peaks)
	}
	for n, p := range s.CtrPeaks {
		if p != nil {
			c.ctrPeaks[n] = p
		}
	}
	for n, h := range s.Ctrs {
		if h == nil {
			continue
		}
		h.Recent.Cap = max(1, int(time.Hour/(2*c.interval)))
		h.Long.Cap = 24 * 3600 / bucket
		h.Recent.Pts = trim(h.Recent.Pts, h.Recent.Cap)
		h.Long.Pts = trim(h.Long.Pts, h.Long.Cap)
		h.Low.V = lastHours(h.Low.V)
		c.ctrs[n] = h
	}
}

func trim(p []Point, n int) []Point {
	if len(p) > n {
		return p[len(p)-n:]
	}
	return p
}
