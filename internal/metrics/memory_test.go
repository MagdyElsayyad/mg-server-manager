package metrics

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"servergate/internal/pm2"
)

const mb = 1024 * 1024

type fakeProc struct {
	pid, ppid, uid    int
	name, cmd, cgroup string
	anon, shmem, swap int // MB
	kernel            bool
}

func writeProc(t *testing.T, meminfo string, procs []fakeProc) string {
	t.Helper()
	dir := t.TempDir()
	put := func(p, s string) {
		p = filepath.Join(dir, p)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	put("meminfo", meminfo)
	for _, p := range procs {
		d := fmt.Sprint(p.pid)
		st := "Name:\t" + p.name + fmt.Sprintf("\nPPid:\t%d\nUid:\t%d\t%d\t%d\t%d\nGid:\t7\t%d\t7\t7\n", p.ppid, p.uid, p.uid, p.uid, p.uid, p.uid+1)
		if !p.kernel {
			st += fmt.Sprintf("VmRSS:\t%d kB\nRssAnon:\t%d kB\nRssFile:\t4096 kB\nRssShmem:\t%d kB\nVmSwap:\t%d kB\n",
				(p.anon+p.shmem+4)*1024, p.anon*1024, p.shmem*1024, p.swap*1024)
		}
		put(d+"/status", st)
		put(d+"/cgroup", "0::"+p.cgroup+"\n")
		put(d+"/cmdline", strings.ReplaceAll(p.cmd, " ", "\x00")+"\x00")
	}
	if err := os.Mkdir(filepath.Join(dir, "999"), 0o755); err != nil { // exited during the scan
		t.Fatal(err)
	}
	return dir
}

func meminfoMB(kv ...any) string {
	var b strings.Builder
	for i := 0; i < len(kv); i += 2 {
		fmt.Fprintf(&b, "%s: %d kB\n", kv[i], kv[i+1].(int)*1024)
	}
	return b.String()
}

func TestMemoryReport(t *testing.T) {
	db, own := strings.Repeat("a", 64), strings.Repeat("b", 64)
	dir := writeProc(t, meminfoMB("MemTotal", 8000, "MemFree", 400, "MemAvailable", 2600, "Shmem", 250,
		"SUnreclaim", 180, "KernelStack", 20, "PageTables", 100, "SwapTotal", 4000, "SwapFree", 300), []fakeProc{
		{pid: 2, name: "kthreadd", cgroup: "/", kernel: true},
		// Paths as the gate sees them from inside its own cgroup namespace.
		{pid: 10, name: "node", cmd: "node /srv/a/main.js", cgroup: "/../pm2-me.service", anon: 300, swap: 900},
		{pid: 11, name: "node", cmd: "node /srv/b/main.js", cgroup: "/../pm2-me.service", anon: 500},
		{pid: 20, name: "postgres", cmd: "postgres", cgroup: "/../docker-" + db + ".scope", anon: 10, shmem: 130},
		{pid: 21, name: "postgres", cmd: "postgres: writer", cgroup: "/../docker-" + db + ".scope", anon: 5, shmem: 120},
		{pid: 30, name: "gate", cmd: "/gate", cgroup: "/", anon: 12},
		{pid: 40, name: "bash", cmd: "-bash", cgroup: "/../../user.slice/user-1000.slice/session-7.scope", anon: 3},
		{pid: 41, name: "bash", cmd: "-bash", cgroup: "/../../user.slice/user-1000.slice/session-9.scope", anon: 4},
	})
	if err := os.Symlink("30", filepath.Join(dir, "self")); err != nil {
		t.Fatal(err)
	}
	rep := readMemory(NewHostReader(dir, dir), dir, map[string]string{db: "db", own: "gate"}, "gate")

	type row struct {
		kind, name        string
		mem, swap, shared uint64
		count             int
	}
	want := []row{
		{"service", "pm2-me", 800, 900, 0, 2},
		{"container", "db", 145, 0, 130, 2}, // shared buffers once, not per process
		{"container", "gate", 12, 0, 0, 1},  // its own cgroup shows as "/"
		{"session", "Login sessions", 7, 0, 0, 2},
	}
	if len(rep.Groups) != len(want) {
		t.Fatalf("groups = %+v", rep.Groups)
	}
	for i, w := range want {
		g := rep.Groups[i]
		if got := (row{g.Kind, g.Name, g.Mem / mb, g.Swap / mb, g.Shared / mb, g.Count}); got != w {
			t.Errorf("group %d = %+v, want %+v", i, got, w)
		}
	}
	// Swapped memory counts in the ranking: a has less RAM than b but holds more in all.
	if p := rep.Groups[0].Procs; p[0].PID != 10 || p[0].Cmd != "node /srv/a/main.js" {
		t.Errorf("processes = %+v", p)
	}

	parts := map[string][2]uint64{
		"used": {rep.Used, 5400}, "containers": {rep.Containers, 157}, "programs": {rep.Programs, 807},
		"kernel": {rep.Kernel, 300}, "shared": {rep.Shared, 120}, "other": {rep.Other, 4016},
		"cache": {rep.Cache, 2200}, "free": {rep.Free, 400}, "swap": {rep.SwapUsed, 3700},
	}
	for k, v := range parts {
		if v[0]/mb != v[1] {
			t.Errorf("%s = %d MB, want %d", k, v[0]/mb, v[1])
		}
	}
}

func TestMemoryPartsNeverExceedUsed(t *testing.T) {
	// Forked workers count the pages they still share as private, each on its own.
	dir := writeProc(t, meminfoMB("MemTotal", 1000, "MemFree", 500, "MemAvailable", 700, "Shmem", 50, "SUnreclaim", 40), []fakeProc{
		{pid: 1, name: "a", cgroup: "/a.service", anon: 200},
		{pid: 2, name: "a", cgroup: "/a.service", anon: 200},
	})
	r := readMemory(NewHostReader(dir, dir), dir, nil, "")
	if sum := r.Containers + r.Programs + r.Kernel + r.Shared + r.Other; sum != r.Used || r.Used+r.Cache+r.Free != r.Total {
		t.Errorf("parts do not add up: %+v", r)
	}
}

// Each app PM2 runs is a group of its own, together with what it started.
func TestMemoryPM2Apps(t *testing.T) {
	pm := "/../pm2-me.service"
	dir := writeProc(t, meminfoMB("MemTotal", 8000, "MemAvailable", 2000), []fakeProc{
		{pid: 100, ppid: 1, uid: 1000, name: "PM2 v7.0.4: God", cmd: "PM2 v7.0.4: God Daemon (/home/me/.pm2)", cgroup: pm, anon: 30},
		{pid: 110, ppid: 100, name: "bun", cmd: "bun next start", cgroup: pm, anon: 2},
		{pid: 111, ppid: 110, name: "node", cmd: "node next start", cgroup: pm, anon: 250, swap: 800},
		{pid: 120, ppid: 100, name: "node", cmd: "node api.js", cgroup: pm, anon: 300},
		// Anyone can name a process like this; without the daemon's title it is none.
		{pid: 130, ppid: 1, name: "PM2 v1", cmd: "PM2 v1 fake", cgroup: "/../x.service", anon: 5},
		{pid: 131, ppid: 130, name: "sh", cmd: "sh", cgroup: "/../x.service", anon: 1},
	})
	r := readMemory(NewHostReader(dir, dir), dir, nil, "")
	var got []string
	for _, g := range r.Groups {
		got = append(got, fmt.Sprintf("%s %s %d+%d x%d", g.ID, g.Name, g.Mem/mb, g.Swap/mb, g.Count))
	}
	want := "pm2/110 node next start 252+800 x2; pm2/120 node api.js 300+0 x1; service/pm2-me pm2-me 30+0 x1; service/x x 6+0 x2"
	if s := strings.Join(got, "; "); s != want {
		t.Errorf("got  %s\nwant %s", s, want)
	}
	if r.Groups[0].Daemon != 100 || r.Groups[1].Daemon != 100 {
		t.Errorf("apps of the wrong daemon: %+v", r.Groups)
	}
	if len(r.PM2) != 1 || r.PM2[0].Home != "/home/me/.pm2" || r.PM2[0].UID != 1000 || r.PM2[0].GID != 1001 || r.PM2[0].PID != 100 {
		t.Errorf("daemons %+v", r.PM2)
	}
}

// The gate asks each daemon from a container of its own, so their number is bounded.
func TestLimitDaemons(t *testing.T) {
	all := []pm2.Daemon{{PID: 1, UID: 0}}
	for i := range 20 {
		all = append(all, pm2.Daemon{PID: 100 + i, UID: 1000})
	}
	all = append(all, pm2.Daemon{PID: 500, UID: 1001})
	var got []int
	for _, d := range limitDaemons(all) {
		got = append(got, d.PID)
	}
	if s := fmt.Sprint(got); s != "[1 100 101 500]" {
		t.Errorf("asked %s", s)
	}
}

func TestPressureAndOOM(t *testing.T) {
	if p := memPressure([]byte("some avg10=1.00 avg60=2.00 avg300=3.25 total=9\nfull avg10=0.00 avg60=0.00 avg300=0.10 total=1\n")); p != 3.25 {
		t.Errorf("pressure %v", p)
	}
	if p := memPressure(nil); p != -1 {
		t.Errorf("missing pressure %v", p)
	}
	if n := oomKills([]byte("pgfault 12\noom_kill 3\n")); n != 3 {
		t.Errorf("oom kills %v", n)
	}
}

func TestMemTips(t *testing.T) {
	g := func(id string, mem, swap, limit uint64) MemGroup {
		kind, name, _ := strings.Cut(id, "/")
		return MemGroup{ID: id, Kind: kind, Name: name, Mem: mem * mb, Swap: swap * mb, Limit: limit * mb, Self: name == "gate"}
	}
	seen := map[string]CtrSample{"db": {}, "web": {}, "gate": {}, "tight": {}}
	for _, c := range []struct {
		name string
		r    MemReport
		want string
	}{
		{"quiet", MemReport{Total: 100, Used: 50, SwapTotal: 100, Groups: []MemGroup{g("container/tight", 50, 0, 100)}}, ""},
		{"swap full, nobody waits", MemReport{Total: 100, Used: 50, SwapTotal: 100, SwapUsed: 93}, "swap-full:info"},
		{"swap full and waiting", MemReport{Total: 100, Used: 95, SwapTotal: 100, SwapUsed: 93, Pressure: 30}, "pressure:critical low:warning swap-full:warning"},
		{"no pressure figure", MemReport{Total: 100, Used: 85, Pressure: -1, OOMKills: 2}, "no-swap:info oom:info"},
		{"groups", MemReport{Total: 100, Used: 50, SwapTotal: 100, Groups: []MemGroup{
			g("pm2/7", 250, 800, 0), g("container/web", 100, 210, 0), g("service/x", 1, 900, 0), g("container/gate", 1, 300, 0),
			g("container/tight", 90, 0, 100), g("container/db", 10, 5, 0)}},
			"near-limit:warning:container/tight swapped:info:pm2/7 swapped:info:container/web no-limit:info:container/web,container/db"},
	} {
		var got []string
		for _, x := range memTips(&c.r, seen) {
			s := x.Rule + ":" + x.Level
			if len(x.Groups) > 0 {
				s += ":" + strings.Join(x.Groups, ",")
			}
			got = append(got, s)
		}
		if s := strings.Join(got, " "); s != c.want {
			t.Errorf("%s: got %q, want %q", c.name, s, c.want)
		}
	}
}

func TestCgroupUnit(t *testing.T) {
	for in, want := range map[string]string{
		"0::/system.slice/nginx.service":                                         "service nginx",
		"0::/../nginx.service":                                                   "service nginx",
		"0::/../system-postgresql.slice/postgresql@16-main.service":              "service postgresql@16-main",
		"0::/system.slice/my\\x2dapp.service/worker":                             "service my-app",
		"0::/user.slice/user-1000.slice/session-3.scope":                         "session Login sessions",
		"0::/user.slice/user-1000.slice/user@1000.service/app.slice/web.service": "user-service web",
		"12:cpu,cpuacct:/\n1:name=systemd:/system.slice/ssh.service\n0::/":       "service ssh",
		"0::/user.slice/user-1000.slice/user@1000.service/init.scope":            "session Login sessions",
		"0::/init.scope": " ",
		"0::/":           " ",
		"":               " ",
	} {
		if k, n := cgroupUnit([]byte(in)); k+" "+n != want {
			t.Errorf("cgroupUnit(%q) = %q %q, want %q", in, k, n, want)
		}
	}
}

func TestParseStatusOldKernel(t *testing.T) {
	p, ok := parseStatus([]byte("Name:\tx\nVmRSS:\t2048 kB\nVmSwap:\t1024 kB\n"))
	if !ok || p.Mem != 2*mb || p.Swap != mb {
		t.Errorf("got %+v %v", p, ok)
	}
}

// A rootless Docker's containers are below its user's systemd, and the gate's own Docker
// does not know them.
func TestMemoryOfAnotherUsersDocker(t *testing.T) {
	a, b, own := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
	rootless := func(uid, id string) string {
		return "/../../user.slice/user-" + uid + ".slice/user@" + uid + ".service/user.slice/docker-" + id + ".scope"
	}
	proc := writeProc(t, meminfoMB("MemTotal", 8000, "MemAvailable", 4000, "SwapTotal", 4000, "SwapFree", 3000), []fakeProc{
		{pid: 10, name: "postgres", uid: 232000, cgroup: rootless("100", a), anon: 50, swap: 600},
		{pid: 11, name: "redis", uid: 300000, cgroup: rootless("1234", b), anon: 20},
		{pid: 12, name: "nginx", cgroup: "/../docker-" + own + ".scope", anon: 10},
	})
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "etc/passwd"), []byte("jobs:x:100:105::/var/lib/jobs:/bin/false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rep := readMemory(NewHostReader(proc, root), proc, map[string]string{own: "web"}, "")
	got := map[string]string{}
	for _, g := range rep.Groups {
		if g.Kind != "container" {
			t.Errorf("%s is a %s, not a container", g.Name, g.Kind)
		}
		got[g.Name] = g.Owner
	}
	want := map[string]string{a[:12]: "jobs", b[:12]: "user 1234", "web": ""}
	for name, owner := range want {
		if got[name] != owner {
			t.Errorf("owner of %s = %q, want %q (%v)", name, got[name], owner, got)
		}
	}
	// Nothing here can restart a container that another Docker runs.
	for _, tip := range memTips(&rep, nil) {
		if tip.Rule == "swapped" {
			t.Errorf("tip to restart %v", tip.Groups)
		}
	}
}
