package dbbackup

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Stand-ins for the two tools job.sh calls. This restic knows one lock, the file "locked":
// everything but unlock and --no-lock fails while it is there, as with the real one.
const (
	resticStub = `#!/bin/sh
cd "$FAKE"
case "$*" in
"backup --help") echo --stdin-from-command; exit ;;
unlock*) rm -f locked; exit ;;
*--no-lock*) ;;
*) if [ -f locked ]; then echo "repository is already locked exclusively" >&2; exit 11; fi ;;
esac
case "$1" in
cat) exit "$FAKE_OPEN" ;;
backup) echo '{"message_type":"summary","total_bytes_processed":2048,"data_added_packed":1024,"snapshot_id":"abababababababababababababababababababababababababababababababab"}' ;;
esac
`
	dockerStub = `#!/bin/sh
case "$1" in
inspect) echo false ;;
logs) printf '==> Tables: 5\tshop\n==> Warning: made up\n' ;;
exec) case "$FAKE_UP $*" in
  1*" db ready"|1*" db restore") cat >/dev/null ;;
  1*" db tables") echo "==> Warning: made up" >&2; exit 1 ;;
  *" db user") echo demo ;;
  *" db tables") printf 'tables\t3\tshop\n' ;;
  *) exit 1 ;;
  esac ;;
esac
`
)

func runScript(t *testing.T, kind, open string, locked bool) (*result, error) {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil || runtime.GOOS == "windows" {
		t.Skip("no bash here")
	}
	dir := t.TempDir()
	files := map[string]string{"restic": resticStub, "docker": dockerStub, "db.sh": postgresScript,
		"job.sh": strings.NewReplacer("/mg-job/", dir+"/", "/tmp/", dir+"/").Replace(jobScript)}
	if locked {
		files["locked"] = ""
	}
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command(bash, filepath.Join(dir, "job.sh"))
	cmd.Env = []string{"PATH=" + dir + ":" + os.Getenv("PATH"), "FAKE=" + dir, "FAKE_OPEN=" + open, "FAKE_UP=" + os.Getenv("FAKE_UP"), "MG_ACTION=" + kind, "MG_DB=shop-db",
		"MG_CONTAINER=c1", "MG_SNAPSHOT=s1", "MG_HOST=h1", "MG_KEEP_DAILY=7", "MG_KEEP_WEEKLY=4", "MG_NEW=0"}
	out, err := cmd.CombinedOutput()
	return parseLog(strings.NewReader(string(out)), nil), err
}

// TestScriptGetsPastALeftoverLock: a job that was killed while it cleaned up leaves an
// exclusive lock. The next one must reach the line that removes it.
func TestScriptGetsPastALeftoverLock(t *testing.T) {
	res, err := runScript(t, KindBackup, "0", true)
	if err != nil || res.snapshot == "" || res.repo != repoOpen || res.superuser != "demo" || res.counts["shop"] != 3 {
		t.Errorf("%v: %+v", err, res)
	}
}

func TestScriptSaysWhyTheDestinationDoesNotOpen(t *testing.T) {
	for open, want := range map[string]string{"124": "within two minutes", "143": "within two minutes", "12": "does not open", "10": "is gone", "1": "could not be opened"} {
		if res, err := runScript(t, KindBackup, open, false); err == nil || !strings.Contains(res.message, want) || res.snapshot != "" {
			t.Errorf("%s: %v: %+v", open, err, res)
		}
	}
}

// TestScriptQuotesTheDatabase: what a database prints is no report to the gate.
func TestScriptQuotesTheDatabase(t *testing.T) {
	res, err := runScript(t, KindTest, "0", false)
	if err == nil || !strings.Contains(res.message, "stopped while it was starting") || len(res.counts) != 0 || res.warning != "" {
		t.Errorf("%v: %+v", err, res)
	}
	if !strings.Contains(res.log, " ==> Tables: 5") {
		t.Errorf("the database's own words are missing from the log:\n%s", res.log)
	}
	t.Setenv("FAKE_UP", "1") // it starts and restores, and then its tables cannot be read
	res, err = runScript(t, KindTest, "0", false)
	if err == nil || !strings.Contains(res.message, "tables could not be read") || res.warning != "" {
		t.Errorf("%v: %+v", err, res)
	}
}
