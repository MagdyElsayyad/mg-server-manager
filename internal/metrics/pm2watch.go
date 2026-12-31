package metrics

import (
	"bytes"
	"cmp"
	"hash/fnv"
	"maps"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"

	"servergate/internal/pm2"
)

// maxPM2Apps is how many processes of one PM2 daemon are watched.
const maxPM2Apps = 200

// PM2Proc is a process a PM2 daemon started itself: an app, or one worker of an app in
// cluster mode.
type PM2Proc struct {
	PID    int
	Start  uint64 // tells a reused PID from the process that had it before
	Daemon int    // the daemon's PID
	Script string // the base name of what it runs: arguments can hold secrets
	Cmd    uint64 // a hash of the whole command line
	Boot   bool   // just started, and still PM2's wrapper: the command is not the app's own
}

// PM2Watch follows the processes PM2 daemons start, cheaply enough for every sample: it
// lists /proc, and reads only processes that are new and those it follows.
type PM2Watch struct {
	r       *ProcReader
	looks   map[int]int // how often a process was seen, up to 2
	daemons map[int]watched[pm2.Daemon]
	apps    map[int]PM2Proc
}

type watched[T any] struct {
	start uint64
	v     T
}

func (c *Collector) PM2Watch() *PM2Watch { return NewPM2Watch(c.procs.proc) }

func NewPM2Watch(proc string) *PM2Watch {
	return &PM2Watch{r: &ProcReader{proc: proc}, looks: map[int]int{}, daemons: map[int]watched[pm2.Daemon]{}, apps: map[int]PM2Proc{}}
}

// Look returns the daemons and the processes they started, ordered by PID. ok is false
// when /proc could not be read.
func (w *PM2Watch) Look() (daemons []pm2.Daemon, apps []PM2Proc, ok bool) {
	ents, err := os.ReadDir(w.r.proc)
	if err != nil {
		return nil, nil, false
	}
	type info struct {
		name  string
		ppid  int
		start uint64
		again bool // seen at the last look too
	}
	fresh := map[int]info{}
	looks := make(map[int]int, len(w.looks))
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		n := w.looks[pid]
		_, isDaemon := w.daemons[pid]
		_, isApp := w.apps[pid]
		// Twice, because a process takes a moment to get its title: PM2's daemon starts as
		// "node", and so do its apps.
		if n < 2 || isDaemon || isApp {
			name, ppid, start, ok := parseParent(w.r.read(pid, "stat"))
			if !ok {
				continue
			}
			if d, ok := w.daemons[pid]; ok && d.start != start {
				delete(w.daemons, pid)
				n = 0
			}
			if a, ok := w.apps[pid]; ok && a.Start != start {
				delete(w.apps, pid)
				n = 0
			}
			if n < 2 {
				fresh[pid] = info{name, ppid, start, n > 0}
			}
		}
		looks[pid] = min(n+1, 2)
	}
	w.looks = looks
	gone := func(pid int) bool { return looks[pid] == 0 }
	maps.DeleteFunc(w.daemons, func(pid int, _ watched[pm2.Daemon]) bool { return gone(pid) })

	for pid, p := range fresh {
		if !strings.HasPrefix(p.name, "PM2 v") {
			continue
		}
		// Between fork and exec an app still looks like the daemon that starts it.
		if _, ok := w.daemons[p.ppid]; ok || strings.HasPrefix(fresh[p.ppid].name, "PM2 v") {
			continue
		}
		m := pm2Title.FindStringSubmatch(cmdline(w.r.read(pid, "cmdline")))
		if m == nil || containerID(w.r.read(pid, "cgroup")) != "" {
			continue
		}
		st, _ := parseStatus(w.r.read(pid, "status"))
		w.daemons[pid] = watched[pm2.Daemon]{p.start, pm2.Daemon{PID: pid, UID: st.uid, GID: st.gid, Home: m[1]}}
	}
	for _, d := range w.daemons {
		daemons = append(daemons, d.v)
	}
	daemons = limitDaemons(daemons)
	count := map[int]int{}
	for _, d := range daemons {
		count[d.PID] = 0
	}
	maps.DeleteFunc(w.apps, func(pid int, a PM2Proc) bool {
		_, ok := count[a.Daemon]
		return gone(pid) || !ok
	})
	for _, a := range w.apps {
		count[a.Daemon]++
	}
	for pid, p := range fresh {
		n, ok := count[p.ppid]
		_, known := w.apps[pid]
		if !ok || !known && n >= maxPM2Apps {
			continue
		}
		cmd := bytes.TrimRight(w.r.read(pid, "cmdline"), "\x00 ")
		if len(cmd) == 0 || pm2Chore(cmd) {
			continue
		}
		h := fnv.New64a()
		_, _ = h.Write(cmd)
		if !known {
			count[p.ppid]++
		}
		w.apps[pid] = PM2Proc{PID: pid, Start: p.start, Daemon: p.ppid, Script: scriptName(cmd), Cmd: h.Sum64(), Boot: !p.again && pm2Boot(cmd)}
	}
	apps = slices.SortedFunc(maps.Values(w.apps), func(a, b PM2Proc) int { return cmp.Compare(a.PID, b.PID) })
	return daemons, apps, true
}

// parseParent reads the parent and the start time from /proc/[pid]/stat. ok is false for a
// process that has ended and only waits for its parent to notice.
func parseParent(b []byte) (name string, ppid int, start uint64, ok bool) {
	name, _, start, _, ok = parseStat(b)
	if !ok {
		return
	}
	f := bytes.Fields(b[bytes.LastIndexByte(b, ')')+1:])
	ppid, _ = strconv.Atoi(string(f[1]))
	return name, ppid, start, f[0][0] != 'Z' && f[0][0] != 'X'
}

// pm2Boot reports whether cmd is PM2's wrapper around a Node app, or the daemon's copy
// that is about to become an app. Both last a fraction of a second.
func pm2Boot(cmd []byte) bool {
	return bytes.Contains(cmd, []byte("/ProcessContainer")) || pm2Title.Match(cmd)
}

// pm2Chore reports whether cmd is something the daemon runs for itself: git, to show an
// app's version, and ps, to stop what an app started.
func pm2Chore(cmd []byte) bool {
	a := bytes.SplitN(cmd, []byte{0}, 4)
	switch path.Base(string(a[0])) {
	case "git", "ps":
		return true
	case "sh":
		return len(a) > 2 && string(a[1]) == "-c" && bytes.HasPrefix(a[2], []byte("git "))
	}
	return false
}

var scriptExts = []string{".js", ".mjs", ".cjs", ".ts", ".mts", ".cts", ".jsx", ".tsx", ".py", ".rb", ".php", ".pl", ".sh", ".jar", ".lua"}

// scriptName is the base name of the script in a command line, or of the program when
// there is none. Nothing else of the command line is given: it can hold secrets.
func scriptName(cmd []byte) string {
	// A process that sets its own title has it as one string with spaces.
	args := strings.FieldsFunc(string(cmd), func(r rune) bool { return r == 0 || r == ' ' })
	if len(args) == 0 {
		return ""
	}
	// PM2 names a Node app "node <path>", and the path may have no extension (bin/www).
	if len(args) > 1 && path.Base(args[0]) == "node" && strings.HasPrefix(args[1], "/") {
		return path.Base(args[1])
	}
	for _, a := range args {
		if !strings.HasPrefix(a, "-") && !strings.Contains(a, "=") && slices.Contains(scriptExts, path.Ext(a)) {
			return path.Base(a)
		}
	}
	return path.Base(args[0])
}
