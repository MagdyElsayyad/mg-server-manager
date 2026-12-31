package dbbackup

import (
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"servergate/internal/docker"
	"servergate/internal/store"
)

// fakeDocker answers what this package asks. A job container ends at once, with the exit
// code and log that job returns for it.
type fakeDocker struct {
	t   *testing.T
	job func(env map[string]string) (int, string)

	mu      sync.Mutex
	left    []string // containers an earlier gate left behind
	keep    bool     // no container can be removed
	made    map[string]map[string]any
	exits   map[string]int
	logs    map[string]string
	removed []string
	calls   []string
	pulls   int
	stopped bool   // the database container is not running
	root    string // Docker's data folder, "" for the usual one
}

const dbID = "d0d0d0d0d0d0d0d0"

func envMap(body map[string]any) map[string]string {
	out := map[string]string{}
	list, _ := body["Env"].([]any)
	for _, e := range list {
		k, v, _ := strings.Cut(fmt.Sprint(e), "=")
		out[k] = v
	}
	return out
}

func (f *fakeDocker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	switch {
	case r.URL.Path == "/containers/json":
		if strings.Contains(r.URL.Query().Get("filters"), docker.LabelJob) {
			out := []map[string]any{}
			for _, id := range f.left {
				out = append(out, map[string]any{"Id": id, "State": "running"})
			}
			_ = json.NewEncoder(w).Encode(out)
			return
		}
		fmt.Fprintf(w, `[{"Id":%q,"Names":["/shop-db"],"Image":"postgres:16","State":"running"},
			{"Id":"app1","Names":["/shop-app"],"Image":"example/shop","State":"running"},
			{"Id":"own1","Names":["/shop-own"],"Image":"example/db","State":"running"},
			{"Id":"job1","Names":["/mg-db-throwaway-1"],"Image":"postgres:16","State":"running","Labels":{%q:%q}}]`, dbID, docker.LabelJob, labelValue)
	case parts[0] == "images" && r.Method == http.MethodGet:
		io.WriteString(w, `{"Id":"sha256:1"}`)
	case r.URL.Path == "/info":
		fmt.Fprintf(w, `{"DockerRootDir":%q}`, cmp.Or(f.root, "/var/lib/docker"))
	case r.URL.Path == "/version":
		io.WriteString(w, `{"Version":"29.0.0"}`)
	case r.URL.Path == "/images/create":
		f.pulls++
	case r.URL.Path == "/containers/create":
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		id := fmt.Sprintf("made%d", len(f.made)+1)
		f.made[id] = body
		fmt.Fprintf(w, `{"Id":%q}`, id)
	case r.Method == http.MethodPut: // the job's files
	case parts[len(parts)-1] == "start":
		if body := f.made[parts[1]]; body["Cmd"] != nil && strings.Contains(fmt.Sprint(body["Cmd"]), "job.sh") {
			f.exits[parts[1]], f.logs[parts[1]] = f.job(envMap(body))
		}
	case r.Method == http.MethodDelete:
		if r.URL.Query().Get("v") != "1" {
			f.t.Errorf("removed without its volumes: %s", r.URL)
		}
		if f.keep {
			w.WriteHeader(http.StatusInternalServerError)
			io.WriteString(w, `{"message":"device or resource busy"}`)
			return
		}
		f.removed = append(f.removed, parts[1])
	case parts[len(parts)-1] == "logs":
		text := f.logs[parts[1]]
		hdr := make([]byte, 8)
		hdr[0] = 1
		binary.BigEndian.PutUint32(hdr[4:], uint32(len(text)))
		_, _ = w.Write(append(hdr, text...))
	case parts[len(parts)-1] == "json":
		switch id := parts[1]; id {
		case "shop-db", dbID:
			fmt.Fprintf(w, `{"Id":%q,"Name":"/shop-db","Image":"sha256:1","State":{"Running":%t},"Config":{"Image":"postgres:16","Env":["POSTGRES_PASSWORD=DBSECRET"]}}`, dbID, !f.stopped)
		case "app1":
			io.WriteString(w, `{"Id":"app1","Config":{"Env":["POSTGRES_USER=x"]}}`)
		case "own1":
			io.WriteString(w, `{"Id":"own1","Config":{"Env":["MARIADB_VERSION=11"]}}`)
		default:
			if _, ok := f.made[id]; !ok {
				w.WriteHeader(http.StatusNotFound)
				io.WriteString(w, `{"message":"No such container"}`)
				return
			}
			fmt.Fprintf(w, `{"Id":%q,"State":{"Status":"exited","ExitCode":%d}}`, id, f.exits[id])
		}
	default:
		f.t.Errorf("unexpected call: %s %s", r.Method, r.URL)
		http.NotFound(w, r)
	}
}

const snapID = "abababababababababababababababababababababababababababababababab"

const goodBackup = "==> Repository: open\n==> Superuser: demo\n==> Tables: 3\tshop\n==> Snapshot: " + snapID + " 2048 1024\n==> Done\n"

type rig struct {
	*Manager
	f    *fakeDocker
	dir  string
	told []string
	at   time.Time
}

func newRig(t *testing.T) *rig {
	t.Helper()
	pollEvery = 5 * time.Millisecond
	dir, err := os.MkdirTemp("", "db") // short: a socket's path has a length limit
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	ln, err := net.Listen("unix", filepath.Join(dir, "d.sock"))
	if err != nil {
		t.Skipf("no unix sockets here: %v", err)
	}
	f := &fakeDocker{t: t, made: map[string]map[string]any{}, exits: map[string]int{}, logs: map[string]string{},
		job: func(map[string]string) (int, string) { return 0, goodBackup }}
	srv := httptest.NewUnstartedServer(f)
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
	r := &rig{f: f, dir: dir, at: time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)}
	r.open(t)
	return r
}

// open makes the manager, as a start of the gate does.
func (r *rig) open(t *testing.T) {
	t.Helper()
	st, err := store.Open(filepath.Join(r.dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if st.Snapshot().DBBackup == nil {
		b, _, err := Apply(nil, folderInput(), r.at)
		if err != nil {
			t.Fatal(err)
		}
		b.DBs = map[string]store.DBBackupDB{"shop-db": {From: r.at.Add(-48 * time.Hour), At: "03:00"}}
		_ = st.Update(func(s *store.State) error { s.DBBackup = b; return nil })
	}
	r.Manager = New(Deps{Docker: docker.New(filepath.Join(r.dir, "d.sock")), Store: st, DataDir: r.dir, Image: "runner",
		Socket: func(context.Context) (string, error) { return "/run/docker.sock", nil },
		Notify: func(key, msg string, firing bool) { r.told = append(r.told, fmt.Sprintf("%s %t %s", key, firing, msg)) }})
	r.now = func() time.Time { return r.at }
}

func (r *rig) one(t *testing.T, kind string) Run {
	t.Helper()
	if err := r.begin("shop-db", kind); err != nil {
		t.Fatal(err)
	}
	r.run(context.Background(), "shop-db", kind, "manual", "demo")
	return r.History("shop-db").Runs[0]
}

func TestScheduledBackupAndRestoreTest(t *testing.T) {
	r := newRig(t)
	_ = r.st.Update(func(s *store.State) error { s.DBBackup.TestWeekly = true; return nil })
	var seen []map[string]string
	r.f.job = func(env map[string]string) (int, string) {
		seen = append(seen, env)
		return 0, goodBackup
	}
	r.tick(context.Background())
	if len(seen) != 2 || seen[0]["MG_ACTION"] != KindBackup || seen[1]["MG_ACTION"] != KindTest {
		t.Fatalf("jobs: %v", seen)
	}
	if seen[0]["MG_CONTAINER"] != dbID || seen[0]["MG_NEW"] != "1" {
		t.Errorf("backup: %v", seen[0])
	}
	// The restore goes into the throw-away container, never into the real one.
	target := seen[1]["MG_CONTAINER"]
	if target == dbID || r.f.made[target] == nil || seen[1]["MG_SNAPSHOT"] != snapID || seen[1]["MG_NEW"] != "0" {
		t.Errorf("restore test: %v", seen[1])
	}
	for id := range r.f.made {
		if !slices.Contains(r.f.removed, id) {
			t.Errorf("%s was left behind", id)
		}
	}
	for _, c := range r.f.calls {
		if strings.Contains(c, dbID) && !strings.HasPrefix(c, "GET ") {
			t.Errorf("the real database's container was touched: %s", c)
		}
	}
	o, err := r.Overview(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(o.Databases) != 2 || o.Databases[0].Name != "shop-db" || o.Databases[1].Name != "shop-own" || o.Databases[1].Engine != MySQL {
		t.Fatalf("databases: %+v", o.Databases)
	}
	d := o.Databases[0]
	if !d.On || d.Good == nil || d.Good.Size != 2048 || d.Tested == nil || d.Tested.Tables != 3 || !d.Here {
		t.Errorf("row: %+v", d)
	}
	r.tick(context.Background())
	if len(seen) != 2 {
		t.Error("it ran twice for one day")
	}
	// The next day: a backup, and no restore test yet.
	r.at = r.at.Add(24 * time.Hour)
	r.tick(context.Background())
	if len(seen) != 3 || seen[2]["MG_NEW"] != "0" {
		t.Errorf("the next day: %d jobs", len(seen))
	}
}

func TestFailuresAreReportedOnce(t *testing.T) {
	r := newRig(t)
	r.clean = true
	if run := r.one(t, KindBackup); run.State != StateOK {
		t.Fatalf("%+v", run)
	}
	r.f.job = func(map[string]string) (int, string) { return 1, "==> Failed: the dump failed: no password\n" }
	for range 2 {
		if run := r.one(t, KindBackup); run.State != StateFailed || run.Message != "the dump failed: no password" || run.Snapshot != "" {
			t.Fatalf("%+v", run)
		}
	}
	if g := r.recs["shop-db"].Good; g == nil || g.Snapshot != snapID {
		t.Error("the last good backup was forgotten")
	}
	r.f.stopped = true
	if run := r.one(t, KindBackup); run.State != StateFailed || !strings.Contains(run.Message, "not running") {
		t.Errorf("stopped container: %+v", run)
	}
	r.f.stopped = false
	r.f.job = func(map[string]string) (int, string) { return 0, goodBackup }
	r.one(t, KindBackup)
	if len(r.told) != 2 || !strings.HasPrefix(r.told[0], "dbbackup.shop-db true ") || !strings.HasPrefix(r.told[1], "dbbackup.shop-db false Resolved") {
		t.Errorf("told: %q", r.told)
	}
}

func TestRestoreTestThatLosesTables(t *testing.T) {
	r := newRig(t)
	r.clean = true
	if err := r.Start(context.Background(), "shop-db", KindTest, "demo"); !errors.Is(err, errNoBackup) {
		t.Errorf("a test with nothing to test: %v", err)
	}
	r.one(t, KindBackup)
	r.f.job = func(map[string]string) (int, string) { return 0, "==> Tables: 2\tshop\n==> Done\n" }
	if run := r.one(t, KindTest); run.State != StateFailed || !strings.Contains(run.Message, "2 tables") {
		t.Errorf("%+v", run)
	}
	if r.recs["shop-db"].Tested != nil || len(r.told) != 1 || !strings.HasPrefix(r.told[0], "dbtest.shop-db true ") {
		t.Errorf("tested %v, told %q", r.recs["shop-db"].Tested, r.told)
	}
	if len(r.f.removed) != len(r.f.made) {
		t.Errorf("made %d containers, removed %d", len(r.f.made), len(r.f.removed))
	}
}

func TestLateBackup(t *testing.T) {
	r := newRig(t)
	r.clean = true
	r.one(t, KindBackup)
	r.at = r.at.Add(25 * time.Hour)
	r.reportLate()
	if len(r.told) != 0 {
		t.Fatalf("too early: %q", r.told)
	}
	r.at = r.at.Add(2 * time.Hour)
	r.reportLate()
	r.reportLate()
	if len(r.told) != 1 || !strings.Contains(r.told[0], "no good backup for 27 hours") {
		t.Errorf("told: %q", r.told)
	}
}

func TestOneJobAtATime(t *testing.T) {
	r := newRig(t)
	if err := r.Start(context.Background(), "shop-db", KindBackup, "demo"); !errors.Is(err, ErrStarting) {
		t.Errorf("before the leftovers are gone: %v", err)
	}
	r.clean = true
	hold, running := make(chan struct{}), make(chan struct{})
	r.f.job = func(map[string]string) (int, string) {
		close(running)
		<-hold
		return 0, goodBackup
	}
	if err := r.Start(context.Background(), "shop-db", KindBackup, "demo"); err != nil {
		t.Fatal(err)
	}
	<-running
	if err := r.Start(context.Background(), "shop-own", KindBackup, "demo"); !errors.Is(err, ErrBusy) {
		t.Errorf("a second job: %v", err)
	}
	if j, _ := r.Current(); j == nil || j.Name != "shop-db" {
		t.Errorf("current: %+v", j)
	}
	close(hold)
	for i := 0; ; i++ {
		if j, _ := r.Current(); j == nil {
			break
		}
		if i > 1000 {
			t.Fatal("the job never ended")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestRestartInTheMiddle: the next start removes what was left, closes the run and makes
// the backup again.
func TestRestartInTheMiddle(t *testing.T) {
	r := newRig(t)
	r.recs["shop-db"] = &Record{Tried: r.at.Add(-time.Hour), Runs: []Run{{ID: "1", Kind: KindBackup, State: StateRunning, Trigger: "schedule", Started: r.at.Add(-time.Hour)}}}
	r.saveRecords()
	r.f.left = []string{"left1", "left2"}
	r.open(t)
	r.tick(context.Background())
	if !slices.Contains(r.f.removed, "left1") || !slices.Contains(r.f.removed, "left2") {
		t.Errorf("removed: %q", r.f.removed)
	}
	runs := r.History("shop-db").Runs
	if len(runs) != 2 || runs[1].State != StateFailed || !strings.Contains(runs[1].Message, "restarted") || runs[0].State != StateOK {
		t.Errorf("%+v", runs)
	}
}

func TestOldRunnerImageIsPulledAgain(t *testing.T) {
	r := newRig(t)
	r.clean = true
	r.f.job = func(map[string]string) (int, string) {
		if r.f.pulls == 0 {
			return exitNoTools, "==> Failed: no restic\n"
		}
		return 0, goodBackup
	}
	if run := r.one(t, KindBackup); run.State != StateOK || r.f.pulls != 1 {
		t.Errorf("%+v, %d pulls", run, r.f.pulls)
	}
	r.f.pulls = -5
	r.f.job = func(map[string]string) (int, string) { return exitNoTools, "" }
	if run := r.one(t, KindBackup); run.State != StateFailed || !strings.Contains(run.Message, "GATE_RUNNER_IMAGE") {
		t.Errorf("%+v", run)
	}
}

func TestDiskChecks(t *testing.T) {
	r := newRig(t)
	if _, known := r.SameDisk(context.Background(), "/var/backups/db"); known {
		t.Error("the host's disks cannot be seen without its root")
	}
	r.hostRoot = t.TempDir()
	if err := os.MkdirAll(filepath.Join(r.hostRoot, "var/lib/docker"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := diskOf(r.hostRoot); !ok {
		t.Skip("no disk figures on this system")
	}
	// The folder does not exist yet: the nearest one that does decides.
	if same, known := r.SameDisk(context.Background(), "/var/backups/db"); !same || !known {
		t.Errorf("same %t, known %t", same, known)
	}
	if err := r.roomFor(context.Background(), 1<<60); err == nil {
		t.Error("a restore far larger than the disk was allowed")
	}
}

// TestSameDiskThroughLinks: a link counts for the disk it points to, seen from the host.
func TestSameDiskThroughLinks(t *testing.T) {
	r := newRig(t)
	here := t.TempDir()
	there, err := os.MkdirTemp("/dev/shm", "db")
	if err != nil {
		t.Skipf("no second filesystem: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(there) })
	a, _, ok := diskOf(here)
	b, _, _ := diskOf(there)
	if !ok || a == b {
		t.Skip("no second filesystem")
	}
	for link, to := range map[string]string{filepath.Join(here, "out"): there, filepath.Join(there, "back"): here} {
		if err := os.Symlink(to, link); err != nil {
			t.Skip(err)
		}
	}
	r.hostRoot = "/"
	for _, c := range []struct {
		name, docker, dir string
		same              bool
	}{
		{"plain", here, here + "/backups", true},
		{"a link to another disk", here, here + "/out", false},
		{"a folder still to be made behind that link", here, here + "/out/new/backups", false},
		{"a link back to Docker's disk", here, there + "/back", true},
		{"Docker's own folder is a link", here + "/out", there + "/backups", true},
	} {
		r.f.root = c.docker
		if same, known := r.SameDisk(context.Background(), c.dir); same != c.same || !known {
			t.Errorf("%s: same %t, known %t", c.name, same, known)
		}
	}
}

// TestBackupFolderThroughLinks: Docker mounts the folder as root and follows links, so one
// put there after the settings were saved must not lead into a system folder.
func TestBackupFolderThroughLinks(t *testing.T) {
	r := newRig(t)
	r.clean, r.hostRoot = true, t.TempDir()
	at := func(p string) string { return filepath.Join(r.hostRoot, p) }
	for _, d := range []string{"/etc", "/mnt/disk", "/srv/shut/inner"} {
		if err := os.MkdirAll(at(d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for link, to := range map[string]string{"/srv/bad": "/etc", "/srv/up": "../etc/cron.d", "/srv/top": "/mnt", "/srv/good": "/mnt/disk", "/srv/loop": "loop"} {
		if err := os.Symlink(to, at(link)); err != nil {
			t.Skip(err)
		}
	}
	for _, c := range []struct{ dir, mount string }{
		{"/srv/plain/new", "/srv/plain/new"},
		{"/srv/good/new/backups", "/mnt/disk/new/backups"},
		{"/srv/bad", ""}, {"/srv/bad/new", ""}, {"/srv/up", ""}, {"/srv/top", ""}, {"/srv/loop/x", ""}, {"/srv/shut/inner/x", ""},
	} {
		if c.dir == "/srv/shut/inner/x" {
			if err := os.Chmod(at("/srv/shut"), 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(at("/srv/shut"), 0o755) })
			if _, err := os.Lstat(at("/srv/shut/inner")); err == nil {
				continue // root sees everything
			}
		}
		_ = r.st.Update(func(s *store.State) error { s.DBBackup.Dir = c.dir; return nil })
		before := len(r.f.made)
		run := r.one(t, KindBackup)
		err := r.CheckFolder(Settings{Kind: KindFolder, Dir: c.dir})
		if c.mount == "" {
			if run.State != StateFailed || len(r.f.made) != before || err == nil {
				t.Errorf("%s: %+v, %d containers made, on saving: %v", c.dir, run, len(r.f.made)-before, err)
			}
			continue
		}
		if run.State != StateOK || err != nil {
			t.Errorf("%s: %+v, on saving: %v", c.dir, run, err)
			continue
		}
		body := r.f.made[fmt.Sprintf("made%d", len(r.f.made))]
		if binds := fmt.Sprint(body["HostConfig"].(map[string]any)["Binds"]); !strings.Contains(binds, c.mount+":/repo") {
			t.Errorf("%s: %s", c.dir, binds)
		}
	}
}

// TestStuckContainerDoesNotStopBackups: a container Docker cannot remove is tried again,
// and the daily backups go on.
func TestStuckContainerDoesNotStopBackups(t *testing.T) {
	r := newRig(t)
	r.f.left, r.f.keep = []string{"left1"}, true
	for day := 1; day <= 3; day++ {
		r.tick(context.Background())
		if runs := r.History("shop-db").Runs; len(runs) != day || runs[0].State != StateOK {
			t.Fatalf("day %d: %+v", day, runs)
		}
		r.at = r.at.Add(24 * time.Hour)
	}
	if err := r.Start(context.Background(), "no-such-db", KindBackup, "demo"); err != nil {
		t.Errorf("by hand: %v", err)
	}
	for j, _ := r.Current(); j != nil; j, _ = r.Current() {
		time.Sleep(5 * time.Millisecond)
	}
	r.at = r.at.Add(-24 * time.Hour) // nothing is due
	r.f.keep = false
	r.tick(context.Background())
	if !slices.Contains(r.f.removed, "left1") || len(r.f.removed) != 1+len(r.f.made) || len(r.stuck) != 0 {
		t.Errorf("made %d, removed %q, still stuck %q", len(r.f.made), r.f.removed, r.stuck)
	}
}

// TestLateWhenDockerDoesNotAnswer: when no backup can even start, somebody still hears of it.
func TestLateWhenDockerDoesNotAnswer(t *testing.T) {
	r := newRig(t)
	r.tick(context.Background())
	r.open(t) // a new start, and now Docker is gone
	r.dc = docker.New(filepath.Join(r.dir, "none.sock"))
	for range 5 {
		r.at = r.at.Add(12 * time.Hour)
		r.tick(context.Background())
	}
	if len(r.told) != 1 || !strings.Contains(r.told[0], "no good backup for") {
		t.Errorf("told: %q", r.told)
	}
}

// TestDockerIsAwayWhenABackupIsDue: a restart of Docker at that minute must not cost the
// day's backup.
func TestDockerIsAwayWhenABackupIsDue(t *testing.T) {
	r := newRig(t)
	r.tick(context.Background())
	dc := r.dc
	r.at = time.Date(2026, 6, 11, 3, 0, 30, 0, time.UTC)
	r.dc = docker.New(filepath.Join(r.dir, "none.sock"))
	r.tick(context.Background())
	r.at = r.at.Add(time.Minute)
	r.dc = dc
	r.tick(context.Background())
	runs := r.History("shop-db").Runs
	if len(runs) != 2 || runs[0].State != StateOK || !runs[0].Started.Equal(r.at) || len(r.told) != 0 {
		t.Errorf("runs %+v, told %q", runs, r.told)
	}
}

func TestLastTestShowsAfterManyBackups(t *testing.T) {
	r := newRig(t)
	r.clean = true
	r.one(t, KindBackup)
	r.one(t, KindTest)
	for range keepRuns + 5 {
		r.one(t, KindBackup)
	}
	o, err := r.Overview(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if d := o.Databases[0]; d.LastTest == nil || d.LastTest.State != StateOK {
		t.Errorf("last test: %+v, last good one: %+v", d.LastTest, d.Tested)
	}
}

// TestInterruptedWeeklyTestIsMadeAgain: with the next day's backup, not a week later.
func TestInterruptedWeeklyTestIsMadeAgain(t *testing.T) {
	r := newRig(t)
	_ = r.st.Update(func(s *store.State) error { s.DBBackup.TestWeekly = true; return nil })
	r.recs["shop-db"] = &Record{Tried: r.at, Runs: []Run{{ID: "1", Kind: KindTest, State: StateRunning, Trigger: "schedule", Started: r.at}}}
	r.saveRecords()
	r.open(t)
	r.at = r.at.Add(24 * time.Hour)
	r.tick(context.Background())
	if runs := r.History("shop-db").Runs; len(runs) != 3 || runs[0].Kind != KindTest || runs[0].State != StateOK {
		t.Errorf("%+v", runs)
	}
	// One that failed on its own counts: it is not repeated every day.
	r.f.job = func(env map[string]string) (int, string) {
		if env["MG_ACTION"] == KindTest {
			return 1, "==> Failed: broken\n"
		}
		return 0, goodBackup
	}
	r.at = r.at.Add(7 * 24 * time.Hour)
	r.tick(context.Background())
	r.at = r.at.Add(24 * time.Hour)
	r.tick(context.Background())
	if runs := r.History("shop-db").Runs; len(runs) != 6 || runs[0].Kind != KindBackup || runs[1].State != StateFailed {
		t.Errorf("%+v", runs)
	}
}

func (r *rig) save(in Input) error {
	return r.st.Update(func(s *store.State) error {
		next, _, err := Apply(s.DBBackup, in, r.at)
		if err == nil {
			s.DBBackup = next
		}
		return err
	})
}

// repos makes the fake jobs behave as the script does with real repositories: each one
// opens only with the password it was made with. It returns them by folder.
func (r *rig) repos() map[string]string {
	made := map[string]string{}
	r.f.job = func(env map[string]string) (int, string) {
		b := r.st.Snapshot().DBBackup
		have, ok := made[b.Dir]
		switch {
		case !ok && env["MG_NEW"] != "1":
			return 1, "==> Failed: gone\n"
		case !ok:
			made[b.Dir] = b.Password
		case have != b.Password:
			return 1, "==> Repository: other password\n==> Failed: wrong password\n"
		}
		return 0, goodBackup
	}
	return made
}

// TestPasswordBelongsToItsRepository: going to another destination and back must not leave
// the gate with a password that does not open the backups there.
func TestPasswordBelongsToItsRepository(t *testing.T) {
	r := newRig(t)
	r.clean = true
	made := r.repos()
	a, b := folderInput(), folderInput()
	b.Dir, b.Password = "/var/backups/second", "another password"
	backup := func(want string) {
		t.Helper()
		if run := r.one(t, KindBackup); run.State != want {
			t.Fatalf("backup: %s %s", run.State, run.Message)
		}
	}
	first := r.st.Snapshot().DBBackup.Password
	backup(StateOK)
	for range 2 {
		if err := r.save(b); err != nil {
			t.Fatal(err)
		}
		backup(StateOK)
		if err := r.save(a); err != nil {
			t.Fatal(err)
		}
		backup(StateOK)
	}
	a.Password = first
	if err := r.save(a); err != nil {
		t.Errorf("the right password was refused: %v", err)
	}
	a.Password = "a third password"
	if err := r.save(a); err == nil {
		t.Error("the password of existing backups was replaced")
	}

	// Somebody else made the repository anew: once the stored password is known not to open
	// it, the right one can be entered.
	made[a.Dir] = "a third password"
	backup(StateFailed)
	if err := r.save(a); err != nil {
		t.Errorf("the right password was refused after a job failed with the old one: %v", err)
	}
	backup(StateOK)
}

// TestPasswordIsKnownAfterAFailedDump: the first job makes the repository, also when its
// dump then fails.
func TestPasswordIsKnownAfterAFailedDump(t *testing.T) {
	r := newRig(t)
	r.clean = true
	r.f.job = func(map[string]string) (int, string) { return 1, "==> Repository: open\n==> Failed: the dump failed\n" }
	r.one(t, KindBackup)
	in := folderInput()
	in.Password = "another password"
	if err := r.save(in); err == nil {
		t.Error("the generated password was replaced, and nobody else has it")
	}
}

// TestLearnFromAnEarlierDestination: a job that ends after the settings changed teaches
// about the destination it ran with.
func TestLearnFromAnEarlierDestination(t *testing.T) {
	r := newRig(t)
	old := r.st.Snapshot().DBBackup
	in := folderInput()
	in.Dir, in.Password = "/var/backups/second", "another password"
	if err := r.save(in); err != nil {
		t.Fatal(err)
	}
	r.learn(old, repoOpen)
	b := r.st.Snapshot().DBBackup
	if b.Ready || b.Passwords[old.Dir] != old.Password || b.Passwords[in.Dir] != "" || b.Password != in.Password {
		t.Errorf("%+v", b)
	}
}

// TestMissingRepositoryIsNotStartedAnew: only when somebody asks for it, whatever else is
// saved in between.
func TestMissingRepositoryIsNotStartedAnew(t *testing.T) {
	r := newRig(t)
	r.clean = true
	made := r.repos()
	r.one(t, KindBackup)
	in, other := folderInput(), folderInput()
	in.KeepDaily, other.Dir = 9, "/var/backups/second"
	for _, save := range []Input{in, other, in} {
		if err := r.save(save); err != nil {
			t.Fatal(err)
		}
	}
	delete(made, in.Dir) // its disk is not mounted
	if run := r.one(t, KindBackup); run.State != StateFailed || len(made) != 0 {
		t.Fatalf("a new repository was made: %+v", run)
	}
	in.StartNew, in.Password = true, "a third password"
	if err := r.save(in); err != nil {
		t.Fatal(err)
	}
	if run := r.one(t, KindBackup); run.State != StateOK || made[in.Dir] != "a third password" {
		t.Errorf("asked for a new one: %+v", run)
	}
	in.StartNew, in.Password = false, ""
	if err := r.save(in); err != nil {
		t.Fatal(err)
	}
	if b := r.st.Snapshot().DBBackup; !b.Ready || b.Password != "a third password" {
		t.Errorf("after it: %+v", b)
	}
}

// TestNewPasswordWaitsForItsRepository: the password typed for a new repository survives
// other saves until a backup makes that repository.
func TestNewPasswordWaitsForItsRepository(t *testing.T) {
	r := newRig(t)
	r.clean = true
	made := r.repos()
	r.one(t, KindBackup)
	first := r.st.Snapshot().DBBackup.Password
	save := func(change func(*Input)) {
		t.Helper()
		in := folderInput()
		change(&in)
		if err := r.save(in); err != nil {
			t.Fatal(err)
		}
	}
	startNew := func(i *Input) { i.StartNew, i.Password = true, "my new password" }
	other := func(i *Input) { i.KeepDaily = 9 }

	delete(made, "/var/backups/databases")
	save(startNew)
	save(other)
	save(func(i *Input) { i.Password = "my new password" }) // the same one again is no mistake
	if run := r.one(t, KindBackup); run.State != StateOK || made["/var/backups/databases"] != "my new password" {
		t.Fatalf("%s %q, made with %q", run.State, run.Message, made["/var/backups/databases"])
	}

	// The earlier repository turns out to be there still: the gate goes back to the password
	// that opens it, and says so.
	made["/var/backups/databases"] = first
	_ = r.st.Update(func(s *store.State) error {
		s.DBBackup.Password, s.DBBackup.Passwords = first, map[string]string{"/var/backups/databases": first}
		return nil
	})
	save(startNew)
	save(other)
	if run := r.one(t, KindBackup); run.State != StateFailed || !strings.Contains(run.Message, "earlier password") {
		t.Errorf("%s %q", run.State, run.Message)
	}
	if b := r.st.Snapshot().DBBackup; b.Password != first || !b.Ready {
		t.Errorf("after it: %+v", b)
	}
	if run := r.one(t, KindBackup); run.State != StateOK {
		t.Errorf("%s %q", run.State, run.Message)
	}
}
