package metrics

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const mb = 1024 * 1024

type fakeProc struct {
	pid               int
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
		st := "Name:\t" + p.name + "\nUmask:\t0022\n"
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

func TestCgroupUnit(t *testing.T) {
	for in, want := range map[string]string{
		"0::/system.slice/nginx.service":                                         "service nginx",
		"0::/../nginx.service":                                                   "service nginx",
		"0::/../system-postgresql.slice/postgresql@16-main.service":              "service postgresql@16-main",
		"0::/system.slice/my\\x2dapp.service/worker":                             "service my-app",
		"0::/user.slice/user-1000.slice/session-3.scope":                         "session Login sessions",
		"0::/user.slice/user-1000.slice/user@1000.service/app.slice/web.service": "service web",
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
	p, _, ok := parseStatus([]byte("Name:\tx\nVmRSS:\t2048 kB\nVmSwap:\t1024 kB\n"))
	if !ok || p.Mem != 2*mb || p.Swap != mb {
		t.Errorf("got %+v %v", p, ok)
	}
}
