package dbbackup

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"servergate/internal/store"
)

func zone(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Skipf("no time zone data here: %v", err)
	}
	return loc
}

func TestEngineOfImage(t *testing.T) {
	for ref, want := range map[string]string{
		"postgres": Postgres, "postgres:16-alpine": Postgres, "docker.io/library/postgres:16": Postgres,
		"postgis/postgis:16-3.4": Postgres, "timescale/timescaledb:latest-pg16": Postgres, "timescale/timescaledb-ha:pg16": Postgres,
		"pgvector/pgvector:pg16": Postgres, "registry.example.com:5000/base/Postgres@sha256:" + strings.Repeat("a", 64): Postgres,
		"mysql:8.4": MySQL, "mariadb": MySQL,
		"prometheuscommunity/postgres-exporter": "", "phpmyadmin": "", "redis:7": "", "example/shop:postgres": "", "sha256:abc": "",
	} {
		if got := engineOfImage(ref); got != want {
			t.Errorf("%s: %q, want %q", ref, got, want)
		}
	}
}

func TestEngineOfEnv(t *testing.T) {
	for _, c := range []struct {
		env  string
		want string
	}{
		{"PG_MAJOR=16 PGDATA=/var/lib/postgresql/data POSTGRES_USER=x", Postgres},
		{"POSTGRES_USER=x POSTGRES_PASSWORD=y PGHOST=db", ""}, // an application that uses one
		{"MYSQL_MAJOR=8.4", MySQL}, {"MARIADB_VERSION=1:11", MySQL}, {"MYSQL_ROOT_PASSWORD=x", ""},
	} {
		if got := engineOfEnv(strings.Fields(c.env)); got != c.want {
			t.Errorf("%s: %q, want %q", c.env, got, c.want)
		}
	}
}

// TestSlots: once a day in the server's own time zone, also on the days the clock changes.
func TestSlots(t *testing.T) {
	berlin, cairo := zone(t, "Europe/Berlin"), zone(t, "Africa/Cairo")
	at := func(loc *time.Location, s string) time.Time {
		v, err := time.ParseInLocation("2006-01-02 15:04", s, loc)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	for _, c := range []struct {
		loc             *time.Location
		now, at         string
		wantLast, wantN string
	}{
		{berlin, "2026-06-10 12:00", "03:00", "2026-06-10 03:00", "2026-06-11 03:00"},
		{berlin, "2026-06-10 02:59", "03:00", "2026-06-09 03:00", "2026-06-10 03:00"},
		{berlin, "2026-06-10 03:00", "03:00", "2026-06-10 03:00", "2026-06-11 03:00"},
		{berlin, "2026-01-01 01:00", "23:30", "2025-12-31 23:30", "2026-01-01 23:30"},
	} {
		now := at(c.loc, c.now)
		if got := lastSlot(now, c.at, c.loc); !got.Equal(at(c.loc, c.wantLast)) {
			t.Errorf("%s at %s: last %s, want %s", c.now, c.at, got, c.wantLast)
		}
		if got := nextSlot(now, c.at, c.loc); !got.Equal(at(c.loc, c.wantN)) {
			t.Errorf("%s at %s: next %s, want %s", c.now, c.at, got, c.wantN)
		}
	}
	// 02:30 does not exist on the first of these days in Berlin and comes twice on the
	// second; in Cairo 00:30 is skipped. Minute by minute, each day still gets one backup.
	for _, c := range []struct {
		loc        *time.Location
		from, slot string
	}{{berlin, "2026-03-28 12:00", "02:30"}, {berlin, "2026-10-24 12:00", "02:30"}, {cairo, "2026-04-23 12:00", "00:30"}} {
		b := &store.DBBackup{Kind: KindFolder, At: c.slot, DBs: map[string]store.DBBackupDB{"db": {}}}
		start := at(c.loc, c.from)
		tried := map[string]time.Time{"db": start}
		n := 0
		for now := start; now.Before(start.Add(72 * time.Hour)); now = now.Add(time.Minute) {
			if len(due(b, tried, now, c.loc)) > 0 {
				n++
				tried["db"] = now
			}
		}
		if n != 3 {
			t.Errorf("%s from %s: %d backups in 3 days", c.slot, c.from, n)
		}
	}
}

func TestDue(t *testing.T) {
	now := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	long := now.Add(-100 * time.Hour)
	b := &store.DBBackup{Kind: KindFolder, At: "03:00", DBs: map[string]store.DBBackupDB{
		"b-waits":   {From: long},
		"a-waits":   {From: long},
		"earlier":   {From: long, At: "02:00"},
		"done":      {From: long},
		"new-today": {From: now.Add(-time.Hour)}, // switched on after today's time
		"later":     {From: long, At: "13:00"},
	}}
	tried := map[string]time.Time{"done": now.Add(-8 * time.Hour), "later": now.Add(-22 * time.Hour)}
	if got := due(b, tried, now, time.UTC); !slices.Equal(got, []string{"earlier", "a-waits", "b-waits"}) {
		t.Errorf("due: %q", got)
	}
	if got := due(nil, nil, now, time.UTC); got != nil {
		t.Errorf("not set up: %q", got)
	}
}

func TestHostZone(t *testing.T) {
	zone(t, "Africa/Cairo")
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "etc/localtime")
	if err := os.Symlink("/usr/share/zoneinfo/Africa/Cairo", link); err != nil {
		t.Skip(err)
	}
	if got := HostZone(root); got.String() != "Africa/Cairo" {
		t.Errorf("link: %s", got)
	}
	_ = os.Remove(link)
	if got := HostZone(root); got != time.Local {
		t.Errorf("missing: %s", got)
	}
}

func folderInput() Input {
	return Input{Settings: Settings{Kind: KindFolder, Dir: "/var/backups/databases", At: "03:00", KeepDaily: 7, KeepWeekly: 4}}
}

func s3Input() Input {
	return Input{Settings: Settings{Kind: KindS3, Endpoint: "https://s3.example.com", Bucket: "demo-bucket", Prefix: "/one/two/",
		Region: "eu-1", KeyID: "KEYID", At: "03:00", KeepDaily: 7, KeepWeekly: 4}, Secret: "S3SECRET"}
}

func TestApplyRefuses(t *testing.T) {
	now := time.Now()
	for name, change := range map[string]func(*Input){
		"no kind":          func(i *Input) { i.Kind = "" },
		"system folder":    func(i *Input) { i.Dir = "/etc/backups" },
		"docker's folder":  func(i *Input) { i.Dir = "/var/lib/docker/x" },
		"top folder":       func(i *Input) { i.Dir = "/mnt" },
		"relative":         func(i *Input) { i.Dir = "backups" },
		"dots":             func(i *Input) { i.Dir = "/opt/../etc" },
		"second mount":     func(i *Input) { i.Dir = "/opt/x:/etc" },
		"shell":            func(i *Input) { i.Dir = "/opt/$(id)" },
		"time":             func(i *Input) { i.At = "24:00" },
		"no daily":         func(i *Input) { i.KeepDaily = 0 },
		"negative weekly":  func(i *Input) { i.KeepWeekly = -1 },
		"password newline": func(i *Input) { i.Password = "long enough\nsecond" },
		"short password":   func(i *Input) { i.Password = "short" },
	} {
		in := folderInput()
		change(&in)
		if _, _, err := Apply(nil, in, now); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	for name, change := range map[string]func(*Input){
		"endpoint without scheme": func(i *Input) { i.Endpoint = "s3.example.com" },
		"endpoint with sign-in":   func(i *Input) { i.Endpoint = "https://a:b@s3.example.com" },
		"endpoint with a path":    func(i *Input) { i.Endpoint = "https://s3.example.com/x" },
		"endpoint with shell":     func(i *Input) { i.Endpoint = "https://s3.example.com$(id)" },
		"bucket":                  func(i *Input) { i.Bucket = "a;b" },
		"prefix up":               func(i *Input) { i.Prefix = "a/../b" },
		"prefix with a space":     func(i *Input) { i.Prefix = "a b" },
		"region":                  func(i *Input) { i.Region = "x -v /:/h" },
		"no key":                  func(i *Input) { i.KeyID = "" },
		"no secret":               func(i *Input) { i.Secret = "" },
		"secret newline":          func(i *Input) { i.Secret = "a\nb" },
	} {
		in := s3Input()
		change(&in)
		if _, _, err := Apply(nil, in, now); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestApplySecrets(t *testing.T) {
	now := time.Now()
	b, shown, err := Apply(nil, s3Input(), now)
	if err != nil || len(b.Password) < 20 || shown != b.Password {
		t.Fatalf("first save: %+v %q %v", b, shown, err)
	}
	if Repo(b) != "s3:https://s3.example.com/demo-bucket/one/two" {
		t.Errorf("repo: %s", Repo(b))
	}
	out, _ := json.Marshal(View(b))
	if strings.Contains(string(out), "S3SECRET") || strings.Contains(string(out), b.Password) {
		t.Errorf("the view holds a secret: %s", out)
	}

	keep := s3Input()
	keep.Secret, keep.KeepDaily = "", 9
	n, shown, err := Apply(b, keep, now)
	if err != nil || n.S3.Secret != "S3SECRET" || n.Password != b.Password || shown != "" || n.KeepDaily != 9 {
		t.Errorf("saved again: %+v %q %v", n, shown, err)
	}
	keep.Endpoint = "https://evil.example.com"
	if _, _, err := Apply(b, keep, now); err == nil {
		t.Error("the stored secret would go to another endpoint")
	}
}

func TestSetDatabase(t *testing.T) {
	now := time.Now()
	if err := SetDatabase(nil, "db", true, "", now); err == nil {
		t.Error("switched on with no destination")
	}
	b, _, err := Apply(nil, folderInput(), now)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "-v", "a b", "a;b", "../x", "$(id)"} {
		if SetDatabase(b, bad, true, "", now) == nil {
			t.Errorf("name %q accepted", bad)
		}
	}
	if SetDatabase(b, "db", true, "3:00", now) == nil {
		t.Error("a time that is not HH:MM accepted")
	}
	if err := SetDatabase(b, "db", true, "", now); err != nil || !b.DBs["db"].From.Equal(now) {
		t.Fatalf("on: %v %+v", err, b.DBs)
	}
	later := now.Add(time.Hour)
	_ = SetDatabase(b, "db", true, "", later)
	if !b.DBs["db"].From.Equal(now) {
		t.Error("switching on twice moved the start of its schedule")
	}
	in := folderInput()
	in.At = "14:00"
	if n, _, err := Apply(b, in, later); err != nil || !n.DBs["db"].From.Equal(later) {
		t.Errorf("a new time of day must not count as missed today: %v", err)
	}
	_ = SetDatabase(b, "db", false, "", now)
	if len(b.DBs) != 0 {
		t.Error("still on")
	}
}

// TestJobBody: values reach the job as variables and files, never inside a script or a
// command, and the secrets are not in what `docker inspect` shows.
func TestJobBody(t *testing.T) {
	b, _, err := Apply(nil, s3Input(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	const hostile = `x$(touch /tmp/pwned)";'`
	s := &spec{kind: KindBackup, name: hostile, engine: Postgres, container: hostile, snapshot: hostile, set: *b}
	body := s.body("runner", "/run/docker.sock")
	if !reflect.DeepEqual(body["Entrypoint"], []string{"/bin/sh"}) || !reflect.DeepEqual(body["Cmd"], []string{"/mg-job/job.sh"}) {
		t.Errorf("command: %v %v", body["Entrypoint"], body["Cmd"])
	}
	env := body["Env"].([]string)
	for _, want := range []string{"MG_DB=" + hostile, "MG_CONTAINER=" + hostile, "MG_KEEP_DAILY=7", "MG_KEEP_WEEKLY=4", "MG_NEW=1",
		"RESTIC_REPOSITORY=s3:https://s3.example.com/demo-bucket/one/two", "AWS_DEFAULT_REGION=eu-1"} {
		if !slices.Contains(env, want) {
			t.Errorf("no %s in %q", want, env)
		}
	}
	all := fmt.Sprint(body)
	if strings.Contains(all, "S3SECRET") || strings.Contains(all, b.Password) {
		t.Error("a secret shows in docker inspect")
	}
	files, err := s.files()
	if err != nil {
		t.Fatal(err)
	}
	if tarred := string(files); strings.Contains(tarred, "pwned") || !strings.Contains(tarred, "S3SECRET") || !strings.Contains(tarred, b.Password) {
		t.Error("the files must hold the secrets and no name")
	}

	f, _, _ := Apply(nil, folderInput(), time.Now())
	f.Ready = true
	s.set, s.mount = *f, f.Dir
	body = s.body("runner", "/run/docker.sock")
	hc := body["HostConfig"].(map[string]any)
	if hc["NetworkMode"] != "none" || !slices.Contains(hc["Binds"].([]string), "/var/backups/databases:/repo") {
		t.Errorf("folder job: %v", hc)
	}
	if !slices.Contains(body["Env"].([]string), "MG_NEW=0") {
		t.Error("a repository that held backups may be started anew")
	}
}

// TestHostBelongsToTheServer: restic removes the locks of its own host name whose process
// it cannot see, so two servers with one name would undo each other's. The name must stay,
// because the old backups to remove are found by it.
func TestHostBelongsToTheServer(t *testing.T) {
	host := func(b *store.DBBackup) string {
		t.Helper()
		s := &spec{kind: KindBackup, name: "shop-db", engine: Postgres, set: *b}
		body := s.body("runner", "/run/docker.sock")
		h := body["Hostname"].(string)
		if !slices.Contains(body["Env"].([]string), "MG_HOST="+h) || len(h) > 63 {
			t.Errorf("host %q, env %q", h, body["Env"])
		}
		return h
	}
	a, _, _ := Apply(nil, folderInput(), time.Now())
	b, _, _ := Apply(nil, folderInput(), time.Now())
	if host(a) == host(b) {
		t.Errorf("two servers share the name %s", host(a))
	}
	raw, _ := json.Marshal(a)
	var stored store.DBBackup
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}
	again, _, err := Apply(&stored, s3Input(), time.Now())
	if err != nil || host(again) != host(a) {
		t.Errorf("a save changed %s to %s (%v)", host(a), host(again), err)
	}
	found := false
	for _, step := range restoreSteps(a, "shop-db", &Good{Engine: Postgres}, "runner:latest") {
		found = found || strings.Contains(step.Command, "--host "+host(a)+" ")
	}
	if !found {
		t.Error("the restore by hand looks for another server's backups")
	}
}

func TestScriptsHaveUnixLineEnds(t *testing.T) {
	if got := unix("set -eu\r\necho\n"); got != "set -eu\necho\n" || strings.Contains(jobScript+postgresScript+mysqlScript, "\r") {
		t.Errorf("%q", got)
	}
}

func TestThrowawayBody(t *testing.T) {
	for _, engine := range []string{Postgres, MySQL} {
		body := throwawayBody(&Good{Engine: engine, Image: "timescale/timescaledb:x", Superuser: "demo"}, "sha256:1", "db")
		hc := body["HostConfig"].(map[string]any)
		if hc["NetworkMode"] != "none" || hc["Memory"] == nil {
			t.Errorf("%s: %v", engine, hc)
		}
		for _, k := range []string{"Binds", "Mounts", "PortBindings", "VolumesFrom", "RestartPolicy"} {
			if _, ok := hc[k]; ok {
				t.Errorf("%s: has %s", engine, k)
			}
		}
		if engine == Postgres && !slices.Contains(body["Env"].([]string), "POSTGRES_USER=demo") {
			t.Error("the first role must have the original's name")
		}
	}
}

func TestParseLog(t *testing.T) {
	id := strings.Repeat("ab", 32)
	log := "==> Superuser: demo\n==> Tables: 3\tshop\n==> Tables: x\tbad\nnoise with PASSWORD1 in it\n" +
		"==> Repository: open\n==> Warning: old ones stay\n==> Snapshot: " + id + " 2048 1024\n==> Done\n"
	r := parseLog(strings.NewReader(log), []string{"PASSWORD1", ""})
	if r.superuser != "demo" || r.snapshot != id || r.size != 2048 || r.added != 1024 || r.warning != "old ones stay" || r.repo != repoOpen ||
		!reflect.DeepEqual(r.counts, map[string]int{"shop": 3}) {
		t.Errorf("%+v", r)
	}
	if strings.Contains(r.log, "PASSWORD1") {
		t.Error("the log holds a secret")
	}
	r = parseLog(strings.NewReader(strings.Repeat("a long line of a log\n", 5000)+"==> Failed: no space left\n"), nil)
	if r.message != "no space left" || len(r.log) > maxLog || !strings.HasSuffix(r.log, "no space left\n") {
		t.Errorf("message %q, %d bytes of log", r.message, len(r.log))
	}
}

func TestCompareTables(t *testing.T) {
	type m = map[string]int
	for _, c := range []struct {
		name      string
		want, got m
		n         int
		ok        bool
	}{
		{"all back", m{"shop": 3, "postgres": 0}, m{"shop": 3, "postgres": 0}, 3, true},
		{"made while it was dumped", m{"shop": 3}, m{"shop": 4}, 4, true},
		{"not counted before", nil, m{"shop": 1}, 1, true},
		{"some missing", m{"shop": 3}, m{"shop": 2}, 2, false},
		{"a database missing", m{"shop": 3, "blog": 1}, m{"shop": 3}, 3, false},
		{"nothing back", m{"shop": 3}, m{"shop": 0}, 0, false},
		{"was empty", m{"shop": 0}, m{"shop": 0}, 0, false},
		{"nothing at all", nil, nil, 0, false},
	} {
		if n, err := compareTables(c.want, c.got); n != c.n || (err == nil) != c.ok {
			t.Errorf("%s: %d, %v", c.name, n, err)
		}
	}
}

func TestRecordIsBounded(t *testing.T) {
	r := &Record{}
	for i := 0; i < 100; i++ {
		r.add(Run{ID: fmt.Sprint(i), Kind: KindBackup, Log: "log"})
	}
	if len(r.Runs) != keepRuns || r.Runs[0].ID != "99" || r.Runs[keepLogs-1].Log == "" || r.Runs[keepLogs].Log != "" {
		t.Errorf("%d runs, newest %s", len(r.Runs), r.Runs[0].ID)
	}
	// The newest run of the other kind stays, however many come after it.
	for _, id := range []string{"old test", "test"} {
		r.add(Run{ID: id, Kind: KindTest})
	}
	for range 100 {
		r.add(Run{Kind: KindBackup})
	}
	if last := r.last(KindTest); len(r.Runs) != keepRuns || last == nil || last.ID != "test" || r.Runs[keepRuns-2].Kind != KindBackup {
		t.Errorf("%d runs, last test %+v", len(r.Runs), last)
	}
}

func TestRestoreSteps(t *testing.T) {
	b, _, _ := Apply(nil, s3Input(), time.Now())
	b.S3.KeyID = `KEY'$(id)`
	all := ""
	for _, s := range restoreSteps(b, "shop-db", &Good{Engine: MySQL}, "runner:latest") {
		all += s.Command + "\n"
	}
	if strings.Contains(all, b.Password) || strings.Contains(all, "S3SECRET") {
		t.Error("the commands hold a secret")
	}
	for _, want := range []string{"/shop-db.sql > shop-db.sql", "--tag shop-db", `'KEY'\''$(id)'`} {
		if !strings.Contains(all, want) {
			t.Errorf("no %s in\n%s", want, all)
		}
	}
}

func TestUnreadableHistoryIsKept(t *testing.T) {
	p := filepath.Join(t.TempDir(), "dbbackups.json")
	if err := os.WriteFile(p, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := loadRecords(p); len(got) != 0 {
		t.Errorf("%v", got)
	}
	if b, err := os.ReadFile(p + ".bad"); err != nil || string(b) != "{broken" {
		t.Errorf("the broken file is gone: %v", err)
	}
}
