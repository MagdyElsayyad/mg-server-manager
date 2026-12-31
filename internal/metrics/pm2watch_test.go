package metrics

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// putProc writes the files of one process. The spaces of cmd separate its arguments; a
// title set by the process itself (title) is one string.
func putProc(t testing.TB, dir string, pid, ppid int, start uint64, comm, cgroup, cmd string, title bool) {
	t.Helper()
	if !title {
		cmd = strings.ReplaceAll(cmd, " ", "\x00")
	}
	d := filepath.Join(dir, fmt.Sprint(pid))
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, s := range map[string]string{
		"stat":    fmt.Sprintf("%d (%s) S %d 1 1 0 -1 0 0 0 0 0 5 5 0 0 20 0 1 0 %d 1000 100 0\n", pid, comm, ppid, start),
		"status":  "Name:\t" + comm + fmt.Sprintf("\nPPid:\t%d\nUid:\t1000\t1000\t1000\t1000\nGid:\t1001\t1001\t1001\t1001\nVmRSS:\t100 kB\n", ppid),
		"cgroup":  "0::" + cgroup + "\n",
		"cmdline": cmd + "\x00",
	} {
		if err := os.WriteFile(filepath.Join(d, name), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func look(t *testing.T, w *PM2Watch) string {
	t.Helper()
	daemons, apps, ok := w.Look()
	if !ok {
		t.Fatal("/proc was not read")
	}
	var out []string
	for _, d := range daemons {
		out = append(out, fmt.Sprintf("daemon %d %d:%d %s", d.PID, d.UID, d.GID, d.Home))
	}
	for _, a := range apps {
		s := fmt.Sprintf("%d<%d %s", a.PID, a.Daemon, a.Script)
		if a.Boot {
			s += " boot"
		}
		out = append(out, s)
	}
	return strings.Join(out, "; ")
}

func TestPM2Watch(t *testing.T) {
	dir := t.TempDir()
	const cg, god = "/pm2-demo.service", "PM2 v6.0.5: God Daemon (/home/demo/.pm2)"
	id := strings.Repeat("a", 64)
	putProc(t, dir, 1, 0, 1, "systemd", "/init.scope", "/sbin/init", false)
	// Just started: neither the daemon nor its app has its title yet.
	putProc(t, dir, 100, 1, 10, "node", cg, "node /usr/lib/node_modules/pm2/lib/Daemon.js", false)
	putProc(t, dir, 110, 100, 11, "node", cg, "node /usr/lib/node_modules/pm2/lib/ProcessContainerFork.js --token hunter2", false)
	// PM2 inside a container belongs to that container.
	putProc(t, dir, 200, 1, 10, "PM2 v6.0.5: God", "/docker/"+id, god, true)
	putProc(t, dir, 210, 200, 10, "node", "/docker/"+id, "node /app/x.js", true)

	w := NewPM2Watch(dir)
	if got := look(t, w); got != "" {
		t.Errorf("before the daemon has its title: %q", got)
	}
	putProc(t, dir, 100, 1, 10, "PM2 v6.0.5: God", cg, god, true)
	putProc(t, dir, 110, 100, 11, "node", cg, "node /srv/demo/api.js", true)
	putProc(t, dir, 111, 110, 12, "sh", cg, "sh -c sleep 1", false)                 // an app's own child
	putProc(t, dir, 112, 100, 12, "sh", cg, "/bin/sh\x00-c\x00git status", true)    // PM2 looks up a version
	putProc(t, dir, 113, 100, 12, "PM2 v6.0.5: God", cg, god, true)                 // forked, about to become an app
	putProc(t, dir, 120, 100, 13, "next-server", cg, "next-server (v15.0.0)", true) // names itself
	putProc(t, dir, 130, 100, 13, "python3", cg, "python3 -u /srv/demo/work.py --key=s3cret", false)
	want := "daemon 100 1000:1001 /home/demo/.pm2; 110<100 api.js; 113<100 PM2 boot; 120<100 next-server; 130<100 work.py"
	if got := look(t, w); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	// From the third look on known processes are not read again, only checked for reuse.
	putProc(t, dir, 113, 100, 12, "node", cg, "node /srv/demo/bin/www", true)
	os.RemoveAll(filepath.Join(dir, "120"))
	putProc(t, dir, 130, 1, 99, "bash", "/x.service", "bash", false) // another process, same PID
	if got, want := look(t, w), "daemon 100 1000:1001 /home/demo/.pm2; 110<100 api.js; 113<100 www"; got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	// A crashed app whose daemon has not noticed yet.
	b, _ := os.ReadFile(filepath.Join(dir, "110", "stat"))
	_ = os.WriteFile(filepath.Join(dir, "110", "stat"), []byte(strings.Replace(string(b), ") S ", ") Z ", 1)), 0o644)
	if got := look(t, w); strings.Contains(got, "110") {
		t.Errorf("a zombie counts as running: %s", got)
	}
	os.RemoveAll(filepath.Join(dir, "100"))
	if got := look(t, w); got != "" {
		t.Errorf("after the daemon ended: %s", got)
	}
	os.RemoveAll(dir)
	if _, _, ok := w.Look(); ok {
		t.Error("an unreadable /proc looks like a host without PM2")
	}
}

// Only new processes are read: with the files of the others gone, nothing changes.
func TestPM2WatchReadsOnlyNew(t *testing.T) {
	dir := t.TempDir()
	putProc(t, dir, 100, 1, 10, "PM2 v6.0.5: God", "/a", "PM2 v6.0.5: God Daemon (/home/demo/.pm2)", true)
	putProc(t, dir, 110, 100, 11, "node", "/a", "node /srv/demo/api.js", true)
	putProc(t, dir, 300, 1, 11, "nginx", "/b", "nginx", false)
	w := NewPM2Watch(dir)
	look(t, w)
	want := look(t, w)
	_ = os.Remove(filepath.Join(dir, "300", "stat"))
	for _, f := range []string{"status", "cgroup", "cmdline"} {
		_ = os.Remove(filepath.Join(dir, "100", f))
		_ = os.Remove(filepath.Join(dir, "110", f))
	}
	if got := look(t, w); got != want || w.looks[300] != 2 {
		t.Errorf("got %s, want %s", got, want)
	}
}

func TestScriptName(t *testing.T) {
	for in, want := range map[string]string{
		"node\x00/srv/demo/server.js\x00--password\x00hunter2": "server.js",
		"node /srv/demo/bin/www":                               "www",
		"node\x00--require=/srv/x.js\x00/srv/demo/main.mjs":    "main.mjs",
		"npm start":                          "npm",
		"/opt/demo/bin/api\x00-key\x00a/b/c": "api",
		"/bin/bash\x00/srv/demo/run.sh":      "run.sh",
		"":                                   "",
	} {
		if got := scriptName([]byte(in)); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

func BenchmarkPM2Watch(b *testing.B) {
	dir := b.TempDir()
	putProc(b, dir, 1, 0, 1, "PM2 v6.0.5: God", "/a", "PM2 v6.0.5: God Daemon (/home/demo/.pm2)", true)
	for i := 2; i < 400; i++ {
		putProc(b, dir, i, i%50, 1, "node", "/a", "node /srv/demo/api.js", true)
	}
	w := NewPM2Watch(dir)
	w.Look()
	w.Look()
	for b.Loop() {
		w.Look()
	}
}
