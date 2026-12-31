package dbbackup

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"log"
	"regexp"
	"strconv"
	"strings"
	"time"

	"servergate/internal/docker"
	"servergate/internal/store"
)

// The scripts are fixed text. Names, IDs and settings reach them as environment
// variables, secrets as files.
var (
	//go:embed job.sh
	jobFile string
	//go:embed postgres.sh
	postgresFile string
	//go:embed mysql.sh
	mysqlFile string

	jobScript, postgresScript, mysqlScript = unix(jobFile), unix(postgresFile), unix(mysqlFile)
)

// unix undoes the line ends git gives a checkout on Windows, which no shell accepts.
func unix(s string) string { return strings.ReplaceAll(s, "\r\n", "\n") }

const (
	labelValue = "db-backup" // of docker.LabelJob
	labelName  = "mg-server-gate.job-name"
	labelKind  = "mg-server-gate.job-kind"

	jobLimit    = 6 * time.Hour
	jobMemory   = 1 << 30
	exitNoTools = 90 // the runner image has no usable restic
)

// hostOf is the host name of this server's jobs and snapshots. It stays the same, because
// restic finds the old backups to remove by it and takes a lock of its own host name whose
// process is gone for a leftover. So no two servers may share it: each would remove the
// other's lock in the middle of a backup.
func hostOf(b *store.DBBackup) string { return "mg-server-gate-" + b.ID }

func scriptOf(engine string) string {
	if engine == Postgres {
		return postgresScript
	}
	return mysqlScript
}

// spec is one job.
type spec struct {
	kind      string
	name      string // the database container's name
	engine    string
	container string // the ID the job works on: the database, or the throw-away one
	snapshot  string // restore test: what to restore
	mount     string // the backup folder, with its links followed
	set       store.DBBackup
}

// body is the job container. It holds the Docker socket, as a deploy's runner does, to
// reach into the database container.
func (s *spec) body(image, socket string) map[string]any {
	env := []string{
		"DOCKER_HOST=unix:///var/run/docker.sock",
		"MG_ACTION=" + s.kind,
		"MG_DB=" + s.name,
		"MG_CONTAINER=" + s.container,
		"MG_SNAPSHOT=" + s.snapshot,
		"MG_HOST=" + hostOf(&s.set),
		"MG_KEEP_DAILY=" + strconv.Itoa(s.set.KeepDaily),
		"MG_KEEP_WEEKLY=" + strconv.Itoa(s.set.KeepWeekly),
	}
	if !s.set.Ready {
		env = append(env, "MG_NEW=1")
	} else {
		env = append(env, "MG_NEW=0")
	}
	binds := []string{socket + ":/var/run/docker.sock"}
	host := map[string]any{
		"Init":      true,
		"Memory":    jobMemory,
		"CpuShares": 256, // gives way to the server's own work
		"LogConfig": map[string]any{"Type": "json-file", "Config": map[string]string{"max-size": "1m", "max-file": "1"}},
	}
	if s.set.Kind == KindS3 {
		env = append(env, "RESTIC_REPOSITORY="+Repo(&s.set))
		if s.set.S3.Region != "" {
			env = append(env, "AWS_DEFAULT_REGION="+s.set.S3.Region)
		}
	} else {
		env = append(env, "RESTIC_REPOSITORY=/repo")
		binds = append(binds, s.mount+":/repo")
		host["NetworkMode"] = "none"
	}
	host["Binds"] = binds
	return map[string]any{
		"Image":      image,
		"Hostname":   hostOf(&s.set),
		"Entrypoint": []string{"/bin/sh"},
		"Cmd":        []string{"/mg-job/job.sh"},
		"WorkingDir": "/",
		"Labels":     map[string]string{docker.LabelJob: labelValue, labelName: s.name, labelKind: s.kind},
		"Env":        env,
		"HostConfig": host,
	}
}

// files is the tar the job finds at /mg-job.
func (s *spec) files() ([]byte, error) {
	files := [][2]string{{"job.sh", jobScript}, {"db.sh", scriptOf(s.engine)}, {"password", s.set.Password + "\n"}}
	if s.set.Kind == KindS3 {
		files = append(files, [2]string{"s3-key", s.set.S3.KeyID}, [2]string{"s3-secret", s.set.S3.Secret})
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	now := time.Now()
	if err := tw.WriteHeader(&tar.Header{Name: "mg-job/", Typeflag: tar.TypeDir, Mode: 0o700, ModTime: now}); err != nil {
		return nil, err
	}
	for _, f := range files {
		if err := tw.WriteHeader(&tar.Header{Name: "mg-job/" + f[0], Typeflag: tar.TypeReg, Mode: 0o600, Size: int64(len(f[1])), ModTime: now}); err != nil {
			return nil, err
		}
		if _, err := io.WriteString(tw, f[1]); err != nil {
			return nil, err
		}
	}
	return buf.Bytes(), tw.Close()
}

// throwawayBody is the database a restore test restores into: the same image, with no
// network, no ports, nothing of the original's settings or data, and unnamed volumes that
// go with it.
func throwawayBody(g *Good, image, name string) map[string]any {
	body := map[string]any{
		"Image":       image,
		"Labels":      map[string]string{docker.LabelJob: labelValue, labelName: name, labelKind: "throw-away"},
		"Healthcheck": map[string]any{"Test": []string{"NONE"}},
		"HostConfig": map[string]any{
			"NetworkMode": "none",
			"Memory":      jobMemory,
			"CpuShares":   256,
			"ShmSize":     256 << 20,
			"SecurityOpt": []string{"no-new-privileges:true"},
			// The image's own set-up scripts would create what the backup is about to.
			"Tmpfs":     map[string]string{"/docker-entrypoint-initdb.d": "size=1m"},
			"LogConfig": map[string]any{"Type": "json-file", "Config": map[string]string{"max-size": "1m", "max-file": "1"}},
		},
	}
	if g.Engine == Postgres {
		user := g.Superuser
		if user == "" {
			user = "postgres"
		}
		body["Env"] = []string{"POSTGRES_USER=" + user, "POSTGRES_DB=postgres", "POSTGRES_HOST_AUTH_METHOD=trust"}
		cmd := []string{"postgres", "-c", "fsync=off", "-c", "full_page_writes=off", "-c", "synchronous_commit=off"}
		if strings.Contains(g.Image, "timescale") {
			// What timescaledb_pre_restore() sets for one database.
			cmd = append(cmd, "-c", "timescaledb.restoring=on")
		}
		body["Cmd"] = cmd
	} else {
		body["Env"] = []string{"MYSQL_ALLOW_EMPTY_PASSWORD=yes", "MARIADB_ALLOW_EMPTY_ROOT_PASSWORD=yes"}
		// Events of the restored database must not run here.
		body["Cmd"] = []string{"--event-scheduler=OFF", "--skip-log-bin", "--max-allowed-packet=1G"}
	}
	return body
}

// result is what a job reported.
type result struct {
	exit      int
	log       string
	message   string
	warning   string
	snapshot  string
	repo      string // repoOpen, repoOther, or "" when it is not known
	superuser string
	size      int64
	added     int64
	counts    map[string]int
}

// What a job says about its repository.
const (
	repoOpen  = "open"           // the password opens it
	repoOther = "other password" // it is there, and the password does not open it
)

var (
	snapshotRe = regexp.MustCompile(`^([0-9a-f]{64}) (\d{1,18}) (\d{1,18})$`)
	tablesRe   = regexp.MustCompile(`^(\d{1,9})\t(.*)$`)
)

// parseLog reads the lines job.sh wrote for the gate and keeps the log's end.
func parseLog(r io.Reader, secrets []string) *result {
	res := &result{counts: map[string]int{}}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 16<<10), maxJobOutput)
	var tail strings.Builder
	last := ""
	for sc.Scan() {
		line := strings.TrimRight(strings.ToValidUTF8(sc.Text(), "?"), " \r")
		if line == "" {
			continue
		}
		for _, s := range secrets {
			if s != "" {
				line = strings.ReplaceAll(line, s, "***")
			}
		}
		last = line
		if rest, ok := strings.CutPrefix(line, "==> "); ok {
			key, v, _ := strings.Cut(rest, ": ")
			switch key {
			case "Failed":
				res.message = v
			case "Warning":
				res.warning = v
			case "Repository":
				res.repo = v
			case "Superuser":
				res.superuser = v
			case "Snapshot":
				if f := snapshotRe.FindStringSubmatch(v); f != nil {
					res.snapshot = f[1]
					res.size, _ = strconv.ParseInt(f[2], 10, 64)
					res.added, _ = strconv.ParseInt(f[3], 10, 64)
				}
			case "Tables":
				if f := tablesRe.FindStringSubmatch(v); f != nil && len(res.counts) < maxCounted {
					res.counts[f[2]], _ = strconv.Atoi(f[1])
				}
			}
		}
		tail.WriteString(line + "\n")
		if tail.Len() > 4*maxLog {
			keep := cut(tail.String())
			tail.Reset()
			tail.WriteString(keep)
		}
	}
	if res.message == "" {
		res.message = last
	}
	res.log, res.message, res.warning = cut(tail.String()), short(res.message), short(res.warning)
	return res
}

// cut keeps the last whole lines of a log.
func cut(s string) string {
	if len(s) <= maxLog {
		return s
	}
	s = s[len(s)-maxLog:]
	if _, rest, ok := strings.Cut(s, "\n"); ok && rest != "" {
		return rest
	}
	return strings.ToValidUTF8(s, "")
}

func short(s string) string {
	if len(s) <= maxMessage {
		return s
	}
	return strings.ToValidUTF8(s[:maxMessage], "") + "…"
}

// compareTables checks a restore test's tables against those counted when the backup was
// made.
func compareTables(want, got map[string]int) (int, error) {
	total, before := 0, 0
	for _, n := range got {
		total += n
	}
	for name, n := range want {
		before += n
		if have, ok := got[name]; !ok {
			return total, fmt.Errorf("database %q is missing after the restore", name)
		} else if have < n {
			return total, fmt.Errorf("database %q has %d tables after the restore, and had %d when it was backed up", name, have, n)
		}
	}
	if total == 0 {
		if len(want) > 0 && before == 0 {
			return 0, errors.New("the backup was restored, but it holds no tables, so it proves nothing: was the database still empty?")
		}
		return 0, errors.New("no tables were found after the restore")
	}
	return total, nil
}

var (
	// pollEvery is how often a running job is looked at.
	pollEvery = 2 * time.Second
	// namePrefix starts the names of the containers this package makes.
	namePrefix = "mg-db-"
)

// runJob starts the job's container, waits for its end, reads its log and removes it. An
// error means the job itself could not run; a failed one reports through result.exit.
func (m *Manager) runJob(ctx context.Context, s *spec) (*result, error) {
	if _, err := m.dc.ImageInspect(ctx, m.image); docker.IsNotFound(err) {
		if err := m.pullRunner(ctx); err != nil {
			return nil, err
		}
	}
	res, err := m.runOnce(ctx, s)
	if err == nil && res.exit == exitNoTools {
		// A runner image from before backups existed.
		if err := m.pullRunner(ctx); err != nil {
			return nil, err
		}
		res, err = m.runOnce(ctx, s)
	}
	if err == nil && res.exit == exitNoTools {
		res.message = "the runner image " + m.image + " has no restic 0.17 or newer: use one that has, or leave GATE_RUNNER_IMAGE empty"
	}
	return res, err
}

func (m *Manager) pullRunner(ctx context.Context) error {
	log.Printf("db-backup: pulling the runner image %s", m.image)
	pctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	if err := m.dc.PullImage(pctx, m.image); err != nil {
		return fmt.Errorf("could not download the runner image %s: %w", m.image, err)
	}
	return nil
}

func (m *Manager) runOnce(ctx context.Context, s *spec) (*result, error) {
	sock, err := m.socket(ctx)
	if err != nil {
		return nil, err
	}
	files, err := s.files()
	if err != nil {
		return nil, err
	}
	if s.set.Kind == KindFolder {
		// Now, not only when it was saved: a link can be put there at any time.
		if s.mount, err = m.realFolder(s.set.Dir); err != nil {
			return nil, err
		}
	}
	id, err := m.dc.Create(ctx, namePrefix+"job-"+newID(), s.body(m.image, sock))
	if err != nil {
		return nil, fmt.Errorf("creating the backup job: %w", err)
	}
	defer m.remove(ctx, id)
	if err := m.dc.PutArchive(ctx, id, "/", bytes.NewReader(files)); err != nil {
		return nil, fmt.Errorf("giving the backup job its files: %w", err)
	}
	if err := m.dc.Action(ctx, id, "start"); err != nil {
		return nil, fmt.Errorf("starting the backup job: %w", err)
	}
	m.setJobContainer(id)
	defer m.setJobContainer("")
	code, err := m.wait(ctx, id)
	if err != nil {
		return nil, err
	}
	rc, err := m.dc.Logs(ctx, id, 5000, false, false)
	if err != nil {
		return nil, fmt.Errorf("reading the backup job's log: %w", err)
	}
	defer rc.Close()
	res := parseLog(rc, []string{s.set.Password, s.set.S3.Secret})
	res.exit = code
	if m.learn(&s.set, res.repo) {
		res.message = "a new repository was asked for, but the earlier one is still at the destination. The gate uses it and its earlier password again, not the new password. To start anew, delete the earlier one or choose another destination"
	}
	return res, nil
}

func (m *Manager) wait(ctx context.Context, id string) (int, error) {
	misses := 0
	for {
		c, err := m.dc.Inspect(ctx, id)
		switch {
		case ctx.Err() != nil:
			return 0, ctx.Err()
		case docker.IsNotFound(err):
			return 0, errors.New("the backup job's container was removed while it ran")
		case err != nil:
			// Docker itself may be restarting.
			if misses++; misses > 30 {
				return 0, err
			}
		case !c.State.Running && c.State.Status != "created":
			return c.State.ExitCode, nil
		default:
			misses = 0
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(pollEvery):
		}
	}
}

// remove deletes one of the feature's own containers, whatever became of ctx.
func (m *Manager) remove(ctx context.Context, id string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	if err := m.dc.RemoveWithVolumes(ctx, id); err != nil && !docker.IsNotFound(err) {
		m.setStuck(id, err, true)
	}
}
