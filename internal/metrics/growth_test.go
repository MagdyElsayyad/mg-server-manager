package metrics

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"servergate/internal/docker"
)

const day = 24.0

// growthHours feeds mem (MB at an hour) to a container's low points every 5 minutes and
// returns the hours, counted from the start, at which growth was found.
func growthHours(hours int, mem func(h float64) float64, restarts ...int) (found []int, last MemGrowth) {
	const t0 = 500_000 * 3600
	var l memLow
	growing := false
	cpu := uint64(0)
	for i := range hours * 12 {
		h := float64(i) / 12
		if i%12 == 0 {
			var g MemGrowth
			if g, growing = findGrowth(l.complete(t0+int64(i)*300), growing); growing {
				found, last = append(found, i/12), g
			}
			for _, r := range restarts {
				if r == i/12 {
					cpu = 0
				}
			}
		}
		cpu += 1000
		if l.add("id1", cpu, t0+int64(i)*300, uint64(mem(h)*mb)) {
			growing = false
		}
	}
	return found, last
}

func TestGrowthFound(t *testing.T) {
	noise := rand.New(rand.NewSource(1))
	for _, c := range []struct {
		name  string
		mem   func(h float64) float64
		by    int // hour it has to be found by, and then stay found
		rate  float64
		first bool
	}{
		{name: "steady", by: 32, rate: 10, mem: func(h float64) float64 { return 300 + 10*h }},
		{name: "noisy", by: 40, rate: 10, mem: func(h float64) float64 { return 300 + 10*h + 40*noise.Float64() }},
		{name: "saw-tooth on a rising floor", by: 32, rate: 10, mem: func(h float64) float64 { return 300 + 10*h + 400*math.Mod(h, 0.5) }},
		{name: "slow saw-tooth on a rising floor", by: 45, rate: 10, mem: func(h float64) float64 { return 300 + 10*math.Floor(h/4)*4 + 60*math.Mod(h, 4) }},
		{name: "stands still at night", by: 48, rate: 10, mem: func(h float64) float64 {
			d := math.Floor(h / day)
			return 300 + 240*d + 240*min(1, math.Mod(h, day)/18)
		}},
		{name: "starts after two quiet days", by: 85, rate: 10, mem: func(h float64) float64 { return 300 + 10*max(0, h-48) }},
	} {
		found, g := growthHours(6*24, c.mem)
		if len(found) == 0 || found[0] > c.by || found[0] < growWindow+growSkip {
			t.Errorf("%s: found at %v, want by hour %d", c.name, found, c.by)
			continue
		}
		if len(found) != 6*24-found[0] {
			t.Errorf("%s: comes and goes: %v", c.name, found)
		}
		if r := g.PerHour / mb; math.Abs(r-c.rate) > 3 {
			t.Errorf("%s: %.1f MB an hour, want about %.0f", c.name, r, c.rate)
		}
	}
}

func TestGrowthNotFound(t *testing.T) {
	noise := rand.New(rand.NewSource(2))
	for _, c := range []struct {
		name     string
		mem      func(h float64) float64
		restarts []int
	}{
		{name: "flat", mem: func(h float64) float64 { return 800 }},
		{name: "noisy but flat", mem: func(h float64) float64 { return 800 + 300*noise.Float64() }},
		{name: "warm-up", mem: func(h float64) float64 { return 100 + 900*(1-math.Exp(-h/4)) }},
		{name: "slow warm-up", mem: func(h float64) float64 { return 300 + 900*(1-math.Exp(-h/12)) }},
		{name: "saw-tooth", mem: func(h float64) float64 { return 300 + 900*math.Mod(h, 0.7) }},
		{name: "slow saw-tooth", mem: func(h float64) float64 { return 300 + 100*math.Mod(h, 10) }},
		{name: "saw-tooth of a day", mem: func(h float64) float64 { return 300 + 40*math.Mod(h, day) }},
		{name: "one step", mem: func(h float64) float64 { return 400 + 600*math.Floor(min(1, h/70)) }},
		{name: "two steps", mem: func(h float64) float64 { return 400 + 600*math.Floor(min(2, h/50)) }},
		{name: "a second step a day later", mem: func(h float64) float64 {
			if h < 70 {
				return 400
			} else if h < 92 {
				return 700
			}
			return 1100
		}},
		{name: "saw-tooth of 20 hours", mem: func(h float64) float64 { return 300 + 30*math.Mod(h, 20) }},
		{name: "every day the same", mem: func(h float64) float64 { return 700 - 400*math.Cos(2*math.Pi*h/day) }},
		{name: "every day the same, from the peak", mem: func(h float64) float64 { return 700 + 400*math.Cos(2*math.Pi*h/day) }},
		{name: "long days", mem: func(h float64) float64 {
			if h = math.Mod(h, day); h < 18 {
				return 300 + 50*h
			}
			return 1200 - 150*(h-18)
		}},
		{name: "less than 100 MB a day", mem: func(h float64) float64 { return 50 + 3.9*h }},
		{name: "less than 20% a day", mem: func(h float64) float64 { return 4000 + 10*h }},
		{name: "restarts every day", mem: func(h float64) float64 { return 300 + 20*math.Mod(h, day) }, restarts: []int{24, 48, 72, 96, 120, 144}},
	} {
		if found, _ := growthHours(7*24, c.mem, c.restarts...); len(found) > 0 {
			t.Errorf("%s: found at hours %v", c.name, found)
		}
	}
}

// A size the container already had this week is not growth, as on the day after a holiday.
func TestGrowthBackToUsual(t *testing.T) {
	mem := func(h float64) float64 {
		switch {
		case h < 60:
			return 1000
		case h < 96:
			return 400
		}
		return min(1000, 400+18*(h-96))
	}
	if found, _ := growthHours(7*24, mem); len(found) > 0 {
		t.Errorf("found at hours %v", found)
	}
}

func TestGrowthNeedsData(t *testing.T) {
	steady := func(h float64) float64 { return 300 + 40*h }
	if found, _ := growthHours(growWindow+growSkip, steady); len(found) > 0 {
		t.Errorf("short history: found at %v", found)
	}
	// A restart in the middle starts over, even when memory simply goes on from there.
	if found, _ := growthHours(60, steady, 40); len(found) == 0 || found[len(found)-1] > 40 {
		t.Errorf("after a restart: found at %v", found)
	}
	var low []uint64
	for h := range 48 {
		low = append(low, uint64(steady(float64(h))*mb))
	}
	if _, ok := findGrowth(low, false); !ok {
		t.Fatal("not found without a gap")
	}
	clear(low[30:32])
	if _, ok := findGrowth(low, false); !ok {
		t.Error("a gap of two hours hides it")
	}
	clear(low[26:34])
	if _, ok := findGrowth(low, false); ok {
		t.Error("found with a block that has data for two hours only")
	}
}

func TestGrowthEnds(t *testing.T) {
	// It levels off after three days: still reported for a while, then no more.
	found, _ := growthHours(7*24, func(h float64) float64 { return 300 + 10*min(h, 72) })
	if n := len(found); n == 0 || found[n-1] < 72 || found[n-1] > 72+31 || found[n-1]-found[0] != n-1 {
		t.Errorf("levels off: found at %v", found)
	}
	// It drops back: over with the next full hour.
	found, _ = growthHours(5*24, func(h float64) float64 { return 300 + 10*math.Mod(h, 72) })
	if n := len(found); n == 0 || found[n-1] != 72 {
		t.Errorf("drops back: found at %v", found)
	}
}

func TestMemLow(t *testing.T) {
	var l memLow
	const t0 = 500_000 * 3600
	for i, s := range []struct {
		id        string
		cpu       uint64
		t         int64
		mem       uint64
		restarted bool
		want      string
	}{
		{"a", 5, t0 + 10, 90, false, "[90]"},
		{"a", 6, t0 + 20, 70, false, "[70]"},
		{"a", 7, t0 + 30, 80, false, "[70]"},
		{"a", 0, t0 + 40, 0, false, "[70]"}, // stopping: Docker answers with zeros
		{"a", 8, t0 + 3600, 60, false, "[70,60]"},
		{"a", 9, t0 + 3599, 50, false, "[70,50]"}, // the clock was set back a moment
		{"a", 9, t0 + 4*3600, 40, false, "[70,50,0,0,40]"},
		{"a", 8, t0 + 4*3600, 30, true, "[30]"}, // restarted
		{"b", 9, t0 + 4*3600, 20, true, "[20]"}, // created again
		{"b", 9, t0, 10, true, "[10]"},          // the clock was wrong before
		{"b", 9, t0 + 9*24*3600, 10, true, "[10]"},
	} {
		if r := l.add(s.id, s.cpu, s.t, s.mem); r != s.restarted {
			t.Errorf("sample %d: restarted = %v", i, r)
		}
		if b, _ := json.Marshal(l.V); string(b) != s.want {
			t.Errorf("sample %d: %s, want %s", i, b, s.want)
		}
	}
	for h := range int64(400) {
		l.add("b", 9, t0+(9*24+h)*3600, uint64(h+1))
	}
	if len(l.V) != lowCap || l.V[lowCap-1] != 400 || l.V[0] != 400-lowCap+1 {
		t.Errorf("%d hours kept, from %d to %d", len(l.V), l.V[0], l.V[len(l.V)-1])
	}
	if n := len(l.complete(t0 + (9*24+399)*3600)); n != lowCap-1 {
		t.Errorf("%d full hours", n)
	}
	if v := l.complete(t0 + (9*24+402)*3600); len(v) != lowCap+2 || v[lowCap+1] != 0 {
		t.Errorf("%d full hours after two without samples", len(v))
	}
}

func newGrowthCollector(path string) *Collector {
	c := NewCollector(NewHostReader("", ""), nil, time.Second, path)
	c.latest.MemTotal = 8000 * mb
	return c
}

func sampleOf(cpu, mem, limit uint64) *docker.Stats {
	st := &docker.Stats{}
	st.CPUStats.CPUUsage.TotalUsage = cpu
	st.MemoryStats.Usage, st.MemoryStats.Limit = mem*mb, limit*mb
	return st
}

// growing gives the collector a container that has grown by 10 MB an hour up to now.
func (c *Collector) growing(name string, limit uint64) docker.Container {
	now := time.Now().Unix()
	l := memLow{ID: "id-" + name, CPU: 1000, End: now/3600 - 1}
	for h := range uint64(40) {
		l.V = append(l.V, (300+10*h)*mb)
	}
	c.ctrs[name] = &ctrHist{LastSeen: now, Low: l}
	ct := docker.Container{ID: l.ID, Names: []string{"/" + name}, State: "running"}
	c.containers = append(c.containers, ct)
	c.recordCtr(ct, sampleOf(2000, 700, limit))
	return ct
}

func TestCollectorMemGrowth(t *testing.T) {
	path := filepath.Join(t.TempDir(), "m.gz")
	c := newGrowthCollector(path)
	ct := c.growing("web", 1000)
	c.growing("db", 8000) // Docker reports the host's memory for a container without a limit
	job := docker.Container{ID: "job", Names: []string{"/job"}, Labels: map[string]string{docker.LabelDeploy: "x"}}
	c.recordCtr(job, sampleOf(1, 100, 0))
	if c.ctrs["job"].Low.V != nil {
		t.Error("kept low points of a deploy runner")
	}

	// It survives a restart of the gate.
	c.save()
	list := c.containers
	c = newGrowthCollector(path)
	c.load()
	c.containers = list
	c.recordCtr(ct, sampleOf(3000, 700, 1000))
	c.recordCtr(docker.Container{ID: "id-db", Names: []string{"/db"}}, sampleOf(3000, 700, 8000))
	got := c.MemGrowth()
	web, ok := got["web"]
	if !ok || web.PerHour != 10*mb || web.To != 680*mb && web.To != 690*mb {
		t.Fatalf("web: %+v %v", web, ok)
	}
	if web.Limit != 1000*mb || web.LimitIn == nil || *web.LimitIn < 29.5 || *web.LimitIn > 31.5 {
		t.Errorf("limit %d, reached in %v", web.Limit, web.LimitIn)
	}
	if db, ok := got["db"]; !ok || db.Limit != 0 || db.LimitIn != nil {
		t.Errorf("db: %+v %v", db, ok)
	}

	// A new limit shows at once; the rest is worked out every few minutes only.
	c.SetMemLimit("web", 2000*mb)
	now := time.Now()
	c.ctrs["db"].Low.V = nil
	if got := c.memGrowth(now); *got["web"].LimitIn < 100 || len(got) != 2 {
		t.Errorf("after a new limit: %+v", got)
	}
	if got := c.memGrowth(now.Add(growEvery)); len(got) != 1 {
		t.Errorf("after %s: %+v", growEvery, got)
	}

	// Restarted: over at once, not after the next look.
	c.recordCtr(ct, sampleOf(10, 200, 2000))
	if got := c.MemGrowth(); len(got) != 0 {
		t.Errorf("after a restart: %+v", got)
	}

	// Dropped with the rest of the container's history, a day after it was last seen.
	c.ctrs["web"].LastSeen -= 25 * 3600
	c.prune(nil)
	if c.ctrs["web"] != nil {
		t.Error("history kept")
	}
}

// Files from before low points were kept load, and so do odd ones.
func TestLoadWithoutLowPoints(t *testing.T) {
	for _, low := range []string{``, `,"low":{"id":"id-web","cpu":1,"end":9,"v":[]}`, `,"low":{"id":"id-web","cpu":1,"end":99,"v":[` + strings.Repeat("1,", 500) + `1]}`} {
		path := filepath.Join(t.TempDir(), "m.gz")
		var b bytes.Buffer
		zw := gzip.NewWriter(&b)
		_, _ = zw.Write([]byte(`{"ctrs":{"web":{"recent":{"cap":5,"pts":[[5,1,2,3,4]]},"long":{"cap":5,"pts":[]},"agg":{"start":0,"sum":null,"n":0},"lastSeen":5` + low + `}}}`))
		zw.Close()
		if err := os.WriteFile(path, b.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		c := newGrowthCollector(path)
		c.load()
		h := c.ctrs["web"]
		if h == nil || len(h.Recent.Pts) != 1 || len(h.Low.V) > lowCap {
			t.Fatalf("low %.40q: loaded %+v", low, h)
		}
		c.recordCtr(docker.Container{ID: "id-web", Names: []string{"/web"}}, sampleOf(5, 100, 0))
		if v := h.Low.V; len(v) != 1 || v[0] != 100*mb {
			t.Errorf("low %.40q: after a sample %v", low, v)
		}
	}
}

func TestGrowingTip(t *testing.T) {
	grown := map[string]MemGrowth{"web": {From: 1, To: 2}, "x": {}}
	r := MemReport{Total: 100, Used: 50, SwapTotal: 100, OOMKills: 1, growing: grown, Groups: []MemGroup{
		{ID: "service/x", Kind: "service", Name: "x"}, {ID: "container/web", Kind: "container", Name: "web"}}}
	tips := memTips(&r, nil)
	if len(tips) != 2 || tips[0].Rule != "growing" || tips[0].Level != "warning" || tips[0].Groups[0] != "container/web" || tips[0].Growth.To != 2 {
		t.Fatalf("tips %+v", tips)
	}
}

func TestGrowingTipsLimited(t *testing.T) {
	r := MemReport{Total: 100, Used: 50, SwapTotal: 100, growing: map[string]MemGrowth{}}
	for _, name := range strings.Split("abcdef", "") {
		r.growing[name] = MemGrowth{From: 1, To: 2}
		r.Groups = append(r.Groups, MemGroup{ID: "container/" + name, Kind: "container", Name: name})
	}
	if tips := memTips(&r, nil); len(tips) != maxGrowTips || tips[0].Groups[0] != "container/a" {
		t.Errorf("tips %+v", tips)
	}
}

// What a program holds while it starts is not where its growth began, also when the hour
// ends in the middle of the start.
func TestGrowthSkipsTheStart(t *testing.T) {
	for _, ready := range []float64{0.05, 1.05} {
		low := []uint64{}
		for h := range 40 {
			low = append(low, uint64(300+20*h)*mb)
			if float64(h) < ready {
				low[h] = 20 * mb
			}
			if g, ok := findGrowth(low, false); ok && (g.PerHour != 20*mb || g.From < 300*mb) {
				t.Errorf("ready after %v hours, hour %d: from %d MB, %.0f MB an hour", ready, h, g.From/mb, g.PerHour/mb)
			}
		}
	}
}

// Cache the kernel gives back when memory is needed is not the container's own.
func TestGrowthIgnoresFileCache(t *testing.T) {
	for _, keys := range [][]string{
		{"inactive_file", "active_file"},
		{"inactive_file", "slab_reclaimable"},
		{"inactive_file", "total_active_file"}, // cgroup v1
	} {
		var l memLow
		for h := range uint64(40) {
			st := sampleOf(h+1, 350+20*h, 2000)
			st.MemoryStats.Stats = map[string]uint64{keys[0]: 50 * mb, keys[1]: 20 * h * mb}
			l.add("a", h+1, int64(500_000+h)*3600, ownMem(st))
		}
		if l.V[0] != 300*mb || l.V[39] != 300*mb {
			t.Errorf("%v: from %d to %d MB, want 300", keys, l.V[0]/mb, l.V[39]/mb)
		}
	}
	// The numbers are read one after another: more cache than memory is possible.
	st := sampleOf(1, 100, 0)
	st.MemoryStats.Stats = map[string]uint64{"active_file": 101 * mb}
	if m := ownMem(st); m != 100*mb {
		t.Errorf("own memory %d", m)
	}
	// The collector uses it for the low points only: charts match docker stats.
	c := newGrowthCollector("")
	st = sampleOf(1, 100, 0)
	st.MemoryStats.Stats = map[string]uint64{"active_file": 40 * mb}
	s, _ := c.recordCtr(docker.Container{ID: "a", Names: []string{"/a"}}, st)
	if low := c.ctrs["a"].Low.V[0]; s.Mem != 100*mb || low != 60*mb {
		t.Errorf("sample %d MB, low point %d MB", s.Mem/mb, low/mb)
	}
}

// When Docker does not answer, nothing is known about the containers: the last answer stands.
func TestMemGrowthWithoutDocker(t *testing.T) {
	c := newGrowthCollector("")
	c.dc = docker.New(filepath.Join(t.TempDir(), "none.sock"))
	ct := c.growing("web", 1000)
	now := time.Now()
	c.memGrowth(now)
	check := func(when string, now time.Time) {
		t.Helper()
		if g, ok := c.memGrowth(now)["web"]; !ok || g.Limit != 1000*mb {
			t.Errorf("%s: %+v", when, g)
		}
	}
	c.sampleContainers(t.Context())
	if c.listErr == nil || len(c.latestCtr) != 0 {
		t.Fatal("the list did not fail")
	}
	check("no list", now)
	check("no list, a day later", now.Add(24*time.Hour))
	c.listErr = nil // the next list is there before the next samples
	check("no samples", now.Add(growEvery))
	c.latestCtr["db"] = CtrSample{}
	check("no sample of this one", now.Add(growEvery))

	kept := c.growth.by["web"]
	c.containers = []docker.Container{{ID: "new", Names: ct.Names, State: "running"}}
	if got := c.memGrowth(now); len(got) != 0 {
		t.Errorf("created anew: %+v", got)
	}
	c.growth.by["web"] = kept
	ct.State = "exited"
	c.containers = []docker.Container{ct}
	if got := c.memGrowth(now); len(got) != 0 {
		t.Errorf("stopped: %+v", got)
	}
	ct.State = "running" // started again: the list says so before the first sample does
	c.containers = []docker.Container{ct}
	if got := c.memGrowth(now); len(got) != 0 {
		t.Errorf("started again: %+v", got)
	}
}

// Less is asked of a container that was growing a moment ago, not of one that was days ago.
func TestMemGrowthForgets(t *testing.T) {
	c := newGrowthCollector("")
	c.growing("web", 0)
	t0 := time.Unix(500_000*3600, 0)
	at := func(hours int) bool { // 10 MB an hour for three days, and a step of 60 MB much later
		l := &c.ctrs["web"].Low
		l.V, l.End = nil, 500_000+int64(hours)
		for h := range hours + 1 {
			mem := 300 + 10*min(h, 72)
			if h >= 138 {
				mem += 60
			}
			l.V = append(l.V, uint64(mem)*mb)
		}
		_, ok := c.memGrowth(t0.Add(time.Duration(hours) * time.Hour))["web"]
		return ok
	}
	if !at(72) {
		t.Fatal("not found while it grows")
	}
	if at(150) {
		t.Error("found again days after it ended")
	}
}
