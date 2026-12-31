package compose

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"servergate/internal/docker"
)

func ctr(created int64, dir, files, env string) docker.Container {
	return docker.Container{ID: "c", Created: created, Labels: map[string]string{labelDir: dir, labelFiles: files, labelEnv: env}}
}

func TestFind(t *testing.T) {
	a := ctr(1, "/opt/demo", "/opt/demo/compose.yml", "")
	b := ctr(2, "/opt/demo", "/opt/demo/compose.yml", "")
	s, err := Find([]docker.Container{a, b})
	if err != nil || s.Dir != "/opt/demo" || len(s.Files) != 1 || s.Mixed {
		t.Fatalf("%+v %v", s, err)
	}
	// Two folders with the same project name: the newest wins, and it is said.
	s, err = Find([]docker.Container{ctr(9, "/srv/demo", "/srv/demo/compose.yml", "/srv/demo/prod.env"), a})
	if err != nil || s.Dir != "/srv/demo" || !s.Mixed || len(s.Env) != 1 {
		t.Fatalf("%+v %v", s, err)
	}
	// One left by `docker compose run` does not count.
	run := ctr(9, "/tmp/x", "/tmp/x/compose.yml", "")
	run.Labels[labelOneOff] = "True"
	if s, err = Find([]docker.Container{a, run}); err != nil || s.Mixed || s.Dir != "/opt/demo" {
		t.Fatalf("%+v %v", s, err)
	}
	if _, err = Find(nil); !errors.Is(err, ErrNoProject) {
		t.Fatal(err)
	}
}

func TestLabelsAreChecked(t *testing.T) {
	for _, c := range []struct{ dir, files string }{
		{"", "/opt/demo/compose.yml"},
		{"/opt/demo", ""},
		{"/opt/demo", "-"},           // from standard input
		{"/opt/demo", "compose.yml"}, // relative
		{"opt/demo", "/opt/demo/compose.yml"},
		{"/opt/demo/../../etc", "/opt/demo/compose.yml"},
		{"/opt/demo", "/opt/demo/../../etc/compose.yml"},
		{"/opt/demo", "/opt/demo/compose.yml,"},
		{"/opt/demo", "/etc/shadow"},
		{"/opt/demo", "/opt/demo/.env"},
		{"/opt/demo\n", "/opt/demo/compose.yml"},
		{"/opt/demo", strings.Repeat("/opt/demo/a.yml,", maxFiles) + "/opt/demo/b.yml"},
	} {
		if s, err := parseLabels(ctr(1, c.dir, c.files, "").Labels); err == nil {
			t.Errorf("%q %q: accepted as %+v", c.dir, c.files, s)
		}
	}
	for _, n := range []string{"", "-x", "Demo", "a/b", "a b", "../x", strings.Repeat("a", 129)} {
		if ValidProject(n) {
			t.Errorf("project %q accepted", n)
		}
	}
	if !ValidProject("my_app-2") {
		t.Error("my_app-2 refused")
	}
}

// host makes a folder that stands for the host's /. A name ending in / is a folder, a
// value starting with "->" a symlink.
func host(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, body := range files {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		var err error
		if to, ok := strings.CutPrefix(body, "->"); ok {
			err = os.Symlink(to, p)
		} else if strings.HasSuffix(name, "/") {
			err = os.MkdirAll(p, 0o755)
		} else {
			err = os.WriteFile(p, []byte(body), 0o644)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func src(dir string, files ...string) Source { return Source{Dir: dir, Files: files} }

func TestRead(t *testing.T) {
	root := host(t, map[string]string{
		"opt/demo/compose.yml": "services: {}\n",
		"opt/demo/.env":        "SECRET=hunter2\n",
	})
	s := src("/opt/demo", "/opt/demo/compose.yml")
	in, err := Read(root, s)
	if err != nil {
		t.Fatal(err)
	}
	f := in.Files[0]
	if f.Text != "services: {}\n" || f.Hash != Hash([]byte(f.Text)) || f.Error != "" || !in.EnvFile || in.Git != "" {
		t.Fatalf("%+v", in)
	}
	if why := Locked(s, in); why != "" {
		t.Fatal(why)
	}
	// The helper answers the same, and .env's content is in neither.
	var out bytes.Buffer
	var a helperAnswer
	if code := helperRead(&out, root, s); code != 0 || json.Unmarshal(out.Bytes(), &a) != nil || a.Info.Files[0] != f {
		t.Fatalf("helper: %d %s", code, &out)
	}
	if strings.Contains(out.String(), "hunter2") {
		t.Fatal(".env was read")
	}
	if _, err := Read(filepath.Join(root, "missing"), s); !errors.Is(err, errNoRoot) {
		t.Fatalf("no host root: %v", err)
	}
}

func TestSymlinksStayInTheHost(t *testing.T) {
	secret := filepath.Join(t.TempDir(), "outside.yml")
	if err := os.WriteFile(secret, []byte("outside"), 0o644); err != nil {
		t.Fatal(err)
	}
	up := strings.Repeat("../", 30)
	root := host(t, map[string]string{
		"data/demo/compose.yml":  "inside",
		"opt/abs":                "->/data/demo", // absolute: means the host's /data
		"opt/rel":                "->../data/demo",
		"opt/up":                 "->" + up + "data/demo", // more .. than there are folders
		"opt/esc/compose.yml":    "->" + secret,           // the gate's own container has it, the host has not
		"opt/esc2/compose.yml":   "->" + up + strings.TrimPrefix(secret, "/"),
		"opt/shadow/compose.yml": "->/etc/shadow",
		"etc/shadow":             "root:x",
		"opt/loop":               "->loop",
	})
	for _, d := range []string{"/opt/abs", "/opt/rel", "/opt/up"} {
		s := src(d, d+"/compose.yml")
		in, err := Read(root, s)
		if err != nil || in.Files[0].Text != "inside" {
			t.Errorf("%s: %+v %v", d, in, err)
			continue
		}
		if why := Locked(s, in); why != "" {
			t.Errorf("%s: a linked folder is fine, got %q", d, why)
		}
	}
	for _, d := range []string{"/opt/esc", "/opt/esc2", "/opt/shadow"} {
		in, err := Read(root, src(d, d+"/compose.yml"))
		if err != nil {
			t.Errorf("%s: %v", d, err)
		} else if f := in.Files[0]; f.Text != "" || f.Error == "" || !f.Link {
			t.Errorf("%s: %+v", d, f)
		}
	}
	if _, err := Read(root, src("/opt/loop", "/opt/loop/compose.yml")); err == nil {
		t.Error("a link to itself was followed")
	}
}

func TestLocked(t *testing.T) {
	root := host(t, map[string]string{
		"opt/ok/compose.yml":                   "a",
		"opt/two/compose.yml":                  "a",
		"opt/two/prod.yml":                     "b",
		"opt/repo/.git/":                       "",
		"opt/repo/app/compose.yml":             "a",
		"opt/worktree/.git":                    "gitdir: /elsewhere",
		"opt/worktree/compose.yml":             "a",
		"opt/tothegit":                         "->/opt/repo/app",
		"opt/link/compose.yml":                 "->real.yml",
		"opt/link/real.yml":                    "a",
		"opt/out/conf":                         "->/srv/conf",
		"srv/conf/compose.yml":                 "a",
		"opt/over/docker-compose.yml":          "a",
		"opt/over/docker-compose.override.yml": "b",
		"opt/big/compose.yml":                  strings.Repeat("#", MaxFile+1),
		"opt/bin/compose.yml":                  "a\x00b",
		"usr/share/app/compose.yml":            "a",
		"opt/dir/compose.yml/":                 "",
		"opt/shared/.env":                      "SECRET=hunter2",
		"opt/away/compose.yml":                 "a",
		"opt/away/.env":                        "->../shared/.env",
		"opt/away/prod.env":                    "->/opt/shared/.env",
		"opt/away/own.env":                     "A=1",
		"opt/broken/compose.yml":               "a",
		"opt/broken/.env":                      "->/nowhere/.env",
		"opt/near/compose.yml":                 "a",
		"opt/near/.env":                        "->env/prod",
		"opt/near/env/prod":                    "A=1",
	})
	withEnv := func(s Source, env string) Source { s.Env = []string{env}; return s }
	away := src("/opt/away", "/opt/away/compose.yml")
	env := src("/opt/ok", "/opt/ok/compose.yml")
	env.Env = []string{"/etc/app.env"}
	inside := src("/opt/ok", "/opt/ok/compose.yml")
	inside.Env = []string{"/opt/ok/prod.env"}
	mixed := src("/opt/ok", "/opt/ok/compose.yml")
	mixed.Mixed = true
	for _, c := range []struct {
		s    Source
		want string
	}{
		{src("/opt/ok", "/opt/ok/compose.yml"), ""},
		{inside, ""},
		{mixed, "--force-recreate"},
		{env, "variables file"},
		{away, "/opt/away/.env is a link that leads out"},
		{withEnv(away, "/opt/away/prod.env"), "/opt/away/prod.env is a link that leads out"},
		{withEnv(away, "/opt/away/own.env"), ""}, // then .env is not used
		{src("/opt/broken", "/opt/broken/compose.yml"), "leads out"},
		{src("/opt/near", "/opt/near/compose.yml"), ""},
		{src("/opt/two", "/opt/two/compose.yml", "/opt/two/prod.yml"), "more than one"},
		{src("/opt/repo/app", "/opt/repo/app/compose.yml"), "git checkout (/opt/repo)"},
		{src("/opt/worktree", "/opt/worktree/compose.yml"), "git checkout"},
		{src("/opt/tothegit", "/opt/tothegit/compose.yml"), "git checkout (/opt/repo)"},
		{src("/opt/link", "/opt/link/compose.yml"), "symbolic link"},
		{src("/opt/out", "/opt/out/conf/compose.yml"), "outside the project's folder"},
		{src("/opt/ok", "/opt/two/compose.yml"), "outside the project's folder"},
		{src("/opt/over", "/opt/over/docker-compose.yml"), "docker-compose.override.yml is next to"},
		{src("/opt/big", "/opt/big/compose.yml"), "cannot read"},
		{src("/opt/bin", "/opt/bin/compose.yml"), "cannot read"},
		{src("/opt/dir", "/opt/dir/compose.yml"), "cannot read"},
		{src("/opt/gone", "/opt/gone/compose.yml"), "cannot read"},
		{src("/usr/share/app", "/usr/share/app/compose.yml"), "does not change files in"},
	} {
		in, err := Read(root, c.s)
		if err != nil {
			t.Errorf("%v: %v", c.s.Files, err)
			continue
		}
		if got := Locked(c.s, in); (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
			t.Errorf("%v: %q, want %q", c.s.Files, got, c.want)
		}
	}
}

// What the helper finds out must reach the gate too: closed folders are read by it.
func TestHelperTellsTheSame(t *testing.T) {
	root := host(t, map[string]string{
		"opt/demo/compose.yml":               "new",
		"opt/demo/compose.yml.gate-backup":   "old",
		"opt/demo/.compose.yml.gate-pending": Hash([]byte("new")) + "\n",
		"opt/demo/.env":                      "->/srv/demo.env",
		"srv/demo.env":                       "SECRET=hunter2",
	})
	s := src("/opt/demo", "/opt/demo/compose.yml")
	var out bytes.Buffer
	var a helperAnswer
	if code := helperRead(&out, root, s); code != 0 || json.Unmarshal(out.Bytes(), &a) != nil {
		t.Fatalf("%d %s", code, &out)
	}
	if !a.Info.Undo || !strings.Contains(Locked(s, a.Info), "leads out") || strings.Contains(out.String(), "hunter2") {
		t.Errorf("%s", &out)
	}
}

// The way back is offered for a file saved from here that did not start, and only then.
func TestUndo(t *testing.T) {
	const backup, pending = "opt/demo/compose.yml.gate-backup", "opt/demo/.compose.yml.gate-pending"
	h := Hash([]byte("new")) + "\n"
	for _, c := range []struct {
		name  string
		files map[string]string
		want  bool
	}{
		{"saved, not started", map[string]string{backup: "old", pending: h}, true},
		{"it worked, or never saved here", map[string]string{backup: "old"}, false},
		{"changed by hand since", map[string]string{backup: "old", pending: Hash([]byte("other")) + "\n"}, false},
		{"no old file", map[string]string{pending: h}, false},
		{"links", map[string]string{backup: "->compose.yml", pending: h}, false},
	} {
		c.files["opt/demo/compose.yml"] = "new"
		in, err := Read(host(t, c.files), src("/opt/demo", "/opt/demo/compose.yml"))
		if err != nil || in.Undo != c.want {
			t.Errorf("%s: %+v %v", c.name, in, err)
		}
	}
}

// A folder the gate may not look into must not pass for one without a git checkout.
func TestDeniedIsAnError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may read everything")
	}
	// The file alone can be closed too, in a folder open to all.
	for _, name := range []string{"home/demo", "home/demo/app/compose.yml"} {
		root := host(t, map[string]string{"home/demo/app/compose.yml": "a"})
		closed := filepath.Join(root, name)
		if err := os.Chmod(closed, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(closed, 0o755) })
		if in, err := Read(root, src("/home/demo/app", "/home/demo/app/compose.yml")); !errors.Is(err, fs.ErrPermission) {
			t.Errorf("%s: %+v %v", name, in, err)
		}
	}
}
