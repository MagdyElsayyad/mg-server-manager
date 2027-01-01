package metrics

import (
	"cmp"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The host's systemd services, read from its cgroup tree and its unit files. The gate has
// no access to systemd: it can see what a service uses, and can change nothing about it.

// Service is one system service. A user's own services are not listed.
type Service struct {
	Name      string   `json:"name"`      // the unit's name without ".service"
	Installed bool     `json:"installed"` // it has a unit file or a cgroup
	Running   bool     `json:"running"`   // it has processes now
	CPU       *float64 `json:"cpu,omitempty"`
	Mem       *uint64  `json:"mem,omitempty"` // without file cache not used lately, as for containers
	Swap      uint64   `json:"swap,omitempty"`
	Limit     uint64   `json:"limit,omitempty"` // its own memory limit, if it has one
}

const (
	maxCgroupDepth = 5 // slices within slices
	maxServices    = 2000
)

// ErrNoCgroups is what Services answers where it cannot read the host's cgroups.
var ErrNoCgroups = errors.New("this server's cgroup files are not readable: Services needs cgroup v2 and the host's root mounted at /host/root")

// Folders of unit files, the ones that win first.
// The generator folders hold what systemd makes itself, such as a unit for an old init script.
var unitDirs = []string{"etc/systemd/system", "run/systemd/system", "run/systemd/generator",
	"usr/local/lib/systemd/system", "usr/lib/systemd/system", "lib/systemd/system", "run/systemd/generator.late"}

func (h *HostReader) cgroupRoot() string { return filepath.Join(h.root, "sys/fs/cgroup") }

// serviceCgroups finds the cgroup folder of every system service that has one. Users'
// services, under user.slice, are left out, and so is what a service keeps below itself.
func (h *HostReader) serviceCgroups() (map[string]string, error) {
	root := h.cgroupRoot()
	if _, err := os.Stat(filepath.Join(root, "cgroup.controllers")); err != nil {
		return nil, ErrNoCgroups
	}
	out := map[string]string{}
	var walk func(dir string, depth int)
	walk = func(dir string, depth int) {
		ents, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, e := range ents {
			if !e.IsDir() || len(out) >= maxServices {
				continue
			}
			name := e.Name()
			if unit, ok := strings.CutSuffix(name, ".service"); ok && unit != "" {
				out[unit] = filepath.Join(dir, name)
			} else if strings.HasSuffix(name, ".slice") && name != "user.slice" && depth < maxCgroupDepth {
				walk(filepath.Join(dir, name), depth+1)
			}
		}
	}
	walk(root, 0)
	return out, nil
}

// unitFiles names the services that have a unit file, and the templates, such as
// "postgresql@", that others are made from. A masked one cannot run, a second name for
// another is that other service, and a template is not a service by itself.
func (h *HostReader) unitFiles() (out []string, templates map[string]bool) {
	seen := map[string]bool{}
	templates = map[string]bool{}
	for _, d := range unitDirs {
		dir := filepath.Join(h.root, d)
		ents, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range ents {
			name, ok := strings.CutSuffix(e.Name(), ".service")
			if !ok || name == "" || e.IsDir() || seen[name] || len(out) >= maxServices {
				continue
			}
			seen[name] = true
			// The link is only read: it points into the host, not into this container.
			if e.Type()&os.ModeSymlink != 0 {
				to, err := os.Readlink(filepath.Join(dir, e.Name()))
				if err != nil || to == "/dev/null" || filepath.Base(to) != e.Name() {
					continue
				}
			}
			if strings.HasSuffix(name, "@") {
				templates[name] = true
			} else {
				out = append(out, name)
			}
		}
	}
	return out, templates
}

// pm2Services are the services that hold nothing but PM2 and its apps: the Memory page
// shows those apps one by one, under their own names.
func pm2Services(proc string) map[string]bool {
	ents, err := os.ReadDir(proc)
	if err != nil {
		return nil
	}
	r := &ProcReader{proc: proc}
	procs := map[int]MemProc{}
	daemons, members := map[int]bool{}, map[string][]int{}
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		p, ok := parseStatus(r.read(pid, "status"))
		if !ok {
			continue
		}
		procs[pid] = p
		cg := r.read(pid, "cgroup")
		if containerID(cg) != "" {
			continue
		}
		if strings.HasPrefix(p.Name, "PM2 v") && pm2Title.MatchString(cmdline(r.read(pid, "cmdline"))) {
			daemons[pid] = true
		}
		if kind, unit := cgroupUnit(cg); kind == "service" {
			members[unit] = append(members[unit], pid)
		}
	}
	out := map[string]bool{}
	for unit, pids := range members {
		out[unit] = !slices.ContainsFunc(pids, func(pid int) bool { return !underPM2(procs, daemons, pid) })
	}
	return out
}

// underPM2 reports whether pid is a PM2 daemon or descends from one.
func underPM2(procs map[int]MemProc, daemons map[int]bool, pid int) bool {
	for range 64 { // parents read at different moments could form a loop
		if daemons[pid] {
			return true
		}
		p, ok := procs[pid]
		if !ok {
			return false
		}
		pid = p.ppid
	}
	return false
}

// cgroupNumber reads a file that holds one number. ok is false for "max" and for a file
// that is not there, when the controller is off for that cgroup.
func cgroupNumber(dir, file string) (uint64, bool) {
	b, err := os.ReadFile(filepath.Join(dir, file))
	if err != nil {
		return 0, false
	}
	n, err := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
	return n, err == nil
}

// cgroupField reads one line of a "name value" file such as memory.stat.
func cgroupField(dir, file, name string) (uint64, bool) {
	b, err := os.ReadFile(filepath.Join(dir, file))
	if err != nil {
		return 0, false
	}
	for line := range strings.Lines(string(b)) {
		if v, ok := strings.CutPrefix(line, name+" "); ok {
			n, err := strconv.ParseUint(strings.TrimSpace(v), 10, 64)
			return n, err == nil
		}
	}
	return 0, false
}

// Services lists the host's system services, by name. shown are the ones the user picked:
// their CPU is known from the second sample after they were picked, and each of them is
// listed, as not installed if it is gone from the server.
func (c *Collector) Services(shown []string) ([]Service, error) {
	running, err := c.host.serviceCgroups()
	if err != nil {
		return nil, err
	}
	pm2 := pm2Services(c.host.proc)
	names := map[string]bool{}
	files, templates := c.host.unitFiles()
	for _, n := range files {
		names[n] = true
	}
	for n := range running {
		names[n] = true
	}
	picked := map[string]bool{}
	for _, n := range shown {
		picked[n] = true
		if !names[n] {
			// An instance of a template has no file of its own, and no cgroup while stopped.
			template, _, instance := strings.Cut(n, "@")
			names[n] = instance && templates[template+"@"]
		}
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]Service, 0, len(names))
	for name, installed := range names {
		s := Service{Name: name, Installed: installed}
		dir := running[name]
		if dir != "" {
			n, _ := cgroupField(dir, "cgroup.events", "populated")
			s.Running = n == 1
		}
		unit := unescapeUnit(name)
		// "pm2-<user>" is what pm2 startup calls it, which also tells while it is stopped.
		// One that was picked stays, or it would leave the page without a way to unpick it.
		if only, has := pm2[unit]; !picked[name] && (only || !has && strings.HasPrefix(unit, "pm2-")) {
			continue
		}
		if s.Running {
			if used, ok := cgroupNumber(dir, "memory.current"); ok {
				if cache, ok := cgroupField(dir, "memory.stat", "inactive_file"); ok && cache < used {
					used -= cache
				}
				s.Mem = &used
			}
			s.Swap, _ = cgroupNumber(dir, "memory.swap.current")
			if cpu, ok := c.svcCPU[name]; ok && cpu.pct >= 0 {
				s.CPU = &cpu.pct
			}
		}
		if dir != "" {
			s.Limit, _ = cgroupNumber(dir, "memory.max")
		}
		out = append(out, s)
	}
	slices.SortFunc(out, func(a, b Service) int { return cmp.Compare(a.Name, b.Name) })
	return out, nil
}

// svcMark is a service's CPU time at the last sample, and its share since the one before;
// -1 while there is none.
type svcMark struct {
	t    time.Time
	usec uint64
	pct  float64
}

// sampleServices measures the CPU of the services the user picked, and of no others.
func (c *Collector) sampleServices(now time.Time, cpus int) {
	var shown []string
	if c.ServicesShown != nil {
		shown = c.ServicesShown()
	}
	next := map[string]svcMark{}
	if len(shown) > 0 {
		dirs, _ := c.host.serviceCgroups()
		for _, name := range shown {
			dir := dirs[name]
			if dir == "" {
				continue
			}
			usec, ok := cgroupField(dir, "cpu.stat", "usage_usec")
			if !ok {
				continue
			}
			m := svcMark{t: now, usec: usec, pct: -1}
			c.mu.RLock()
			was, had := c.svcCPU[name]
			c.mu.RUnlock()
			// Less time than before means the service started again, with a new count.
			if sec := now.Sub(was.t).Seconds(); had && sec > 0 && usec >= was.usec && cpus > 0 {
				m.pct = min(float64(usec-was.usec)/1e6/sec/float64(cpus)*100, 100)
			}
			next[name] = m
		}
	}
	c.mu.Lock()
	c.svcCPU = next
	c.mu.Unlock()
}
