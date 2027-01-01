package metrics

import (
	"bufio"
	"bytes"
	"cmp"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"servergate/internal/pm2"
)

// Where the host's memory is, read from /proc when someone asks: nothing here runs with
// the regular samples or is kept.
//
// A program's memory is its private (anonymous) RAM and what the kernel moved to swap.
// Resident size, used elsewhere for a quick ranking, also counts files the kernel can
// drop at any moment and counts shared memory once per process.

const maxGroupProcs = 25

// Any user can start processes that look like a PM2 daemon, and asking each one takes a
// container, so only so many are asked: a few per user, and a few in all.
const (
	maxDaemonsPerUser = 2
	maxDaemons        = 8
)

type MemProc struct {
	PID  int    `json:"pid"`
	Name string `json:"name"`
	Cmd  string `json:"cmd,omitempty"`
	Mem  uint64 `json:"mem"`
	Swap uint64 `json:"swap"`

	ppid, uid, gid int
	shared         uint64
}

// MemGroup is the processes of one container, PM2 app or systemd unit, or, for the
// rest, one login session or program name.
type MemGroup struct {
	ID     string    `json:"id"`               // unique in a report
	Kind   string    `json:"kind"`             // container, pm2, service, user-service, session or program
	Name   string    `json:"name"`             // for a PM2 app its command: PM2 itself knows the name
	Limit  uint64    `json:"limit,omitempty"`  // the container's memory limit, if it has one
	App    int       `json:"app,omitempty"`    // the PM2 app's process, the one PM2 started
	Daemon int       `json:"daemon,omitempty"` // the PM2 daemon that started it
	Self   bool      `json:"self,omitempty"`   // the gate or agent itself
	Mem    uint64    `json:"mem"`              // private memory of its processes, plus Shared
	Swap   uint64    `json:"swap"`
	Shared uint64    `json:"shared"` // memory its processes share, counted once
	Count  int       `json:"count"`
	Procs  []MemProc `json:"procs"` // largest first, at most maxGroupProcs

	// Owner is the user whose own Docker runs this container: the gate's Docker does not
	// know it, so it has no name here and nothing can be done to it.
	Owner    string `json:"owner,omitempty"`
	ownerUID string
}

// MemReport splits the host's memory. Containers, Programs, Shared, Kernel and Other make
// up Used, the same figure as HostSample.MemUsed; Used, Cache and Free make up Total.
type MemReport struct {
	Total      uint64 `json:"total"`
	Used       uint64 `json:"used"`
	Containers uint64 `json:"containers"`
	Programs   uint64 `json:"programs"` // everything outside containers
	Shared     uint64 `json:"shared"`   // tmpfs and shared memory no group accounts for
	Kernel     uint64 `json:"kernel"`
	Other      uint64 `json:"other"` // in use, but not traceable to any of the above
	Cache      uint64 `json:"cache"` // file cache the kernel gives back when needed
	Free       uint64 `json:"free"`
	SwapUsed   uint64 `json:"swapUsed"`
	SwapTotal  uint64 `json:"swapTotal"`
	// Pressure is the share of the last 5 minutes in which some program waited for
	// memory, in percent; -1 when the kernel does not report it.
	Pressure float64      `json:"pressure"`
	OOMKills uint64       `json:"oomKills"` // programs killed for lack of memory since boot
	Groups   []MemGroup   `json:"groups"`
	Tips     []MemTip     `json:"tips"`
	PM2      []pm2.Daemon `json:"pm2,omitempty"` // PM2 daemons on the host itself

	growing map[string]MemGrowth // by container name
}

// Memory reads the report. selfID is the gate's own container id or a prefix of it.
func (c *Collector) Memory(selfID string) MemReport {
	list, stats, _ := c.Containers()
	names := make(map[string]string, len(list))
	self := ""
	for _, ct := range list {
		names[ct.ID] = ct.Name()
		if selfID != "" && strings.HasPrefix(ct.ID, selfID) {
			self = ct.Name()
		}
	}
	rep := readMemory(c.host, c.procs.proc, names, self)
	for i := range rep.Groups {
		// Without a limit of its own a container reports the host's memory.
		if g := &rep.Groups[i]; g.Kind == "container" && stats[g.Name].MemLimit < rep.Total {
			g.Limit = stats[g.Name].MemLimit
		}
	}
	rep.growing = c.MemGrowth()
	rep.Tips = memTips(&rep, stats)
	return rep
}

// SetMemLimit puts a container's new limit in its last sample: the next one may be half a
// minute away.
func (c *Collector) SetMemLimit(name string, limit uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if s, ok := c.latestCtr[name]; ok {
		s.MemLimit = limit
		c.latestCtr[name] = s
	}
}

// PM2Daemons lists the PM2 daemons running on the host itself.
func (c *Collector) PM2Daemons() []pm2.Daemon {
	r := &ProcReader{proc: c.procs.proc}
	_, daemons := r.memGroups(nil, "")
	return daemons
}

func readMemory(h *HostReader, proc string, names map[string]string, self string) MemReport {
	// Only read() is used, which touches none of the state the sampling loop owns.
	r := &ProcReader{proc: proc}
	groups, daemons := r.memGroups(names, self)
	m := h.meminfo()
	var s HostSample
	h.mem(&s)

	h.nameOwners(groups)

	rep := MemReport{Total: s.MemTotal, Used: s.MemUsed, SwapUsed: s.SwapUsed, SwapTotal: s.SwapTotal, Groups: groups,
		Pressure: memPressure(h.read("pressure/memory")), OOMKills: oomKills(h.read("vmstat")), PM2: daemons}
	avail := s.MemTotal - s.MemUsed
	rep.Free = min(m["MemFree"], avail)
	rep.Cache = avail - rep.Free

	// Each part takes at most what the parts before it left, so they always add up to
	// Used: the files are read one after another while memory keeps changing, and forked
	// processes can count the same private page twice.
	left := rep.Used
	take := func(v uint64) uint64 {
		v = min(v, left)
		left -= v
		return v
	}
	var ctr, prog, shared uint64
	for _, g := range groups {
		shared += g.Shared
		if g.Kind == "container" {
			ctr += g.Mem
		} else {
			prog += g.Mem
		}
	}
	rep.Containers = take(ctr)
	rep.Programs = take(prog)
	rep.Kernel = take(m["SUnreclaim"] + m["KernelStack"] + m["PageTables"] + m["Percpu"])
	if m["Shmem"] > shared {
		rep.Shared = take(m["Shmem"] - shared)
	}
	rep.Other = left
	return rep
}

func (r *ProcReader) memGroups(names map[string]string, self string) ([]MemGroup, []pm2.Daemon) {
	ents, err := os.ReadDir(r.proc)
	if err != nil {
		return []MemGroup{}, nil
	}
	// Seen from its own cgroup namespace, the gate's cgroup is "/" and names no container.
	selfCgroup := ""
	if pid, err := os.Readlink(r.proc + "/self"); err == nil && self != "" {
		if n, err := strconv.Atoi(pid); err == nil {
			selfCgroup = string(r.read(n, "cgroup"))
		}
	}
	procs := map[int]MemProc{}
	cgroups := map[int][]byte{}
	daemons := map[int]pm2.Daemon{}
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		p, ok := parseStatus(r.read(pid, "status"))
		if !ok { // a kernel thread, or gone since the listing
			continue
		}
		p.PID = pid
		procs[pid] = p
		cgroups[pid] = r.read(pid, "cgroup")
		if strings.HasPrefix(p.Name, "PM2 v") && containerID(cgroups[pid]) == "" {
			if m := pm2Title.FindStringSubmatch(cmdline(r.read(pid, "cmdline"))); m != nil {
				daemons[pid] = pm2.Daemon{PID: pid, UID: p.uid, GID: p.gid, Home: m[1]}
			}
		}
	}

	byID := map[string]*MemGroup{}
	for pid, p := range procs {
		g := MemGroup{Kind: "container"}
		cg := cgroups[pid]
		if id := containerID(cg); id != "" {
			g.Name = id[:12]
			if nm, ok := names[id]; ok {
				g.Name = nm
			} else {
				g.ownerUID = userManager(cg)
			}
			g.Self = self != "" && g.Name == self
		} else if selfCgroup != "" && string(cg) == selfCgroup {
			g.Name, g.Self = self, true
		} else if app := pm2App(procs, daemons, pid); app != 0 {
			// All of PM2's apps share its service, which alone would say little.
			g.Kind, g.App, g.Daemon, g.Name = "pm2", app, procs[app].ppid, strconv.Itoa(app)
		} else if g.Kind, g.Name = cgroupUnit(cg); g.Name == "" {
			g.Kind, g.Name = "program", p.Name
		}
		g.ID = g.Kind + "/" + g.Name
		if byID[g.ID] == nil {
			byID[g.ID] = &g
		}
		t := byID[g.ID]
		t.Count++
		t.Mem += p.Mem
		t.Swap += p.Swap
		// Processes of one program map the same segments (PostgreSQL's buffers, say), so
		// the largest mapping stands for all of them.
		t.Shared = max(t.Shared, p.shared)
		t.Procs = append(t.Procs, p)
	}
	out := make([]MemGroup, 0, len(byID))
	for _, g := range byID {
		g.Mem += g.Shared
		if g.Mem+g.Swap == 0 {
			continue
		}
		slices.SortFunc(g.Procs, func(a, b MemProc) int {
			return cmp.Or(cmp.Compare(b.Mem+b.Swap, a.Mem+a.Swap), cmp.Compare(a.PID, b.PID))
		})
		g.Procs = g.Procs[:min(len(g.Procs), maxGroupProcs)]
		for i := range g.Procs {
			g.Procs[i].Cmd = cmdline(r.read(g.Procs[i].PID, "cmdline"))
		}
		if g.Kind == "pm2" { // its largest process says more than a wrapper such as npm
			g.Name = cmp.Or(g.Procs[0].Cmd, g.Procs[0].Name)
		}
		out = append(out, *g)
	}
	slices.SortFunc(out, func(a, b MemGroup) int {
		return cmp.Or(cmp.Compare(b.Mem+b.Swap, a.Mem+a.Swap), cmp.Compare(a.ID, b.ID))
	})
	return out, limitDaemons(slices.Collect(maps.Values(daemons)))
}

// limitDaemons picks the daemons to ask, root's and other system users' first, so one
// user's many daemons cannot crowd out the rest.
func limitDaemons(all []pm2.Daemon) []pm2.Daemon {
	slices.SortFunc(all, func(a, b pm2.Daemon) int { return cmp.Or(cmp.Compare(a.UID, b.UID), cmp.Compare(a.PID, b.PID)) })
	var out []pm2.Daemon
	perUser := map[int]int{}
	for _, d := range all {
		if len(out) < maxDaemons && perUser[d.UID] < maxDaemonsPerUser {
			perUser[d.UID]++
			out = append(out, d)
		}
	}
	return out
}

var pm2Title = regexp.MustCompile(`^PM2 v[^ ]+: God Daemon \((/[^)]*)\)$`)

// pm2App returns the process PM2 started that pid is, or descends from; 0 for none.
func pm2App(procs map[int]MemProc, daemons map[int]pm2.Daemon, pid int) int {
	for range 64 { // parents read at different moments could form a loop
		p, ok := procs[pid]
		if !ok {
			return 0
		}
		if _, ok := daemons[p.ppid]; ok {
			return pid
		}
		pid = p.ppid
	}
	return 0
}

// memPressure reads "some avg300" from /proc/pressure/memory.
func memPressure(b []byte) float64 {
	for line := range strings.Lines(string(b)) {
		if rest, ok := strings.CutPrefix(line, "some "); ok {
			for _, f := range strings.Fields(rest) {
				if v, ok := strings.CutPrefix(f, "avg300="); ok {
					if x, err := strconv.ParseFloat(v, 64); err == nil {
						return x
					}
				}
			}
		}
	}
	return -1
}

func oomKills(vmstat []byte) uint64 {
	for line := range strings.Lines(string(vmstat)) {
		if v, ok := strings.CutPrefix(line, "oom_kill "); ok {
			n, _ := strconv.ParseUint(strings.TrimSpace(v), 10, 64)
			return n
		}
	}
	return 0
}

// parseStatus reads /proc/[pid]/status. ok is false for kernel threads, which have no
// memory of their own.
func parseStatus(b []byte) (p MemProc, ok bool) {
	var rss uint64
	split := false
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		k, v, found := strings.Cut(sc.Text(), ":")
		if !found {
			continue
		}
		v = strings.TrimSpace(v)
		switch k {
		case "Name":
			p.Name = v
			continue
		case "PPid":
			p.ppid, _ = strconv.Atoi(v)
			continue
		case "Uid": // real, effective, saved, filesystem
			f := strings.Fields(v)
			if len(f) > 1 {
				p.uid, _ = strconv.Atoi(f[1])
			}
			continue
		case "Gid":
			f := strings.Fields(v)
			if len(f) > 1 {
				p.gid, _ = strconv.Atoi(f[1])
			}
			continue
		case "VmRSS", "RssAnon", "RssShmem", "VmSwap":
		default:
			continue
		}
		kb, _ := strconv.ParseUint(strings.TrimSuffix(v, " kB"), 10, 64)
		switch k {
		case "VmRSS":
			rss, ok = kb*1024, true
		case "RssAnon":
			p.Mem, split = kb*1024, true
		case "RssShmem":
			p.shared = kb * 1024
		case "VmSwap":
			p.Swap = kb * 1024
		}
	}
	if !split { // Linux before 4.5 has only the total
		p.Mem = rss
	}
	return p, ok
}

// cgroupUnit names the systemd service, user service or login session in /proc/[pid]/cgroup. Like
// containerID it looks at path segments, since the path may be relative to the gate's own
// cgroup ("/../nginx.service").
func cgroupUnit(b []byte) (kind, name string) {
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		f := strings.SplitN(sc.Text(), ":", 3) // "hierarchy:controllers:path"
		if len(f) < 3 {
			continue
		}
		segs := strings.Split(f[2], "/")
		slices.Reverse(segs)
		for i, s := range segs {
			// user@1000.service holds whatever that user runs outside a service.
			if strings.HasPrefix(s, "session-") && strings.HasSuffix(s, ".scope") || strings.HasPrefix(s, "user@") {
				return "session", "Login sessions"
			}
			if nm, ok := strings.CutSuffix(s, ".service"); ok && nm != "" {
				// A service below user@N.service belongs to that user's own systemd, and
				// its name is whatever that user chose.
				kind = "service"
				if slices.ContainsFunc(segs[i+1:], func(p string) bool { return strings.HasPrefix(p, "user@") }) {
					kind = "user-service"
				}
				return kind, unescapeUnit(nm)
			}
		}
	}
	return "", ""
}

// userManager is the user id in "user@<uid>.service", the systemd that runs a user's own
// units: a rootless Docker and its containers are below it.
func userManager(b []byte) string {
	for seg := range strings.SplitSeq(strings.TrimSpace(string(b)), "/") {
		if v, ok := strings.CutPrefix(seg, "user@"); ok {
			if uid, ok := strings.CutSuffix(v, ".service"); ok {
				if _, err := strconv.ParseUint(uid, 10, 32); err == nil {
					return uid
				}
			}
		}
	}
	return ""
}

// nameOwners gives containers of a user's own Docker that user's name.
func (h *HostReader) nameOwners(groups []MemGroup) {
	var names map[string]string
	for i := range groups {
		g := &groups[i]
		if g.ownerUID == "" {
			continue
		}
		if names == nil {
			names = map[string]string{}
			b, _ := os.ReadFile(filepath.Join(h.root, "etc/passwd"))
			for line := range strings.Lines(string(b)) {
				if f := strings.Split(line, ":"); len(f) > 2 && f[0] != "" {
					names[f[2]] = f[0]
				}
			}
		}
		// A user from a directory service is not in the file.
		g.Owner = cmp.Or(names[g.ownerUID], "user "+g.ownerUID)
	}
}

// unescapeUnit undoes systemd's \xNN escapes ("my\x2dapp" is "my-app").
func unescapeUnit(s string) string {
	var out strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) && s[i+1] == 'x' {
			if v, err := strconv.ParseUint(s[i+2:i+4], 16, 8); err == nil {
				out.WriteByte(byte(v))
				i += 3
				continue
			}
		}
		out.WriteByte(s[i])
	}
	return out.String()
}
