package compose

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fakeCompose stands in for docker: it writes down how it was called, and fails or warns
// when the file it is given says so.
const fakeCompose = `#!/bin/sh
printf '%s|' "$@" >>"$0.calls"
echo >>"$0.calls"
env >"$0.env"
for a in "$@"; do
  if [ "${prev:-}" = -f ]; then f=$a; fi
  prev=$a
done
case " $* " in
*" config --no-env-resolution --format json "*)
  [ -e "$0.old" ] && { echo "unknown flag: --no-env-resolution"; exit 1; }
  [ -e "$0.envfiles" ] && cat "$0.envfiles" || printf '{\n  "services": {}\n}\n'
  ;;
*" config --format json "*)
  [ -e "$0.json" ] && cat "$0.json" || printf '{\n  "services": {}\n}\n'
  ;;
*" config "*)
  grep -q INVALID "$f" && { echo "yaml: line 1: bad"; exit 1; }
  grep -q UNSET "$f" && echo 'level=warning msg="The \"UNSET\" variable is not set. Defaulting to a blank string."' >&2
  grep -q HOMEDIR "$f" && echo 'level=warning msg="The \"HOME\" variable is not set. Defaulting to a blank string."' >&2
  if grep -q RACE "$f"; then echo "changed by hand" >"$(dirname "$f")/compose.yml"; fi
  ;;
*" up "*) grep -q UPFAILS "$f" && { echo "port is already allocated"; exit 1; } ;;
esac
exit 0
`

type scriptEnv struct {
	t         *testing.T
	dir, file string
	work, bin string
}

func newScript(t *testing.T, old string) *scriptEnv {
	t.Helper()
	for _, c := range []string{"sh", "sha256sum"} {
		if _, err := exec.LookPath(c); err != nil {
			t.Skip(err)
		}
	}
	base := t.TempDir()
	// Names that a shell would take apart if they ever got into the script's text.
	dir := filepath.Join(base, "my app; $(touch pwned) 'x' & <co>")
	e := &scriptEnv{t: t, dir: dir, file: filepath.Join(dir, "compose.yml"), work: filepath.Join(base, "work"), bin: filepath.Join(base, "bin")}
	for _, d := range []string{e.dir, e.work, e.bin} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	e.write(filepath.Join(e.bin, "docker"), fakeCompose, 0o755)
	e.write(filepath.Join(e.work, "run.sh"), runScript, 0o755)
	e.write(e.file, old, 0o640)
	return e
}

func (e *scriptEnv) write(p, body string, mode os.FileMode) {
	e.t.Helper()
	if err := errors.Join(os.WriteFile(p, []byte(body), mode), os.Chmod(p, mode)); err != nil {
		e.t.Fatal(err)
	}
}

func (e *scriptEnv) read(p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		return "(none)"
	}
	return string(b)
}

// run runs the script the way the job container does and returns its exit code and output.
func (e *scriptEnv) run(action, text, hash, allow string, opts ...string) (int, string) {
	e.t.Helper()
	_ = os.Remove(filepath.Join(e.bin, "docker.calls"))
	if text != "" {
		e.write(filepath.Join(e.work, "new"), text, 0o600)
	}
	c := exec.Command("sh", append([]string{filepath.Join(e.work, "run.sh"), action, "demo", e.dir, e.file, hash, allow}, opts...)...)
	c.Env = append(os.Environ(), "PATH="+e.bin+":"+os.Getenv("PATH"), "OWN_VARIABLE=1", "HOME=/root")
	var out bytes.Buffer
	c.Stdout, c.Stderr = &out, &out
	err := c.Run()
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		e.t.Fatal(err)
	}
	// Whatever happens, nothing of a job stays behind.
	left, _ := filepath.Glob(filepath.Join(e.dir, ".*gate-new"))
	if _, err := os.Stat(filepath.Join(e.work, "new")); len(left) > 0 || err == nil {
		e.t.Errorf("%s left files behind: %v %v", action, left, err)
	}
	return c.ProcessState.ExitCode(), out.String()
}

func (e *scriptEnv) calls() string { return e.read(filepath.Join(e.bin, "docker.calls")) }

func TestScriptSave(t *testing.T) {
	e := newScript(t, "old\n")
	code, out := e.run(Save, "new\n", Hash([]byte("old\n")), "0", "--env-file", e.dir+"/prod.env")
	if code != 0 {
		t.Fatalf("%d %s", code, out)
	}
	if e.read(e.file) != "new\n" || e.read(e.file+".gate-backup") != "old\n" {
		t.Fatalf("file %q, backup %q", e.read(e.file), e.read(e.file+".gate-backup"))
	}
	for _, p := range []string{e.file, e.file + ".gate-backup"} {
		if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o640 {
			t.Errorf("%s: the mode was not kept: %v %v", filepath.Base(p), fi.Mode(), err)
		}
	}
	calls := e.calls()
	if strings.Contains(calls, "|up|") {
		t.Errorf("only saving started something: %s", calls)
	}
	// Checked as the project it is, from its folder, before it is in place.
	want := "compose|--project-directory|" + e.dir + "|-p|demo|--env-file|" + e.dir + "/prod.env|-f|" + e.dir + "/.compose.yml.gate-new|config|-q|\n"
	if calls != want {
		t.Errorf("called\n%s want\n%s", calls, want)
	}
	// The container's own variables take no part in the file.
	env := e.read(filepath.Join(e.bin, "docker.env"))
	if strings.Contains(env, "OWN_VARIABLE") || strings.Contains(env, "HOME=") || !strings.Contains(env, "PWD="+e.dir) {
		t.Errorf("compose saw:\n%s", env)
	}
	if pwned, _ := filepath.Glob(filepath.Join(filepath.Dir(e.dir), "*", "pwned")); len(pwned) > 0 {
		t.Error("the folder's name ran as a command")
	}
}

func TestScriptKeepsTheOldFile(t *testing.T) {
	for _, c := range []struct {
		name, action, text, hash string
		code                     int
		want                     string // the file afterwards
	}{
		{"invalid", Apply, "INVALID", "", 10, "old"},
		{"home", Apply, "HOMEDIR", "", 11, "old"},
		{"unset", Apply, "UNSET", "", 12, "old"},
		{"changed before", Save, "new", Hash([]byte("other")), 14, "old"},
		{"changed during the check", Save, "RACE", "", 14, "changed by hand\n"},
		{"nothing to put back", Restore, "", "", 13, "old"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newScript(t, "old")
			if c.hash == "" {
				c.hash = Hash([]byte("old"))
			}
			code, out := e.run(c.action, c.text, c.hash, "0")
			if code != c.code || exits[code].reason == "" {
				t.Errorf("exit code %d, want %d: %s", code, c.code, out)
			}
			if got := e.read(e.file); got != c.want {
				t.Errorf("the file is %q, want %q", got, c.want)
			}
			if got := e.read(e.file + ".gate-backup"); got != "(none)" {
				t.Errorf("a backup was made: %q", got)
			}
			if strings.Contains(e.calls(), "|up|") {
				t.Error("it was applied")
			}
		})
	}
}

func TestScriptApplyAndRestore(t *testing.T) {
	e := newScript(t, "old")
	code, out := e.run(Apply, "UPFAILS", Hash([]byte("old")), "0")
	if code != 15 || !strings.Contains(out, "port is already allocated") {
		t.Fatalf("%d %s", code, out)
	}
	if e.read(e.file) != "UPFAILS" || e.read(e.file+".gate-backup") != "old" {
		t.Fatalf("file %q, backup %q", e.read(e.file), e.read(e.file+".gate-backup"))
	}
	// Putting the old one back keeps the edit, now as the backup.
	if code, out = e.run(Restore, "", Hash([]byte("UPFAILS")), "0"); code != 0 {
		t.Fatalf("%d %s", code, out)
	}
	if e.read(e.file) != "old" || e.read(e.file+".gate-backup") != "UPFAILS" {
		t.Fatalf("file %q, backup %q", e.read(e.file), e.read(e.file+".gate-backup"))
	}
	if !strings.Contains(e.calls(), "|-f|"+e.file+"|up|-d|\n") {
		t.Errorf("not applied: %s", e.calls())
	}
}

func TestScriptUp(t *testing.T) {
	e := newScript(t, "UNSET")
	h := Hash([]byte("UNSET"))
	if code, out := e.run(Up, "", h, "0"); code != 12 || strings.Contains(e.calls(), "|up|") {
		t.Fatalf("%d %s", code, out)
	}
	if code, out := e.run(Up, "", h, "1"); code != 0 || !strings.Contains(e.calls(), "|up|-d|\n") {
		t.Fatalf("%d %s", code, out)
	}
	if e.read(e.file) != "UNSET" || e.read(e.file+".gate-backup") != "(none)" {
		t.Fatal("up changed files")
	}
}

// What docker compose config --format json prints, shortened. API_KEY and B_KEY are only
// named in the file; the other nulls say nothing about a variable.
const configJSON = `time="2026-01-02T03:04:05Z" level=warning msg="the attribute version is obsolete"
{
  "name": "demo",
  "networks": {
    "default": {
      "name": "demo_default",
      "ipam": {}
    }
  },
  "services": {
    "db": {
      "command": null,
      "environment": {
        "B_KEY": null
      },
      "networks": {
        "default": null
      }
    },
    "web": {
      "command": null,
      "entrypoint": null,
      "environment": {
        "API_KEY": null,
        "EMPTY": "",
        "ODD": "\"X\": null",
        "PASSWORD": "hunter2"
      },
      "labels": {
        "demo.label": "null"
      },
      "networks": {
        "default": null
      }
    }
  },
  "x-demo": {
    "a": {
      "environment": {
        "NOT_A_SERVICE": null
      }
    }
  }
}
`

// Compose does not warn about these: it would start the containers without them.
func TestScriptVariablesOnlyNamed(t *testing.T) {
	for _, action := range []string{Up, Apply, Restore} {
		e := newScript(t, "old")
		e.write(filepath.Join(e.bin, "docker.json"), configJSON, 0o644)
		text := ""
		switch action {
		case Apply:
			text = "new"
		case Restore:
			e.write(e.file+".gate-backup", "older", 0o640)
		}
		h := Hash([]byte("old"))
		code, out := e.run(action, text, h, "0")
		if code != 12 || e.read(e.file) != "old" || strings.Contains(e.calls(), "|up|") {
			t.Errorf("%s: %d %s", action, code, out)
		}
		if !strings.Contains(out, "\nNo value for API_KEY\nNo value for B_KEY\n==>") {
			t.Errorf("%s: the names are not in the log: %s", action, out)
		}
		if strings.Contains(out, "hunter2") {
			t.Errorf("%s: the log shows a value: %s", action, out)
		}
		if _, err := os.Stat(filepath.Join(e.work, "config")); err == nil {
			t.Errorf("%s: the resolved file was left behind", action)
		}
		if code, out = e.run(action, text, h, "1"); code != 0 || !strings.Contains(e.calls(), "|up|-d|\n") {
			t.Errorf("%s, going on without them: %d %s", action, code, out)
		}
	}
	// Output it cannot read is no proof that nothing is missing.
	e := newScript(t, "old")
	e.write(filepath.Join(e.bin, "docker.json"), `{"services":{"web":{"environment":{"API_KEY":null}}}}`, 0o644)
	if code, out := e.run(Up, "", Hash([]byte("old")), "0"); code != 12 || !strings.Contains(out, "another layout") {
		t.Errorf("%d %s", code, out)
	}
	// With a value for each there is nothing to ask.
	e = newScript(t, "old")
	e.write(filepath.Join(e.bin, "docker.json"), strings.ReplaceAll(strings.ReplaceAll(configJSON, `"API_KEY": null`, `"API_KEY": "x"`), `"B_KEY": null`, `"B_KEY": "x"`), 0o644)
	if code, out := e.run(Up, "", Hash([]byte("old")), "0"); code != 0 {
		t.Errorf("%d %s", code, out)
	}
}

// The job has only the project's folder. Compose takes a .env it cannot find for none, so
// every ${NAME:-default} would become its default without a word.
func TestScriptEnvLinkOutOfTheFolder(t *testing.T) {
	h := Hash([]byte("old"))
	for _, action := range []string{Up, Apply} {
		e := newScript(t, "old")
		if err := os.Symlink("../shared/.env", filepath.Join(e.dir, ".env")); err != nil {
			t.Fatal(err)
		}
		text := ""
		if action == Apply {
			text = "new"
		}
		code, out := e.run(action, text, h, "1")
		if code != 13 || e.read(e.file) != "old" || e.calls() != "(none)" || !strings.Contains(out, ".env is a link") {
			t.Errorf("%s: %d %s", action, code, out)
		}
	}
	// Not used, so not in the way; and one that stays in the folder is fine.
	e := newScript(t, "old")
	_ = os.Symlink("../shared/.env", filepath.Join(e.dir, ".env"))
	if code, out := e.run(Up, "", h, "0", "--env-file", e.dir+"/prod.env"); code != 0 {
		t.Errorf("%d %s", code, out)
	}
	e = newScript(t, "old")
	e.write(filepath.Join(e.dir, "prod"), "A=1", 0o600)
	_ = os.Symlink("prod", filepath.Join(e.dir, ".env"))
	if code, out := e.run(Up, "", h, "0"); code != 0 {
		t.Errorf("%d %s", code, out)
	}
}

// Compose skips an env_file with required: false that it does not find. One in the folder is
// really missing; one elsewhere may be there on the server.
func TestScriptOptionalEnvFile(t *testing.T) {
	h := Hash([]byte("old"))
	for _, c := range []struct {
		path string // DIR is the project's folder
		code int
	}{
		{"DIR/missing.env", 0},
		{"DIR/link.env", 12},
		{"/opt/shared/x.env", 12},
	} {
		e := newScript(t, "old")
		_ = os.Symlink("../shared/x.env", filepath.Join(e.dir, "link.env"))
		p := strings.Replace(c.path, "DIR", e.dir, 1)
		js, _ := json.Marshal(p) // with & as \u0026, like compose
		e.write(filepath.Join(e.bin, "docker.envfiles"), `{
  "name": "demo",
  "services": {
    "web": {
      "env_file": [
        {
          "path": `+string(js)+`,
          "required": false
        }
      ],
      "volumes": [
        {
          "path": "/not/an/env/file"
        }
      ]
    }
  }
}
`, 0o644)
		code, out := e.run(Up, "", h, "0")
		if code != c.code || (code != 0) != strings.Contains(out, "env_file "+p) || strings.Contains(out, "/not/an") {
			t.Errorf("%s: %d %s", c.path, code, out)
		}
		if code, out = e.run(Up, "", h, "1"); code != 0 {
			t.Errorf("%s, going on without it: %d %s", c.path, code, out)
		}
	}
}

// A runner image of one's own can have a Docker Compose that cannot list the env_file entries.
// That only matters to a file with an optional one.
func TestScriptOlderCompose(t *testing.T) {
	for text, want := range map[string]int{"old": 0, "env_file: [{path: x.env, required: false}]": 12} {
		e := newScript(t, text)
		e.write(filepath.Join(e.bin, "docker.old"), "", 0o644)
		code, out := e.run(Up, "", Hash([]byte(text)), "0")
		if code != want || (want == 12) != strings.Contains(out, "2.35 or newer") {
			t.Errorf("%q: %d %s", text, code, out)
		}
	}
	// The other check still works.
	e := newScript(t, "old")
	e.write(filepath.Join(e.bin, "docker.old"), "", 0o644)
	e.write(filepath.Join(e.bin, "docker.json"), configJSON, 0o644)
	if code, out := e.run(Up, "", Hash([]byte("old")), "0"); code != 12 || !strings.Contains(out, "No value for API_KEY") {
		t.Errorf("%d %s", code, out)
	}
}

// The backup is what "Put the old file back" goes to, so a file that never worked must not
// take its place.
func TestScriptBackupIsAFileThatWorked(t *testing.T) {
	step := func(e *scriptEnv, action, text string, want int) {
		t.Helper()
		if code, out := e.run(action, text, Hash([]byte(e.read(e.file))), "0"); code != want {
			t.Fatalf("%s %q: %d %s", action, text, code, out)
		}
	}
	files := func(e *scriptEnv, file, backup, replaced string) {
		t.Helper()
		if f, b, r := e.read(e.file), e.read(e.file+".gate-backup"), e.read(e.file+".gate-replaced"); f != file || b != backup || r != replaced {
			t.Fatalf("file %q, backup %q, replaced %q; want %q, %q, %q", f, b, r, file, backup, replaced)
		}
	}
	const bad1, bad2, bad3 = "UPFAILS 1", "UPFAILS 2", "UPFAILS 3"

	e := newScript(t, "good")
	step(e, Apply, bad1, 15)
	step(e, Apply, bad2, 15)
	files(e, bad2, "good", bad1)
	step(e, Restore, "", 0)
	files(e, "good", bad2, bad1)
	// What was put back is a file that worked.
	step(e, Apply, bad3, 15)
	files(e, bad3, "good", bad1)

	// Saved without applying it counts as not tried.
	e = newScript(t, "good")
	step(e, Save, "saved", 0)
	step(e, Apply, bad1, 15)
	files(e, bad1, "good", "saved")
	step(e, Restore, "", 0)
	files(e, "good", bad1, "saved")

	// Once up succeeds, by Redeploy too, the file is the one to go back to.
	e = newScript(t, "good")
	step(e, Apply, "better", 0)
	step(e, Save, "best", 0)
	files(e, "best", "better", "(none)")
	step(e, Up, "", 0)
	step(e, Apply, bad1, 15)
	files(e, bad1, "best", "(none)")

	// So is one written on the server by hand after a failure.
	e.write(e.file, "by hand", 0o640)
	step(e, Apply, bad2, 15)
	files(e, bad2, "by hand", "(none)")

	// Putting it back can fail as well, for a reason outside the file: it is not lost then.
	e = newScript(t, "good UPFAILS")
	step(e, Apply, bad1, 15)
	step(e, Restore, "", 15)
	step(e, Apply, bad2, 15)
	files(e, bad2, "good UPFAILS", "(none)")
}

// The runner knows from the log how far a job came that was cut off.
func TestScriptLogTellsHowFar(t *testing.T) {
	e := newScript(t, "old")
	_, out := e.run(Up, "", Hash([]byte("old")), "0")
	if reason, _ := cutOff("", out); reason != ReasonUp {
		t.Errorf("during up: %q from %q", reason, out)
	}
	_, out = e.run(Apply, "INVALID", Hash([]byte("old")), "0")
	if reason, _ := cutOff("", out); reason != ReasonOther {
		t.Errorf("before up: %q from %q", reason, out)
	}
}
