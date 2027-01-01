package metrics

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"
)

func writeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for p, s := range files {
		p = filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// cgroup is the files of one service's cgroup, sizes in MB.
func cgroup(dir string, files map[string]string, current, inactive int, max string, usec string) {
	files[dir+"/cgroup.events"] = "populated 1\nfrozen 0\n"
	files[dir+"/memory.current"] = bytesMB(current)
	files[dir+"/memory.stat"] = "anon 1\ninactive_file " + bytesMB(inactive)
	files[dir+"/memory.swap.current"] = "0\n"
	files[dir+"/memory.max"] = max + "\n"
	files[dir+"/cpu.stat"] = "usage_usec " + usec + "\nuser_usec 1\n"
}

func bytesMB(n int) string { return strconv.Itoa(n*mb) + "\n" }

// fakeHost is a host with these services and unit files, and a PM2 that has one app.
func fakeHost(t *testing.T) (*Collector, string) {
	t.Helper()
	proc := writeProc(t, meminfoMB("MemTotal", 8000), []fakeProc{
		{pid: 10, ppid: 1, name: "PM2 v7.1.4: God", cmd: "PM2 v7.1.4: God Daemon (/root/.pm2)", cgroup: "/../pm2-root.service"},
		{pid: 11, ppid: 10, name: "node", cmd: "node app.js", cgroup: "/../pm2-root.service", anon: 30},
		{pid: 20, ppid: 1, name: "java", cmd: "java -jar jobs.war", cgroup: "/../jobs.service", anon: 900},
		// A build left a PM2 behind: the service is still the job runner.
		{pid: 21, ppid: 20, name: "PM2 v7.1.4: God", cmd: "PM2 v7.1.4: God Daemon (/var/lib/jobs/.pm2)", cgroup: "/../jobs.service", anon: 20},
		// Another name for a service that only runs PM2.
		{pid: 30, ppid: 1, name: "PM2 v7.1.4: God", cmd: "PM2 v7.1.4: God Daemon (/home/a/.pm2)", cgroup: "/../webapps.service", anon: 10},
	})
	root := t.TempDir()
	cg := "sys/fs/cgroup/"
	files := map[string]string{
		cg + "cgroup.controllers": "cpu memory\n",
		"etc/passwd":              "root:x:0:0::/root:/bin/sh\njobs:x:100:105::/var/lib/jobs:/bin/false\n",
	}
	cgroup(cg+"system.slice/jobs.service", files, 3000, 800, "4294967296", "1000000")
	cgroup(cg+"system.slice/ssh.service", files, 12, 2, "max", "500")
	cgroup(cg+`system.slice/system-serial\x2dgetty.slice/serial-getty@ttyS0.service`, files, 1, 0, "max", "1")
	cgroup(cg+"system.slice/pm2-root.service", files, 100, 0, "max", "1")
	cgroup(cg+"system.slice/webapps.service", files, 100, 0, "max", "1")
	// What a service keeps below itself and what users run are not system services.
	cgroup(cg+"system.slice/jobs.service/inner.service", files, 1, 0, "max", "1")
	cgroup(cg+"user.slice/user-100.slice/user@100.service", files, 500, 0, "max", "1")
	for _, unit := range []string{
		"usr/lib/systemd/system/jobs.service", "usr/lib/systemd/system/ssh.service", "usr/lib/systemd/system/apport.service",
		"usr/lib/systemd/system/getty@.service", "usr/lib/systemd/system/masked.service", "etc/systemd/system/pm2-bob.service",
		"etc/systemd/system/jobs.service.d/10-local.conf",
		"usr/lib/systemd/system/postgresql@.service", "run/systemd/generator.late/oldinit.service",
	} {
		files[unit] = "[Service]\n"
	}
	writeFiles(t, root, files)
	link := func(to, at string) {
		if err := os.Symlink(to, filepath.Join(root, "etc/systemd/system", at)); err != nil {
			t.Fatal(err)
		}
	}
	link("/dev/null", "masked.service")
	link("/usr/lib/systemd/system/ssh.service", "sshd.service") // a second name for ssh
	// An enabled unit is a link into the host, which must not be followed from here.
	link("/opt/nowhere/backup.service", "backup.service")
	return NewCollector(NewHostReader(proc, root), nil, time.Second, ""), root
}

func byName(list []Service) (names []string, m map[string]Service) {
	m = map[string]Service{}
	for _, s := range list {
		names = append(names, s.Name)
		m[s.Name] = s
	}
	return names, m
}

func TestServices(t *testing.T) {
	c, _ := fakeHost(t)
	list, err := c.Services([]string{"jobs", "removed", "postgresql@16-main", "nothing@1"})
	if err != nil {
		t.Fatal(err)
	}
	names, got := byName(list)
	want := []string{"apport", "backup", "jobs", "nothing@1", "oldinit", "postgresql@16-main", "removed", "serial-getty@ttyS0", "ssh"}
	if !slices.Equal(names, want) {
		t.Fatalf("names %q, want %q", names, want)
	}
	j := got["jobs"]
	if !j.Running || !j.Installed || j.Mem == nil || *j.Mem != 2200*mb || j.Limit != 4<<30 || j.CPU != nil {
		t.Errorf("jobs: %+v", j)
	}
	if s := got["ssh"]; !s.Running || s.Limit != 0 || *s.Mem != 10*mb {
		t.Errorf("ssh, which has no limit: %+v", s)
	}
	if s := got["apport"]; s.Running || !s.Installed || s.Mem != nil || s.Limit != 0 {
		t.Errorf("apport, which is not running: %+v", s)
	}
	if s := got["removed"]; s.Running || s.Installed {
		t.Errorf("a picked service that is gone: %+v", s)
	}
	if s := got["postgresql@16-main"]; s.Running || !s.Installed {
		t.Errorf("a stopped instance of a template: %+v", s)
	}
	if s := got["nothing@1"]; s.Installed {
		t.Errorf("an instance of no template: %+v", s)
	}
}

// A service picked while it was stopped may turn out to hold only PM2 once it runs.
func TestPickedPM2ServiceStays(t *testing.T) {
	c, _ := fakeHost(t)
	list, err := c.Services([]string{"webapps"})
	if err != nil {
		t.Fatal(err)
	}
	names, got := byName(list)
	if s := got["webapps"]; !s.Running || slices.Contains(names, "pm2-root") || slices.Contains(names, "pm2-bob") {
		t.Errorf("names %q, webapps %+v", names, s)
	}
}

func TestServiceCPU(t *testing.T) {
	c, root := fakeHost(t)
	var shown []string
	c.ServicesShown = func() []string { return shown }
	stat := filepath.Join(root, "sys/fs/cgroup/system.slice/jobs.service/cpu.stat")
	at := time.Unix(1000, 0)
	sample := func(sec int, usec string) *float64 {
		t.Helper()
		if err := os.WriteFile(stat, []byte("usage_usec "+usec+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		c.sampleServices(at.Add(time.Duration(sec)*time.Second), 4)
		list, err := c.Services(shown)
		if err != nil {
			t.Fatal(err)
		}
		_, got := byName(list)
		return got["jobs"].CPU
	}
	if p := sample(0, "1000000"); p != nil || len(c.svcCPU) != 0 {
		t.Fatalf("nothing is picked, so nothing is measured: %v", p)
	}
	shown = []string{"jobs", "removed", "../../etc"}
	if p := sample(15, "2000000"); p != nil {
		t.Fatalf("the first sample has nothing to compare with: %v", *p)
	}
	// 30 s of CPU time in 15 s on 4 cores is half the machine.
	if p := sample(30, "32000000"); p == nil || *p != 50 {
		t.Fatalf("cpu %v, want 50", p)
	}
	if p := sample(45, "5000"); p != nil {
		t.Fatalf("the service started again, so its count did too: %v", *p)
	}
}

func TestServicesWithoutCgroups(t *testing.T) {
	c := NewCollector(NewHostReader(t.TempDir(), t.TempDir()), nil, time.Second, "")
	if _, err := c.Services(nil); !errors.Is(err, ErrNoCgroups) {
		t.Fatalf("err %v", err)
	}
}
