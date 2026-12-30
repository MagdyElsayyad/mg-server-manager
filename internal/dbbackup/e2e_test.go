//go:build e2e

package dbbackup

// Real databases, real restic, real Docker. Not part of `go test ./...`:
//
//	docker build --target runner -t mglab-dbbackup-runner .
//	go test -tags e2e -run E2E -v ./internal/dbbackup
//
// It works only on containers it starts itself, all named mglab-dbbackup-*.

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"servergate/internal/docker"
	"servergate/internal/store"
)

const (
	e2eRunner = "mglab-dbbackup-runner"
	e2ePG     = "mglab-dbbackup-e2e-pg"
	e2eMaria  = "mglab-dbbackup-e2e-maria"
	e2eS3     = "mglab-dbbackup-e2e-s3"
)

func dockerCLI(t *testing.T, stdin string, args ...string) string {
	t.Helper()
	cmd := exec.Command("docker", args...)
	cmd.Stdin = strings.NewReader(stdin)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("docker %s: %v\n%s", args[0], err, errb.String())
	}
	return strings.TrimSpace(out.String())
}

func startE2E(t *testing.T, name string, args ...string) {
	t.Helper()
	dockerCLI(t, "", append([]string{"run", "-d", "--rm", "--name", name}, args...)...)
	t.Cleanup(func() { _ = exec.Command("docker", "stop", "-t", "2", name).Run() })
}

func waitReady(t *testing.T, name, script string) {
	t.Helper()
	for i := 0; i < 120; i++ {
		if exec.Command("docker", "exec", name, "sh", "-c", script, "db", "ready").Run() == nil {
			return
		}
		time.Sleep(time.Second)
	}
	t.Fatalf("%s did not start", name)
}

const pgData = `
create extension pg_trgm;
create role reader login password 'r'; create role "Odd-Role"; grant reader to "Odd-Role";
create table orders(id serial primary key, note text);
insert into orders(note) select md5(i::text) from generate_series(1, 50000) i;
create table "Odd Table"(a int primary key, o int references orders(id)); insert into "Odd Table" values (1, 1);
create view v as select * from orders; grant select on orders to reader;
create materialized view mv as select count(*) from orders;
create database "host=nowhere port=1";
create database "it's; $(touch /tmp/pwned)";
`

const mariaData = `
create table posts(id int auto_increment primary key, t text, b blob);
insert into posts(t, b) values ('two \r\n lines', x'00ff0a0d'), ('second', null);
create table log(id int) engine=aria;
create view pv as select id from posts;
delimiter ;;
create procedure p() begin select 1; end;;
create trigger tr after insert on posts for each row begin insert into log values (new.id); end;;
delimiter ;
create event ev on schedule every 1 second do insert into log values (99);
create database ` + "`odd db`; create table `odd db`.`t 1`(id int);\n"

func TestE2E(t *testing.T) {
	sock := "/var/run/docker.sock"
	namePrefix, pollEvery = "mglab-dbbackup-", 300*time.Millisecond
	dir := t.TempDir()
	repo := filepath.Join(dir, "repo")
	// The repository belongs to root: let a container empty it.
	t.Cleanup(func() {
		_ = exec.Command("docker", "run", "--rm", "--name", "mglab-dbbackup-e2e-rm", "-v", dir+":/d", "--entrypoint", "rm", e2eRunner, "-rf", "/d/repo", "/d/repo2").Run()
	})
	st, err := store.Open(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var told []string
	m := New(Deps{Docker: docker.New(sock), Store: st, DataDir: dir, Image: e2eRunner,
		Socket: func(context.Context) (string, error) { return sock, nil },
		Notify: func(key, msg string, firing bool) { told = append(told, key+": "+msg) }})
	m.clean = true // leaves other people's containers alone

	startE2E(t, e2ePG, "-e", "POSTGRES_USER=demo", "-e", "POSTGRES_PASSWORD=demo-pw-1", "-e", "POSTGRES_DB=shop", "postgres:16-alpine")
	// The password comes from a file, as with compose secrets.
	startE2E(t, e2eMaria, "-e", "MARIADB_ROOT_PASSWORD_FILE=/etc/hostname", "-e", "MARIADB_DATABASE=blog", "mariadb:11")
	waitReady(t, e2ePG, postgresScript)
	waitReady(t, e2eMaria, mysqlScript)
	dockerCLI(t, pgData, "exec", "-i", e2ePG, "psql", "-q", "-v", "ON_ERROR_STOP=1", "-U", "demo", "-d", "shop")
	dockerCLI(t, mariaData, "exec", "-i", e2eMaria, "sh", "-c", `mariadb -uroot -p"$(cat /etc/hostname)" blog`)

	configure := func(in Input) {
		t.Helper()
		in.At, in.KeepDaily, in.KeepWeekly = "03:00", 7, 4
		if err := st.Update(func(s *store.State) error {
			next, _, err := Apply(s.DBBackup, in, time.Now())
			if err == nil {
				s.DBBackup = next
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	do := func(name, kind string) Run {
		t.Helper()
		if err := m.begin(name, kind); err != nil {
			t.Fatal(err)
		}
		m.run(context.Background(), name, kind, "manual", "demo")
		r := m.History(name).Runs[0]
		t.Logf("%s of %s: %s in %s, %d tables, %d bytes, message %q, warning %q\n%s", kind, name, r.State,
			r.Finished.Sub(r.Started).Round(time.Millisecond), r.Tables, r.Size, r.Message, r.Warning, r.Log)
		if left := dockerCLI(t, "", "ps", "-aq", "--filter", "label="+docker.LabelJob+"="+labelValue); left != "" {
			t.Errorf("containers left behind: %s", left)
		}
		return r
	}
	snapshots := func(name string) int {
		b := st.Snapshot().DBBackup
		out := dockerCLI(t, "", "run", "--rm", "--name", "mglab-dbbackup-e2e-ls", "-e", "RESTIC_PASSWORD="+b.Password, "-v", b.Dir+":/repo",
			"--entrypoint", "restic", e2eRunner, "-r", "/repo", "--json", "snapshots", "--tag", name)
		return strings.Count(out, `"short_id"`)
	}

	configure(Input{Settings: Settings{Kind: KindFolder, Dir: repo}})
	for name, tables := range map[string]int{e2ePG: 2, e2eMaria: 3} {
		if r := do(name, KindBackup); r.State != StateOK || r.Tables != tables || r.Size == 0 {
			t.Fatalf("backup: %+v", r)
		}
		if r := do(name, KindTest); r.State != StateOK || r.Tables != tables {
			t.Fatalf("restore test: %+v", r)
		}
	}
	if out := dockerCLI(t, "", "exec", e2ePG, "ls", "/tmp"); strings.Contains(out, "pwned") {
		t.Error("a database's name was run as a command")
	}

	// The commands the page shows for a restore by hand.
	const fresh = "mglab-dbbackup-e2e-new"
	for name, start := range map[string][]string{
		e2ePG:    {"-e", "POSTGRES_USER=demo", "-e", "POSTGRES_PASSWORD=x", "postgres:16-alpine"},
		e2eMaria: {"-e", "MARIADB_ALLOW_EMPTY_ROOT_PASSWORD=1", "mariadb:11"},
	} {
		script, count := postgresScript, []string{"psql", "-U", "demo", "-d", "shop", "-Atc", "select count(*) from orders"}
		want := "50000"
		if name == e2eMaria {
			script, count, want = mysqlScript, []string{"mariadb", "-uroot", "-Ne", "select count(*) from blog.posts"}, "2"
		}
		dockerCLI(t, "", append([]string{"run", "-d", "--rm", "--name", fresh}, start...)...)
		waitReady(t, fresh, script)
		for i, s := range m.History(name).Restore {
			if i == 0 {
				continue // asks for the password
			}
			// Here there is no terminal, and the new server has no password to ask for.
			c := strings.NewReplacer("new-database", fresh, "exec -it", "exec -i", "-uroot -p", "-uroot").Replace(s.Command)
			cmd := exec.Command("bash", "-c", c)
			cmd.Dir, cmd.Env = dir, append(os.Environ(), "RESTIC_PASSWORD="+st.Snapshot().DBBackup.Password)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("by hand: %s: %v\n%s", c, err, out)
			} else {
				t.Logf("by hand: %s\n%.1500s", c, out)
			}
		}
		if got := dockerCLI(t, "", append([]string{"exec", fresh}, count...)...); got != want {
			t.Errorf("%s restored by hand: %s rows, want %s", name, got, want)
		}
		_ = exec.Command("docker", "stop", "-t", "2", fresh).Run()
		time.Sleep(time.Second) // for --rm
	}

	// A wrong password: the dump fails, nothing is saved and the last good backup stays.
	before := snapshots(e2eMaria)
	dockerCLI(t, "alter user root@localhost identified by 'changed';", "exec", "-i", e2eMaria, "sh", "-c", `mariadb -uroot -p"$(cat /etc/hostname)"`)
	if r := do(e2eMaria, KindBackup); r.State != StateFailed || !strings.Contains(r.Message, "Access denied") {
		t.Errorf("wrong password: %+v", r)
	}
	if n := snapshots(e2eMaria); n != before {
		t.Errorf("snapshots after a failed dump: %d, want %d", n, before)
	}
	if r := do(e2eMaria, KindTest); r.State != StateOK {
		t.Errorf("restore test after a failed backup: %+v", r)
	}
	if len(told) != 1 {
		t.Errorf("told: %q", told)
	}

	// The database server inside its container is stopped in the middle of the dump.
	dockerCLI(t, "create table big as select i, repeat(md5(i::text), 20) from generate_series(1, 1500000) i;",
		"exec", "-i", e2ePG, "psql", "-q", "-U", "demo", "-d", "shop")
	before = snapshots(e2ePG)
	go func() {
		for i := 0; i < 600; i++ {
			out, _ := exec.Command("docker", "exec", e2ePG, "psql", "-U", "demo", "-d", "shop", "-Atc",
				"select pg_terminate_backend(pid) from pg_stat_activity where application_name = 'pg_dump' and query like 'COPY public.big%'").Output()
			if strings.Contains(string(out), "t") {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
	}()
	if r := do(e2ePG, KindBackup); r.State != StateFailed || !strings.Contains(r.Message, "dump failed") {
		t.Errorf("dump cut off: %+v", r)
	}
	if n := snapshots(e2ePG); n != before {
		t.Errorf("snapshots after a cut-off dump: %d, want %d", n, before)
	}

	// To another folder with another password, and back with none typed.
	first := st.Snapshot().DBBackup.Password
	other := Input{Settings: Settings{Kind: KindFolder, Dir: repo + "2"}, Password: "another password"}
	configure(other)
	if r := do(e2ePG, KindBackup); r.State != StateOK {
		t.Errorf("backup to the second folder: %+v", r)
	}
	configure(Input{Settings: Settings{Kind: KindFolder, Dir: repo}})
	if r := do(e2ePG, KindBackup); r.State != StateOK || st.Snapshot().DBBackup.Password != first {
		t.Errorf("back at the first folder: %+v", r)
	}
	// The same day's earlier backup is still there.
	if n := snapshots(e2ePG); n != before+1 {
		t.Errorf("snapshots after a second good backup on one day: %d, want %d", n, before+1)
	}
	// A password that does not open what is there: refused by restic, and then replaceable.
	_ = st.Update(func(s *store.State) error {
		s.DBBackup.Password, s.DBBackup.Passwords = "wrong password", nil
		return nil
	})
	if r := do(e2ePG, KindBackup); r.State != StateFailed || !strings.Contains(r.Message, "password does not open") {
		t.Errorf("wrong backup password: %+v", r)
	}
	configure(Input{Settings: Settings{Kind: KindFolder, Dir: repo}, Password: first})
	if r := do(e2ePG, KindBackup); r.State != StateOK {
		t.Errorf("the right backup password again: %+v", r)
	}

	// Another server is in the middle of a backup to the same folder. This one has an old
	// backup to remove, and must wait with that: it would delete what the other one has
	// uploaded so far.
	b := st.Snapshot().DBBackup
	_ = st.Update(func(s *store.State) error { s.DBBackup.KeepDaily, s.DBBackup.KeepWeekly = 1, 0; return nil })
	restic := func(host, script string) *exec.Cmd {
		return exec.Command("docker", "run", "--rm", "--init", "--name", "mglab-dbbackup-e2e-restic-"+newID(), "--hostname", host, "-e", "RESTIC_PASSWORD="+b.Password,
			"-e", "RESTIC_REPOSITORY=/repo", "-v", b.Dir+":/repo", "--entrypoint", "sh", e2eRunner, "-c", script)
	}
	if out, err := restic(hostOf(b), "head -c 5000000 /dev/urandom | restic backup --time '2020-01-01 00:00:00' --host "+hostOf(b)+" --tag "+e2ePG+" --stdin").CombinedOutput(); err != nil {
		t.Fatalf("an old backup: %v\n%s", err, out)
	}
	before = snapshots(e2ePG)
	const elsewhere = "mg-server-gate-elsewhere"
	elsewhereDone := make(chan error, 1)
	go func() {
		// As in a real job, restic is not among the container's first processes: it looks for
		// a lock's process by its number.
		out, err := restic(elsewhere, "for i in $(seq 50); do /bin/true; done; restic backup --host "+elsewhere+
			" --tag elsewhere --stdin-from-command -- sh -c 'head -c 60000000 /dev/urandom; sleep 45'; exit $?").CombinedOutput()
		t.Logf("the other server's backup: %v\n%s", err, out)
		elsewhereDone <- err
	}()
	time.Sleep(10 * time.Second) // for its first packs
	if r := do(e2ePG, KindBackup); r.State != StateOK || r.Warning != "" {
		t.Errorf("backup next to another server's: %+v", r)
	}
	if err := <-elsewhereDone; err != nil || snapshots("elsewhere") != 1 {
		t.Errorf("the other server's backup: %v", err)
	}
	if n := snapshots(e2ePG); n >= before+1 {
		t.Errorf("no old backup was removed: %d snapshots, %d before", n, before)
	}
	if out, err := restic(elsewhere, "restic check && restic dump latest --tag elsewhere /stdin >/dev/null").CombinedOutput(); err != nil {
		t.Errorf("the repository was damaged: %v\n%s", err, out)
	}

	// The repository disappears, as when its disk is not mounted.
	dockerCLI(t, "", "run", "--rm", "--name", "mglab-dbbackup-e2e-mv", "-v", dir+":/d", "--entrypoint", "mv", e2eRunner, "/d/repo", "/d/away")
	if r := do(e2ePG, KindBackup); r.State != StateFailed || !strings.Contains(r.Message, "not mounted") {
		t.Errorf("missing repository: %+v", r)
	}
	dockerCLI(t, "", "run", "--rm", "--name", "mglab-dbbackup-e2e-mv", "-v", dir+":/d", "--entrypoint", "sh", e2eRunner, "-c", "rm -rf /d/repo /d/away")

	// S3: rclone's server stands in for a bucket.
	startE2E(t, e2eS3, "--entrypoint", "sh", e2eRunner, "-c",
		"apk add --no-cache rclone >/dev/null && mkdir -p /s3/demo-bucket && exec rclone serve s3 --addr :8080 --auth-key demo-key,demo-secret /s3")
	addr := dockerCLI(t, "", "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", e2eS3)
	for i := 0; i < 60 && exec.Command("docker", "exec", e2eS3, "curl", "-s", "-o", "/dev/null", "http://127.0.0.1:8080").Run() != nil; i++ {
		time.Sleep(time.Second)
	}
	s3 := Input{Settings: Settings{Kind: KindS3, Endpoint: "http://" + addr + ":8080", Bucket: "demo-bucket", Prefix: "gate/db",
		Region: "us-east-1", KeyID: "demo-key"}, Secret: "demo-secret"}
	configure(s3)
	if r := do(e2ePG, KindBackup); r.State != StateOK {
		t.Fatalf("backup to S3: %+v", r)
	}
	if r := do(e2ePG, KindTest); r.State != StateOK || r.Tables != 3 {
		t.Fatalf("restore test from S3: %+v", r)
	}
	s3.Secret = "wrong-secret"
	configure(s3)
	if r := do(e2ePG, KindBackup); r.State != StateFailed || strings.Contains(r.Log+r.Message, "wrong-secret") {
		t.Errorf("wrong S3 secret: %+v", r)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "dbbackups.json")); bytes.Contains(b, []byte(st.Snapshot().DBBackup.Password)) {
		t.Error("the backup password is in the history file")
	}
}
