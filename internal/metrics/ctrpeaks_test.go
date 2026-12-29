package metrics

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"servergate/internal/docker"
)

func TestContainerPeaks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "m.gz")
	c := NewCollector(NewHostReader("", ""), nil, time.Second, path)
	ctx := context.Background()
	now := time.Now().Unix()
	at := func(ago int64, name string, cpu float64, mem uint64) {
		c.recordCtrPeaks(ctx, []CtrSample{{Name: name, T: now - ago, CPU: cpu, Mem: mem}})
	}
	at(2*24*3600, "web", 90, 100)
	at(1800, "web", 20, 5_000_000)
	at(1200, "web", 40, 3_000_000)
	at(1200, "db", 7, 1)

	day := c.ContainerPeaks("web", 23*time.Hour, 5)
	if p := day["cpu"]; len(p) != 2 || p[0].V != 40 || p[0].T != now-1200 {
		t.Fatalf("cpu in a day: %+v", p)
	}
	if p := day["mem"]; len(p) != 2 || p[0].V != 5_000_000 || p[0].T != now-1800 {
		t.Fatalf("mem in a day: %+v", p)
	}
	if p := day["netRx"]; p == nil || len(p) != 0 {
		t.Fatalf("no traffic must be an empty list: %#v", p)
	}
	if p := c.ContainerPeaks("web", 7*24*time.Hour, 5)["cpu"]; len(p) == 0 || p[0].V != 90 {
		t.Fatalf("cpu in a week: %+v", p)
	}

	// Paused: nothing is recorded.
	c.PeaksPaused = func(context.Context) bool { return true }
	at(0, "web", 99, 1)
	c.PeaksPaused = nil
	if p := c.ContainerPeaks("web", time.Hour, 1)["cpu"]; p[0].V != 40 {
		t.Fatalf("recorded while paused: %+v", p)
	}

	// Peaks survive a restart, and so does clearing them.
	reload := func() {
		c = NewCollector(NewHostReader("", ""), nil, time.Second, path)
		c.load()
	}
	c.save()
	reload()
	if p := c.ContainerPeaks("web", 23*time.Hour, 5)["mem"]; len(p) != 2 || p[0].V != 5_000_000 || p[0].T != now-1800 {
		t.Fatalf("after a restart: %+v", p)
	}
	c.ClearContainerPeaks("web")
	reload()
	if len(c.ContainerPeaks("web", time.Hour, 5)["cpu"]) != 0 || len(c.ContainerPeaks("db", time.Hour, 5)["cpu"]) != 1 {
		t.Fatal("clearing web must clear web only")
	}
	c.ClearContainerPeaks("")
	reload()
	if len(c.ctrPeaks) != 0 {
		t.Fatal("clearing all left some")
	}
}

func TestContainerPeaksBounded(t *testing.T) {
	var p ctrPeaks
	const steps = 9 * 24 * 12
	t0 := time.Now().Unix()
	for i := int64(0); i < steps; i++ {
		p.add(t0+i*300, [ctrMetrics]float64{1, 1, 1, 1})
	}
	if len(p.Fine) != fineCap || len(p.Hourly) != hourlyCap {
		t.Fatalf("%d fine, %d hourly", len(p.Fine), len(p.Hourly))
	}
	if last := t0 + (steps-1)*300; p.Fine[fineCap-1].Start != last-last%300 {
		t.Fatal("the newest bucket is missing")
	}

	// A stopped container keeps its peaks for a week, longer than its history.
	c := NewCollector(NewHostReader("", ""), nil, time.Second, "")
	c.recordCtrPeaks(context.Background(), []CtrSample{{Name: "old", T: t0 - 8*24*3600, CPU: 1}, {Name: "stopped", T: t0 - 3*24*3600, CPU: 1}})
	c.prune(nil)
	if c.ctrPeaks["old"] != nil || c.ctrPeaks["stopped"] == nil {
		t.Fatalf("after prune: %v", c.ctrPeaks)
	}
	if keepsPeaks(docker.Container{Labels: map[string]string{docker.LabelDeploy: "x"}}) || !keepsPeaks(docker.Container{}) {
		t.Fatal("only deploy runners are left out")
	}
}
