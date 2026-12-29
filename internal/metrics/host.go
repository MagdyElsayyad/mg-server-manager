// Package metrics samples the host and containers and keeps a compact history.
package metrics

import (
	"bufio"
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type HostSample struct {
	T         int64   `json:"t"`
	CPU       float64 `json:"cpu"` // percent of all cores
	CPUs      int     `json:"cpus"`
	MemUsed   uint64  `json:"memUsed"`
	MemTotal  uint64  `json:"memTotal"`
	MemPct    float64 `json:"memPct"`
	SwapUsed  uint64  `json:"swapUsed"`
	SwapTotal uint64  `json:"swapTotal"`
	Load1     float64 `json:"load1"`
	Load5     float64 `json:"load5"`
	Load15    float64 `json:"load15"`
	NetRx     float64 `json:"netRx"` // bytes/s
	NetTx     float64 `json:"netTx"`
	DiskRead  float64 `json:"diskRead"` // bytes/s
	DiskWrite float64 `json:"diskWrite"`
	DiskUsed  uint64  `json:"diskUsed"`
	DiskTotal uint64  `json:"diskTotal"`
	DiskPct   float64 `json:"diskPct"`
	Uptime    float64 `json:"uptime"` // seconds
	Hostname  string  `json:"hostname"`
	Kernel    string  `json:"kernel"`
}

type cpuTimes struct{ busy, total uint64 }

type HostReader struct {
	proc, root string
	prevT      time.Time
	prevCPU    cpuTimes
	prevRx     uint64
	prevTx     uint64
	prevRd     uint64
	prevWr     uint64
	primed     bool
}

func NewHostReader(proc, root string) *HostReader {
	return &HostReader{proc: proc, root: root}
}

func (h *HostReader) read(name string) []byte {
	b, _ := os.ReadFile(filepath.Join(h.proc, name))
	return b
}

// Sample reads /proc once. Rates need two samples, so the first call reports zero.
func (h *HostReader) Sample(now time.Time) HostSample {
	s := HostSample{T: now.Unix()}
	cpu, n := h.cpu()
	s.CPUs = n
	h.mem(&s)
	h.load(&s)
	if f := strings.Fields(string(h.read("uptime"))); len(f) > 0 {
		s.Uptime, _ = strconv.ParseFloat(f[0], 64)
	}
	// /proc/sys/kernel/hostname answers for the reader's own UTS namespace (the gate
	// container), so the host's name comes from its /etc/hostname instead.
	if b, err := os.ReadFile(filepath.Join(h.root, "etc/hostname")); err == nil && len(bytes.TrimSpace(b)) > 0 {
		s.Hostname = string(bytes.TrimSpace(b))
	} else {
		s.Hostname = strings.TrimSpace(string(h.read("sys/kernel/hostname")))
	}
	s.Kernel = strings.TrimSpace(string(h.read("sys/kernel/osrelease")))
	rx, tx := h.net()
	rd, wr := h.disk()
	if total, used, ok := statfs(h.root); ok {
		s.DiskTotal, s.DiskUsed = total, used
		if total > 0 {
			s.DiskPct = float64(used) / float64(total) * 100
		}
	}
	if h.primed {
		if dt := cpu.total - h.prevCPU.total; dt > 0 && cpu.total >= h.prevCPU.total {
			s.CPU = float64(cpu.busy-h.prevCPU.busy) / float64(dt) * 100
		}
		if sec := now.Sub(h.prevT).Seconds(); sec > 0 {
			s.NetRx = rate(rx, h.prevRx, sec)
			s.NetTx = rate(tx, h.prevTx, sec)
			s.DiskRead = rate(rd, h.prevRd, sec)
			s.DiskWrite = rate(wr, h.prevWr, sec)
		}
	}
	h.prevT, h.prevCPU, h.prevRx, h.prevTx, h.prevRd, h.prevWr, h.primed = now, cpu, rx, tx, rd, wr, true
	return s
}

func rate(cur, prev uint64, sec float64) float64 {
	if cur < prev { // counter reset
		return 0
	}
	return float64(cur-prev) / sec
}

func (h *HostReader) cpu() (cpuTimes, int) {
	var t cpuTimes
	n := 0
	sc := bufio.NewScanner(bytes.NewReader(h.read("stat")))
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "cpu") {
			continue
		}
		f := strings.Fields(line)
		if f[0] != "cpu" {
			n++
			continue
		}
		// user nice system idle iowait irq softirq steal (guest is already in user)
		for i, v := range f[1:] {
			if i >= 8 {
				break
			}
			x, _ := strconv.ParseUint(v, 10, 64)
			t.total += x
			if i != 3 && i != 4 {
				t.busy += x
			}
		}
	}
	return t, n
}

// meminfo returns /proc/meminfo in bytes.
func (h *HostReader) meminfo() map[string]uint64 {
	vals := map[string]uint64{}
	sc := bufio.NewScanner(bytes.NewReader(h.read("meminfo")))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 2 {
			continue
		}
		v, _ := strconv.ParseUint(f[1], 10, 64)
		vals[strings.TrimSuffix(f[0], ":")] = v * 1024
	}
	return vals
}

func (h *HostReader) mem(s *HostSample) {
	vals := h.meminfo()
	s.MemTotal = vals["MemTotal"]
	avail, ok := vals["MemAvailable"]
	if !ok {
		avail = vals["MemFree"] + vals["Buffers"] + vals["Cached"]
	}
	if s.MemTotal > avail {
		s.MemUsed = s.MemTotal - avail
	}
	if s.MemTotal > 0 {
		s.MemPct = float64(s.MemUsed) / float64(s.MemTotal) * 100
	}
	s.SwapTotal = vals["SwapTotal"]
	if s.SwapTotal > vals["SwapFree"] {
		s.SwapUsed = s.SwapTotal - vals["SwapFree"]
	}
}

func (h *HostReader) load(s *HostSample) {
	f := strings.Fields(string(h.read("loadavg")))
	if len(f) >= 3 {
		s.Load1, _ = strconv.ParseFloat(f[0], 64)
		s.Load5, _ = strconv.ParseFloat(f[1], 64)
		s.Load15, _ = strconv.ParseFloat(f[2], 64)
	}
}

// net sums real interfaces. /proc/1/net/dev is the host's network namespace when the
// host /proc is mounted; /proc/net/dev would be the gate container's own.
func (h *HostReader) net() (rx, tx uint64) {
	b := h.read("1/net/dev")
	if len(b) == 0 {
		b = h.read("net/dev")
	}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		name, rest, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue
		}
		name = strings.TrimSpace(name)
		if name == "lo" || strings.HasPrefix(name, "veth") || strings.HasPrefix(name, "docker") ||
			strings.HasPrefix(name, "br-") || strings.HasPrefix(name, "virbr") {
			continue
		}
		f := strings.Fields(rest)
		if len(f) < 9 {
			continue
		}
		r, _ := strconv.ParseUint(f[0], 10, 64)
		t, _ := strconv.ParseUint(f[8], 10, 64)
		rx += r
		tx += t
	}
	return
}

// disk sums whole physical disks (not partitions) from /proc/diskstats.
func (h *HostReader) disk() (rd, wr uint64) {
	sc := bufio.NewScanner(bytes.NewReader(h.read("diskstats")))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 10 || !isWholeDisk(f[2]) {
			continue
		}
		r, _ := strconv.ParseUint(f[5], 10, 64)
		w, _ := strconv.ParseUint(f[9], 10, 64)
		rd += r * 512
		wr += w * 512
	}
	return
}

func isWholeDisk(n string) bool {
	switch {
	case strings.HasPrefix(n, "nvme"):
		return !strings.Contains(n, "p") || strings.LastIndex(n, "p") < strings.LastIndex(n, "n")
	case strings.HasPrefix(n, "sd"), strings.HasPrefix(n, "vd"), strings.HasPrefix(n, "xvd"), strings.HasPrefix(n, "hd"):
		last := n[len(n)-1]
		return last < '0' || last > '9'
	case strings.HasPrefix(n, "mmcblk"):
		return !strings.Contains(n, "p")
	}
	return false
}

// SelfRSS is the gate's own resident memory, shown in the UI so its footprint is visible.
func SelfRSS() uint64 {
	b, _ := os.ReadFile("/proc/self/status")
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "VmRSS:"); ok {
			f := strings.Fields(v)
			if len(f) > 0 {
				n, _ := strconv.ParseUint(f[0], 10, 64)
				return n * 1024
			}
		}
	}
	return 0
}
