package metrics

import (
	"bufio"
	"bytes"
	"cmp"
	"os"
	"slices"
	"strconv"
	"strings"
)

// Where the host's memory is, read from /proc when someone asks: nothing here runs with
// the regular samples or is kept.
//
// A program's memory is its private (anonymous) RAM and what the kernel moved to swap.
// Resident size, used elsewhere for a quick ranking, also counts files the kernel can
// drop at any moment and counts shared memory once per process.

const maxGroupProcs = 25

type MemProc struct {
	PID  int    `json:"pid"`
	Name string `json:"name"`
	Cmd  string `json:"cmd,omitempty"`
	Mem  uint64 `json:"mem"`
	Swap uint64 `json:"swap"`
}

// MemGroup is the processes of one container, systemd service, or, for the rest, one
// login session or program name.
type MemGroup struct {
	Kind   string    `json:"kind"` // container, service, session or program
	Name   string    `json:"name"`
	Mem    uint64    `json:"mem"` // private memory of its processes, plus Shared
	Swap   uint64    `json:"swap"`
	Shared uint64    `json:"shared"` // memory its processes share, counted once
	Count  int       `json:"count"`
	Procs  []MemProc `json:"procs"` // largest first, at most maxGroupProcs
}

// MemReport splits the host's memory. Containers, Programs, Shared, Kernel and Other make
// up Used, the same figure as HostSample.MemUsed; Used, Cache and Free make up Total.
type MemReport struct {
	Total      uint64     `json:"total"`
	Used       uint64     `json:"used"`
	Containers uint64     `json:"containers"`
	Programs   uint64     `json:"programs"` // everything outside containers
	Shared     uint64     `json:"shared"`   // tmpfs and shared memory no group accounts for
	Kernel     uint64     `json:"kernel"`
	Other      uint64     `json:"other"` // in use, but not traceable to any of the above
	Cache      uint64     `json:"cache"` // file cache the kernel gives back when needed
	Free       uint64     `json:"free"`
	SwapUsed   uint64     `json:"swapUsed"`
	SwapTotal  uint64     `json:"swapTotal"`
	Groups     []MemGroup `json:"groups"`
}

// Memory reads the report. selfID is the gate's own container id or a prefix of it.
func (c *Collector) Memory(selfID string) MemReport {
	list, _, _ := c.Containers()
	names := make(map[string]string, len(list))
	self := ""
	for _, ct := range list {
		names[ct.ID] = ct.Name()
		if selfID != "" && strings.HasPrefix(ct.ID, selfID) {
			self = ct.Name()
		}
	}
	return readMemory(c.host, c.procs.proc, names, self)
}

func readMemory(h *HostReader, proc string, names map[string]string, self string) MemReport {
	// Only read() is used, which touches none of the state the sampling loop owns.
	r := &ProcReader{proc: proc}
	groups := r.memGroups(names, self)
	m := h.meminfo()
	var s HostSample
	h.mem(&s)

	rep := MemReport{Total: s.MemTotal, Used: s.MemUsed, SwapUsed: s.SwapUsed, SwapTotal: s.SwapTotal, Groups: groups}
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

func (r *ProcReader) memGroups(names map[string]string, self string) []MemGroup {
	ents, err := os.ReadDir(r.proc)
	if err != nil {
		return []MemGroup{}
	}
	// Seen from its own cgroup namespace, the gate's cgroup is "/" and names no container.
	selfCgroup := ""
	if pid, err := os.Readlink(r.proc + "/self"); err == nil && self != "" {
		if n, err := strconv.Atoi(pid); err == nil {
			selfCgroup = string(r.read(n, "cgroup"))
		}
	}
	type key struct{ kind, name string }
	byKey := map[key]*MemGroup{}
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		p, shm, ok := parseStatus(r.read(pid, "status"))
		if !ok { // a kernel thread, or gone since the listing
			continue
		}
		p.PID = pid
		var k key
		cg := r.read(pid, "cgroup")
		if id := containerID(cg); id != "" {
			k = key{"container", id[:12]}
			if nm, ok := names[id]; ok {
				k.name = nm
			}
		} else if selfCgroup != "" && string(cg) == selfCgroup {
			k = key{"container", self}
		} else if k.kind, k.name = cgroupUnit(cg); k.name == "" {
			k = key{"program", p.Name}
		}
		g := byKey[k]
		if g == nil {
			g = &MemGroup{Kind: k.kind, Name: k.name}
			byKey[k] = g
		}
		g.Count++
		g.Mem += p.Mem
		g.Swap += p.Swap
		// Processes of one program map the same segments (PostgreSQL's buffers, say), so
		// the largest mapping stands for all of them.
		g.Shared = max(g.Shared, shm)
		g.Procs = append(g.Procs, p)
	}
	out := make([]MemGroup, 0, len(byKey))
	for _, g := range byKey {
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
		out = append(out, *g)
	}
	slices.SortFunc(out, func(a, b MemGroup) int {
		return cmp.Or(cmp.Compare(b.Mem+b.Swap, a.Mem+a.Swap), cmp.Compare(a.Name, b.Name))
	})
	return out
}

// parseStatus reads /proc/[pid]/status. ok is false for kernel threads, which have no
// memory of their own.
func parseStatus(b []byte) (p MemProc, shared uint64, ok bool) {
	var rss uint64
	split := false
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		k, v, found := strings.Cut(sc.Text(), ":")
		if !found {
			continue
		}
		v = strings.TrimSpace(v)
		if k == "Name" {
			p.Name = v
			continue
		}
		switch k {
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
			shared = kb * 1024
		case "VmSwap":
			p.Swap = kb * 1024
		}
	}
	if !split { // Linux before 4.5 has only the total
		p.Mem = rss
	}
	return p, shared, ok
}

// cgroupUnit names the systemd service or login session in /proc/[pid]/cgroup. Like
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
		for _, s := range segs {
			// user@1000.service holds whatever that user runs outside a service.
			if strings.HasPrefix(s, "session-") && strings.HasSuffix(s, ".scope") || strings.HasPrefix(s, "user@") {
				return "session", "Login sessions"
			}
			if nm, ok := strings.CutSuffix(s, ".service"); ok && nm != "" {
				return "service", unescapeUnit(nm)
			}
		}
	}
	return "", ""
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
