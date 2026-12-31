package deploy

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"servergate/internal/store"
)

// The check runs for real in these tests, in every shell found here, with a docker,
// a date and a sleep of its own: sleeping only moves the clock file on.
const (
	dockerScript = `#!/bin/sh
now=$(cat "$FAKE/clock")
case $1 in
ps) cat "$FAKE/ps" ;;
inspect)
  # As the real one: a field it does not know (it is .ID) makes a missing .State.Health an error.
  case $* in *'{{.Id}}'*) echo 'template parsing error: map has no entry for key "Health"' >&2; exit 1 ;; esac
  # The newest inspect.<second> file that is not in the future.
  at=$now
  while [ ! -f "$FAKE/inspect.$at" ]; do at=$((at - 1)); done
  if grep -q DOWN "$FAKE/inspect.$at"; then echo "Cannot connect to the Docker daemon" >&2; exit 1; fi
  for id in "$@"; do grep "^$id|" "$FAKE/inspect.$at"; done
  exit 0
  ;;
logs) for id in "$@"; do :; done; echo "a line of $id"; echo "its last words" >&2 ;;
compose) exit 0 ;;
*) echo "unexpected: docker $*" >&2; exit 1 ;;
esac
`
	gitScript = "#!/bin/sh\ncase \"$*\" in 'rev-parse HEAD') echo " + shaA + " ;; esac\n"
	// Functions, not files in PATH: busybox's sh prefers its own date and sleep to those.
	fakeTime = "date() { cat \"$FAKE/clock\"; }\nsleep() { echo $(($(date) + $1)) >\"$FAKE/clock\"; }\n"
)

const appDir = "/opt/apps/shop"

// box is one fake server: which containers Docker lists, and what they look like at
// each second.
type box struct {
	ps     []string         // ID|oneoff|working dir
	states map[int][]string // from this second on: ID|started|state|exit code|health|name|service
}

// shells lists the shells to run the scripts in: the runner image has busybox.
func shells(t *testing.T) map[string][]string {
	out := map[string][]string{}
	for name, argv := range map[string][]string{"sh": {"sh"}, "dash": {"dash"}, "bash": {"bash", "--posix"}, "busybox": {"busybox", "sh"}} {
		if p, err := exec.LookPath(argv[0]); err == nil {
			out[name] = append([]string{p}, argv[1:]...)
		}
	}
	if len(out) == 0 {
		t.Skip("no shell to run the script with")
	}
	return out
}

func write(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

// setUp puts the fakes and b in a folder and returns the environment that uses them.
func (b box) setUp(t *testing.T, dir string) []string {
	t.Helper()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"docker": dockerScript, "git": gitScript} {
		write(t, filepath.Join(bin, name), body, 0o755)
	}
	write(t, filepath.Join(dir, "clock"), "0\n", 0o644)
	write(t, filepath.Join(dir, "ps"), strings.Join(b.ps, "\n")+"\n", 0o644)
	write(t, filepath.Join(dir, "inspect.0"), "", 0o644)
	for at, lines := range b.states {
		write(t, filepath.Join(dir, "inspect."+strconv.Itoa(at)), strings.Join(lines, "\n")+"\n", 0o644)
	}
	return []string{"PATH=" + bin + ":/usr/bin:/bin", "FAKE=" + dir}
}

func clock(t *testing.T, dir string) int {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "clock"))
	if err != nil {
		t.Fatal(err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func exitCode(t *testing.T, err error) int {
	t.Helper()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	if err != nil {
		t.Fatal(err)
	}
	return 0
}

func lastLine(out string) string {
	l := strings.Split(strings.TrimSpace(out), "\n")
	return strings.TrimPrefix(l[len(l)-1], "==> ")
}

func TestCheckScript(t *testing.T) {
	const web, db = "aa11", "bb22"
	here := func(ids ...string) (l []string) {
		for _, id := range ids {
			l = append(l, id+"|False|"+appDir)
		}
		return l
	}
	up := func(id, svc, health string) string {
		return id + "|t1|running|0|" + health + "|/shop-" + svc + "-1|" + svc
	}
	loop := map[int][]string{} // caught running at every look, each time started anew
	for at := 0; at < 80; at += 2 {
		loop[at] = []string{fmt.Sprintf("%s|t%d|running|0||/shop-web-1|web", web, at)}
	}
	for _, c := range []struct {
		name     string
		box      box
		limit    int
		before   bool // take the snapshot first, as the runner does
		ok       bool
		last     string   // the run's message
		from, to int      // when it ends
		logs     string   // the container whose log is shown
		skip     []string // other checkouts inside the app's folder
	}{
		{name: "healthy after a while", box: box{here(web), map[int][]string{0: {up(web, "web", "starting")}, 5: {up(web, "web", "healthy")}}},
			limit: 60, ok: true, last: "The app is up: 1 container(s) checked", from: 15, to: 20},
		{name: "one-shot service that ended well", box: box{here(web, db), map[int][]string{0: {up(web, "web", ""), db + "|t1|exited|0||/shop-migrate-1|migrate"}}},
			limit: 60, ok: true, last: "The app is up: 2 container(s) checked", from: 10, to: 12},
		{name: "one-shot service that failed", box: box{here(web, db), map[int][]string{0: {up(web, "web", ""), db + "|t1|exited|3||/shop-migrate-1|migrate"}}},
			limit: 60, last: "migrate exited with code 3", to: 0, logs: db},
		{name: "unhealthy", box: box{here(db, web), map[int][]string{0: {up(db, "db", "healthy"), up(web, "web", "starting")}, 6: {up(db, "db", "healthy"), up(web, "web", "unhealthy")}}},
			limit: 60, last: "web is unhealthy", from: 6, to: 8, logs: web},
		{name: "never healthy", box: box{here(web), map[int][]string{0: {up(web, "web", "starting")}}},
			limit: 30, last: "Not up after 30 seconds: web is not healthy yet", from: 30, to: 32, logs: web},
		{name: "crash loop", box: box{here(web), map[int][]string{0: {up(web, "web", "")}, 2: {web + "|t2|restarting|7||/shop-web-1|web"}}},
			limit: 20, last: "Not up after 20 seconds: web keeps restarting (exit code 7)", from: 20, to: 22, logs: web},
		{name: "crash loop seen only while it runs", box: box{here(web), loop},
			limit: 20, last: "Not up after 20 seconds: web keeps restarting", from: 20, to: 22, logs: web},
		{name: "restarts until its database is up", box: box{here(web), map[int][]string{0: {web + "|t1|restarting|1||/shop-web-1|web"}, 8: {web + "|t2|running|0||/shop-web-1|web"}}},
			limit: 20, ok: true, last: "The app is up: 1 container(s) checked", from: 18, to: 22},
		{name: "dies within the settle time", box: box{here(web), map[int][]string{0: {up(web, "web", "")}, 7: {web + "|t1|exited|1||/shop-web-1|web"}}},
			limit: 60, last: "web exited with code 1", from: 7, to: 9, logs: web},
		{name: "up at the very end of the wait", box: box{here(web), map[int][]string{0: {up(web, "web", "starting")}, 10: {up(web, "web", "healthy")}}},
			limit: 10, ok: true, last: "The app is up: 1 container(s) checked", from: 20, to: 22},
		{name: "no compose containers at all", box: box{},
			limit: 60, ok: true, last: "The command started no docker compose containers from this folder: nothing to check"},
		{name: "broken containers of other folders and one-off runs", box: box{
			[]string{web + "|False|" + appDir + "-staging", db + "|False|/opt/apps", "cc33|True|" + appDir},
			map[int][]string{0: {up(web, "web", "unhealthy"), db + "|t1|exited|1||/x|x", "cc33|t1|exited|1||/shop-web-run-1|web"}}},
			limit: 60, ok: true, last: "The command started no docker compose containers from this folder: nothing to check"},
		{name: "compose file in a subfolder", box: box{[]string{web + "|False|" + appDir + "/deploy"}, map[int][]string{0: {up(web, "web", "unhealthy")}}},
			limit: 60, last: "web is unhealthy", logs: web},
		{name: "broken containers of other apps inside the folder", box: box{
			[]string{web + "|False|" + appDir, db + "|False|" + appDir + "/blog", "cc33|False|" + appDir + "/blog/deploy", "dd44|False|" + appDir + "/blogs"},
			map[int][]string{0: {up(web, "web", ""), db + "|t1|exited|1||/blog-db-1|db", "cc33|t1|restarting|1||/deploy-web-1|web", up("dd44", "api", "")}}},
			skip: []string{appDir + "/blog", appDir + "/staging"}, limit: 60, ok: true, last: "The app is up: 2 container(s) checked", from: 10, to: 12},
		{name: "names that look like patterns are only names", box: box{
			[]string{web + "|False|" + appDir, db + "|False|" + appDir + "/x"},
			map[int][]string{0: {up(web, "web", ""), db + "|t1|exited|1||/x-db-1|db"}}},
			skip: []string{appDir + "/*"}, limit: 60, last: "db exited with code 1", logs: db},
		{name: "old stopped container the command left alone", box: box{here(web, db), map[int][]string{0: {up(web, "web", ""), db + "|t0|exited|137||/shop-old-1|old"}}},
			before: true, limit: 60, ok: true, last: "The app is up: 1 container(s) checked", from: 10, to: 12},
		{name: "a running container is checked even if untouched", box: box{here(web), map[int][]string{0: {up(web, "web", "unhealthy")}}},
			before: true, limit: 60, last: "web is unhealthy", logs: web},
		{name: "in a crash loop since before the deploy", box: box{here(web), map[int][]string{0: {web + "|t0|restarting|1||/shop-web-1|web"}}},
			before: true, limit: 20, last: "Not up after 20 seconds: web keeps restarting (exit code 1)", from: 20, to: 22, logs: web},
		{name: "Docker does not answer for a moment", box: box{here(web), map[int][]string{0: {"DOWN"}, 3: {up(web, "web", "")}}},
			limit: 60, ok: true, last: "The app is up: 1 container(s) checked", from: 14, to: 16},
		{name: "Docker does not answer", box: box{here(web), map[int][]string{0: {"DOWN"}}},
			limit: 10, last: "Not up after 10 seconds: Docker did not list the containers: Cannot connect to the Docker daemon", from: 10, to: 12},
	} {
		for shell, argv := range shells(t) {
			t.Run(c.name+"/"+shell, func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				env := append(c.box.setUp(t, dir), "MG_DIR="+appDir)
				script := filepath.Join(dir, "check.sh")
				write(t, script, fakeTime+checkScript, 0o644)
				if c.skip != nil {
					write(t, filepath.Join(dir, "check-skip"), strings.Join(c.skip, "\n")+"\n", 0o644)
				}
				run := func(arg string) (string, int) {
					cmd := exec.Command(argv[0], append(slices.Clone(argv[1:]), script, arg)...)
					cmd.Env = env
					out, err := cmd.CombinedOutput()
					return string(out), exitCode(t, err)
				}
				if c.before {
					if out, code := run("before"); code != 0 || out != "" {
						t.Fatalf("before: exit %d, %q", code, out)
					}
				}
				out, code := run(strconv.Itoa(c.limit))
				if (code == 0) != c.ok || lastLine(out) != c.last {
					t.Fatalf("exit %d, want ok=%v and the last line %q:\n%s", code, c.ok, c.last, out)
				}
				if at := clock(t, dir); at < c.from || at > c.to {
					t.Errorf("ended at %d s, want %d to %d:\n%s", at, c.from, c.to, out)
				}
				if got := strings.Contains(out, "    its last words"); got != (c.logs != "") {
					t.Errorf("shows a container's log: %v:\n%s", got, out)
				}
				if c.logs != "" && !strings.Contains(out, "    a line of "+c.logs) {
					t.Errorf("not the log of %s:\n%s", c.logs, out)
				}
			})
		}
	}
}

// What the deploy command did to containers that were there before it: the clock moves
// from 0 to 5 while it runs.
func TestCheckScriptAfterCommand(t *testing.T) {
	const blue, green = "aa11", "bb22"
	const blueUp, greenUp = blue + "|t0|running|0|healthy|/shop-blue-1|blue", green + "|t5|running|0|healthy|/shop-green-1|green"
	for _, c := range []struct {
		name   string
		states map[int][]string
		ok     bool
		last   string
	}{
		{"a one-shot service fails again", map[int][]string{0: {blue + "|t0|exited|1||/shop-migrate-1|migrate"}, 5: {blue + "|t5|exited|1||/shop-migrate-1|migrate"}},
			false, "migrate exited with code 1"},
		{"it stops the old version", map[int][]string{0: {blueUp}, 5: {blue + "|t0|exited|143||/shop-blue-1|blue", greenUp}},
			true, "The app is up: 1 container(s) checked"},
		{"it stops an old version that ignores SIGTERM", map[int][]string{0: {blueUp}, 5: {blue + "|t0|exited|137||/shop-blue-1|blue", greenUp}},
			true, "The app is up: 1 container(s) checked"},
		{"the old version is out of memory", map[int][]string{0: {blueUp}, 5: {blue + "|t0|exited|137, out of memory||/shop-blue-1|blue", greenUp}},
			false, "blue exited with code 137, out of memory"},
		{"the old version fails by itself", map[int][]string{0: {blueUp}, 5: {blue + "|t0|exited|1||/shop-blue-1|blue", greenUp}},
			false, "blue exited with code 1"},
		{"the old version is killed after the command", map[int][]string{0: {blueUp}, 9: {blue + "|t0|exited|137||/shop-blue-1|blue"}},
			false, "blue exited with code 137"},
		{"a restarted one is killed", map[int][]string{0: {blueUp}, 5: {blue + "|t4|exited|143||/shop-blue-1|blue"}},
			false, "blue exited with code 143"},
		{"a new one is killed", map[int][]string{0: {blueUp}, 5: {blueUp, green + "|t5|exited|137||/shop-green-1|green"}},
			false, "green exited with code 137"},
	} {
		for shell, argv := range shells(t) {
			t.Run(c.name+"/"+shell, func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				env := append(box{[]string{blue + "|False|" + appDir, green + "|False|" + appDir}, c.states}.setUp(t, dir), "MG_DIR="+appDir)
				script := filepath.Join(dir, "check.sh")
				write(t, script, fakeTime+checkScript, 0o644)
				var out []byte
				var err error
				for _, arg := range []string{"before", "60"} {
					cmd := exec.Command(argv[0], append(slices.Clone(argv[1:]), script, arg)...)
					cmd.Env = env
					out, err = cmd.CombinedOutput()
					if arg == "before" {
						write(t, filepath.Join(dir, "clock"), "5\n", 0o644)
					}
				}
				if (exitCode(t, err) == 0) != c.ok || lastLine(string(out)) != c.last {
					t.Errorf("%v, want ok=%v and the last line %q:\n%s", err, c.ok, c.last, out)
				}
			})
		}
	}
}

func specFiles(t *testing.T, s Spec) map[string]string {
	t.Helper()
	b, err := s.Files()
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	tr := tar.NewReader(bytes.NewReader(b))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return files
		}
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(tr)
		files[filepath.Base(h.Name)] = string(body)
	}
}

// TestRunScriptChecks runs the runner's whole script: the check decides how the deploy
// ends, and its last line becomes the message. Without the option nothing is checked.
func TestRunScriptChecks(t *testing.T) {
	for shell, argv := range shells(t) {
		for _, c := range []struct {
			name, health, command string
			checkUp               int
			ok                    bool
			last                  string
		}{
			{"up", "healthy", DefaultCommand, 60, true, "Deploy finished"},
			{"unhealthy", "unhealthy", DefaultCommand, 60, false, "web is unhealthy"},
			{"unhealthy, no check", "unhealthy", DefaultCommand, 0, true, "Deploy finished"},
			{"the command fails", "healthy", "echo no such service\nexit 4", 60, false, "no such service"},
		} {
			t.Run(shell+"/"+c.name, func(t *testing.T) {
				dir := t.TempDir()
				app, mg := filepath.Join(dir, "app"), filepath.Join(dir, "mg-deploy")
				env := box{[]string{"aa11|False|" + app}, map[int][]string{0: {"aa11|t1|running|0|" + c.health + "|/shop-web-1|web"}}}.setUp(t, dir)
				files := specFiles(t, Spec{App: "abcd1234", Name: "shop", Repo: "https://github.com/o/r.git", Branch: "main", Auth: "none",
					Dir: app, Command: c.command, TimeoutMin: 5, CheckUp: c.checkUp})
				if _, ok := files["check.sh"]; ok != (c.checkUp > 0) {
					t.Errorf("carries the check: %v", ok)
				}
				if err := os.Mkdir(mg, 0o700); err != nil {
					t.Fatal(err)
				}
				for name, body := range files {
					if name == "check.sh" {
						body = fakeTime + body
					}
					body = strings.ReplaceAll(body, "/tmp/mg-home", filepath.Join(dir, "home"))
					write(t, filepath.Join(mg, name), strings.ReplaceAll(body, "/mg-deploy", mg), 0o600)
				}
				cmd := exec.Command(argv[0], append(slices.Clone(argv[1:]), filepath.Join(mg, "run.sh"))...)
				cmd.Env = env
				out, err := cmd.CombinedOutput()
				if (exitCode(t, err) == 0) != c.ok || lastLine(string(out)) != c.last {
					t.Fatalf("%v, want ok=%v and the last line %q:\n%s", err, c.ok, c.last, out)
				}
				if got := strings.Contains(string(out), "Checking that the app came up"); got != (c.checkUp > 0 && c.name != "the command fails") {
					t.Errorf("checked: %v:\n%s", got, out)
				}
			})
		}
	}
}

func TestCheckUpLimit(t *testing.T) {
	for _, c := range []struct {
		seconds, timeout int
		ok               bool
	}{{0, 1, true}, {10, 1, true}, {20, 1, true}, {21, 1, false}, {59, 1, false}, {60, 20, true}, {600, 20, true},
		{560, 10, true}, {561, 10, false}, {599, 10, false}, {-1, 20, false}, {9, 20, false}, {601, 20, false}} {
		if err := CheckUpLimit(c.seconds, c.timeout); (err == nil) != c.ok {
			t.Errorf("%d s in %d min: %v", c.seconds, c.timeout, err)
		}
	}
	if err := CheckUpLimit(599, 10); err == nil || !strings.Contains(err.Error(), "at most 560 seconds") {
		t.Errorf("the message does not say how long it may wait: %v", err)
	}
	// The limit counts the settle time the script uses.
	if !strings.Contains(checkScript, "\nsettle="+strconv.Itoa(checkSettle)+" ") {
		t.Error("the script's settle time is not checkSettle")
	}
	s := Spec{App: "abcd1234", Repo: "https://github.com/o/r.git", Branch: "main", Auth: "none", Dir: appDir, Command: DefaultCommand, CheckUp: 60}
	if err := s.Check(); err != nil { // no time limit given: the default one counts
		t.Error(err)
	}
	s.CheckUp = 5
	if s.Check() == nil {
		t.Error("a server takes a wait that is out of range")
	}
	s.CheckUp = 60
	s.CheckSkip = []string{appDir + "/staging", appDir + "/a/b"}
	if err := s.Check(); err != nil {
		t.Errorf("folders inside the app's: %v", err)
	}
	// They reach a shell script: only clean folders inside the app's own.
	for _, bad := range []string{"/opt/apps/other", appDir, appDir + "/../x", appDir + "/x/", appDir + "//x", appDir + "/x y", appDir + "/*", appDir + "/x\n/etc", appDir + "-x/y"} {
		s.CheckSkip = []string{bad}
		if s.Check() == nil {
			t.Errorf("a server takes %q as a folder to leave out", bad)
		}
	}
}

// A server too old for the check deploys without it: the core sees that it echoed no
// wait, and the success says so instead of passing for a checked one. The spec carries
// the other checkouts inside the folder.
func TestManagerOldServerSkipsCheck(t *testing.T) {
	watchEvery = 20 * time.Millisecond
	for _, checks := range []bool{false, true} {
		st, err := store.Open(filepath.Join(t.TempDir(), "state.json"))
		if err != nil {
			t.Fatal(err)
		}
		on, inside := tg("web2", false), tg("web2", false)
		on.CheckUp, inside.ID, inside.Dir = 60, "web2in", on.Dir+"/blog"
		_ = st.Update(func(s *store.State) error {
			s.Apps = []store.App{{ID: "app1abcd", Name: "site", Repo: "https://github.com/o/r.git", Branch: "master", Auth: "none",
				Parallel: true, Targets: []store.AppTarget{on, inside}}}
			return nil
		})
		fs := &fakeServers{runs: map[string]*Run{}, checks: checks}
		m := NewManager(context.Background(), st, fs, nil)
		if _, err := m.Deploy("app1abcd", []string{on.ID}, shaA, "manual", "magdy"); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "the deploy to start", func() bool { return len(fs.specs()) == 1 })
		if s := fs.specs()[0]; s.CheckUp != 60 || !slices.Equal(s.CheckSkip, []string{inside.Dir}) {
			t.Errorf("spec: checkUp %d, checkSkip %q", s.CheckUp, s.CheckSkip)
		}
		waitFor(t, "the run to be watched", func() bool {
			snap := st.Snapshot()
			l := snap.App("app1abcd").Target(on.ID).Last
			return l != nil && l.State == StateRunning
		})
		fs.finish(StateSucceeded)
		var last *store.AppRunRef
		waitFor(t, "the outcome", func() bool {
			snap := st.Snapshot()
			last = snap.App("app1abcd").Target(on.ID).Last
			return last != nil && last.State == StateSucceeded
		})
		if last.Unchecked == checks || strings.Contains(last.Message, "too old") == checks {
			t.Errorf("a server that checks: %v; recorded %+v", checks, last)
		}
	}
}

// Other checkouts inside a target's folder, on the same server, of any app.
func TestNestedDirs(t *testing.T) {
	st := &store.State{Apps: []store.App{
		{ID: "app1", Targets: []store.AppTarget{
			{ID: "t1", Server: "s1", Dir: appDir},
			{ID: "t2", Server: "s1", Dir: appDir + "/staging"},
			{ID: "t3", Server: "s2", Dir: appDir + "/other-server"},
		}},
		{ID: "app2", Targets: []store.AppTarget{
			{ID: "t4", Server: "s1", Dir: appDir + "/blog"},
			{ID: "t5", Server: "s1", Dir: appDir + "-next"},
			{ID: "t6", Server: "s1", Dir: "/opt/apps"},
		}},
	}}
	if got := NestedDirs(st, &st.Apps[0].Targets[0]); !slices.Equal(got, []string{appDir + "/blog", appDir + "/staging"}) {
		t.Errorf("inside %s: %q", appDir, got)
	}
	if got := NestedDirs(st, &st.Apps[0].Targets[1]); len(got) != 0 {
		t.Errorf("inside the staging folder: %q", got)
	}
}

// The setting reaches the server, and only as a number the script can trust.
func TestCheckUpSpec(t *testing.T) {
	a := &store.App{ID: "app1abcd", Targets: []store.AppTarget{tg("s1", false), tg("s2", false)}}
	a.Targets[1].CheckUp = 90
	off, on := SpecFor(a, &a.Targets[0], "one", "", "manual", ""), SpecFor(a, &a.Targets[1], "two", "", "manual", "")
	if off.CheckUp != 0 || on.CheckUp != 90 {
		t.Errorf("checkUp %d and %d, want 0 and 90", off.CheckUp, on.CheckUp)
	}
	on.Repo, on.Auth = "https://github.com/o/r.git", "none"
	if f := specFiles(t, on); !strings.Contains(f["vars"], "MG_CHECK_UP='90'\n") {
		t.Errorf("the wait is missing from vars (files: %v): %s", slices.Sorted(maps.Keys(f)), f["vars"])
	} else if _, ok := f["check-skip"]; ok {
		t.Error("a check-skip file with no folder to leave out")
	}
	on.CheckSkip = []string{"/opt/apps/s2/a", "/opt/apps/s2/b"}
	if f := specFiles(t, on); f["check-skip"] != "/opt/apps/s2/a\n/opt/apps/s2/b\n" {
		t.Errorf("check-skip: %q", f["check-skip"])
	}
}
