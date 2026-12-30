// Package dbbackup backs up this server's database containers with restic, and proves the
// backups by restoring them into a throw-away database. The work runs in short-lived
// containers made from the deploy runner's image: the gate only starts them, one at a
// time, and reads the result. The dumps never pass through the gate.
package dbbackup

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"servergate/internal/deploy"
	"servergate/internal/docker"
	"servergate/internal/store"
)

var (
	// ErrBusy means a backup or restore test is running: they go one at a time.
	ErrBusy = errors.New("another backup or restore test is running on this server: wait for it to finish")
	// ErrUnknown means the name belongs to no database container here.
	ErrUnknown = errors.New("there is no PostgreSQL, MySQL or MariaDB container with this name on this server")
	// ErrStarting means Docker has not answered yet since the gate started.
	ErrStarting = errors.New("backups are not ready yet: the gate has just started, or Docker does not answer. Try again in a minute")
)

// Job is the backup or restore test that is running.
type Job struct {
	Name      string    `json:"name"`
	Kind      string    `json:"kind"`
	Started   time.Time `json:"started"`
	HasLog    bool      `json:"hasLog"`
	container string
}

type Manager struct {
	dc       *docker.Client
	st       *store.Store
	path     string // dbbackups.json
	image    string
	hostRoot string
	socket   func(context.Context) (string, error)
	// notify tells the admins about a problem (firing) or its end.
	notify func(key, message string, firing bool)
	now    func() time.Time

	mu      sync.Mutex
	recs    map[string]*Record
	cur     *Job
	clean   bool              // what an earlier process left was looked for
	stuck   []string          // own containers Docker could not remove yet
	engines map[string]string // container ID -> engine, for images the name says nothing about
}

type Deps struct {
	Docker   *docker.Client
	Store    *store.Store
	DataDir  string
	Image    string // the deploy runner's; empty for the default
	HostRoot string // where the host's / is mounted, "" when it is not
	Socket   func(context.Context) (string, error)
	Notify   func(key, message string, firing bool)
}

func New(d Deps) *Manager {
	if d.Image == "" {
		d.Image = deploy.DefaultRunnerImage
	}
	path := filepath.Join(d.DataDir, "dbbackups.json")
	m := &Manager{dc: d.Docker, st: d.Store, path: path, image: d.Image, hostRoot: d.HostRoot, socket: d.Socket,
		notify: d.Notify, now: time.Now, recs: loadRecords(path), engines: map[string]string{}}
	m.closeInterrupted()
	if b := m.st.Snapshot().DBBackup; b != nil && b.ID == "" {
		_ = m.st.Update(func(s *store.State) error { s.DBBackup.ID = newID(); return nil })
	}
	return m
}

func newID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// closeInterrupted ends the run an earlier process did not live to see the end of. A
// scheduled one is due again.
func (m *Manager) closeInterrupted() {
	changed := false
	for _, r := range m.recs {
		for i := range r.Runs {
			if run := &r.Runs[i]; run.State == StateRunning {
				run.State, run.Finished = StateFailed, m.now()
				run.Message, run.Interrupted = "Interrupted: the gate was restarted while this ran", true
				if run.Trigger == "schedule" && run.Kind == KindBackup {
					r.Tried = time.Time{}
				}
				changed = true
			}
		}
	}
	if changed {
		m.saveRecords()
	}
}

// Run starts scheduled backups and reports late ones, once a minute.
func (m *Manager) Run(ctx context.Context) {
	wait := 5 * time.Second
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = time.Minute
		m.tick(ctx)
	}
}

func (m *Manager) tick(ctx context.Context) {
	if m.cleanUp(ctx) {
		m.runDue(ctx)
	}
	if ctx.Err() == nil {
		m.reportLate() // also when nothing can run: then above all
	}
}

// runDue makes the scheduled backups whose time has come, one after the other.
func (m *Manager) runDue(ctx context.Context) {
	for ctx.Err() == nil {
		b := m.st.Snapshot().DBBackup
		m.mu.Lock()
		tried := map[string]time.Time{}
		for name, r := range m.recs {
			tried[name] = r.Tried
		}
		m.mu.Unlock()
		names := due(b, tried, m.now(), m.zone())
		if len(names) == 0 {
			break
		}
		if !m.dockerAnswers(ctx) {
			break // it may be restarting: the backup stays due
		}
		name := names[0]
		if err := m.begin(name, KindBackup); err != nil {
			break // a manual one is running: the next minute tries again
		}
		m.mu.Lock()
		m.record(name).Tried = m.now()
		m.mu.Unlock()
		ok := m.run(ctx, name, KindBackup, "schedule", "")
		if ok && b.TestWeekly && m.testDue(name) && m.begin(name, KindTest) == nil {
			m.run(ctx, name, KindTest, "schedule", "")
		}
	}
}

func (m *Manager) dockerAnswers(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	_, err := m.dc.Version(ctx)
	return err == nil
}

// cleanUp removes the containers an earlier process left behind and those that could not
// be removed before. It is false until Docker has listed them once; until then no job may
// start, because the list would hold its container too. One that cannot be removed does
// not stop the backups: it is tried again every minute.
func (m *Manager) cleanUp(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	m.mu.Lock()
	clean, ids := m.clean, m.stuck
	m.stuck = nil
	m.mu.Unlock()
	retry := len(ids) > 0
	if !clean {
		list, err := m.dc.ContainersWithLabel(ctx, docker.LabelJob, labelValue)
		if err != nil {
			return false
		}
		for _, c := range list {
			ids = append(ids, c.ID)
		}
	}
	for _, id := range ids {
		if err := m.dc.RemoveWithVolumes(ctx, id); err != nil && !docker.IsNotFound(err) {
			m.setStuck(id, err, !retry)
		}
	}
	m.mu.Lock()
	m.clean = true
	m.mu.Unlock()
	return true
}

// setStuck keeps a container that could not be removed for the next minute's try. Past
// maxStuck they wait for the gate's next start, which lists them all.
func (m *Manager) setStuck(id string, err error, say bool) {
	if say { // once, not every minute
		log.Printf("db-backup: a job's container could not be removed, trying again every minute: %v", err)
	}
	m.mu.Lock()
	if len(m.stuck) < maxStuck {
		m.stuck = append(m.stuck, id)
	}
	m.mu.Unlock()
}

const maxStuck = 50

func (m *Manager) zone() *time.Location { return HostZone(m.hostRoot) }

// testEvery is how often the weekly restore test runs: a little under a week, so that it
// keeps following the same day's backup.
const testEvery = 7*24*time.Hour - 2*time.Hour

func (m *Manager) testDue(name string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.record(name)
	var last time.Time
	if r.Tested != nil {
		last = r.Tested.Started
	}
	for _, run := range r.Runs {
		// One that a restart cut short does not count: the next backup is tested instead.
		if run.Kind == KindTest && !run.Interrupted && run.Started.After(last) {
			last = run.Started
		}
	}
	return m.now().Sub(last) >= testEvery
}

// record returns the database's record, made when missing. The caller holds the lock.
func (m *Manager) record(name string) *Record {
	r := m.recs[name]
	if r == nil {
		r = &Record{Runs: []Run{}}
		m.recs[name] = r
	}
	return r
}

// begin takes the server's one job slot.
func (m *Manager) begin(name, kind string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case m.cur != nil:
		return ErrBusy
	case !m.clean:
		return ErrStarting
	}
	m.cur = &Job{Name: name, Kind: kind, Started: m.now()}
	return nil
}

func (m *Manager) setJobContainer(id string) {
	m.mu.Lock()
	if m.cur != nil {
		m.cur.container, m.cur.HasLog = id, id != ""
	}
	m.mu.Unlock()
}

// Current returns the running job, if any, and its container.
func (m *Manager) Current() (*Job, string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cur == nil {
		return nil, ""
	}
	c := *m.cur
	return &c, c.container
}

// Start runs a backup or a restore test by hand, in the background.
func (m *Manager) Start(ctx context.Context, name, kind, user string) error {
	b := m.st.Snapshot().DBBackup
	if b == nil || b.Kind == "" {
		return errors.New("choose where the backups go first, under Settings")
	}
	if kind == KindTest {
		m.mu.Lock()
		r := m.recs[name]
		has := r != nil && r.Good != nil && r.Good.Repo == Repo(b)
		m.mu.Unlock()
		if !has {
			return errNoBackup
		}
	}
	if err := m.begin(name, kind); err != nil {
		return err
	}
	log.Printf("db-backup: %s started a %s of %s", user, kind, name)
	go m.run(ctx, name, kind, "manual", user)
	return nil
}

var errNoBackup = errors.New("there is no good backup of this database at the current destination yet: back it up first")

// run does one job from its start to its result. The caller has called begin.
func (m *Manager) run(ctx context.Context, name, kind, trigger, user string) bool {
	run := Run{ID: newID(), Kind: kind, State: StateRunning, Trigger: trigger, User: user, Started: m.now()}
	m.mu.Lock()
	m.record(name).add(run)
	m.saveRecords()
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.cur = nil
		m.mu.Unlock()
	}()

	jctx, cancel := context.WithTimeout(ctx, jobLimit)
	defer cancel()
	set := m.st.Snapshot().DBBackup
	var good *Good
	var err error
	if set == nil || set.Kind == "" {
		err = errors.New("no destination is set")
	} else if kind == KindBackup {
		good, err = m.backup(jctx, name, set, &run)
	} else {
		err = m.restoreTest(jctx, name, set, &run)
	}
	if ctx.Err() != nil {
		return false // the gate is stopping: its next start closes this run
	}
	if errors.Is(err, context.DeadlineExceeded) && jctx.Err() != nil {
		err = fmt.Errorf("stopped: it ran longer than %d hours", int(jobLimit.Hours()))
	}
	run.State, run.Finished = StateOK, m.now()
	if err != nil {
		run.State, run.Message = StateFailed, short(err.Error())
		log.Printf("db-backup: the %s of %s failed: %s", kind, name, run.Message)
	} else {
		log.Printf("db-backup: the %s of %s finished in %s", kind, name, run.Finished.Sub(run.Started).Round(time.Second))
	}
	if good != nil {
		good.Run = run
		good.Log = ""
	}

	m.mu.Lock()
	r := m.record(name)
	for i := range r.Runs {
		if r.Runs[i].ID == run.ID {
			r.Runs[i] = run
		}
	}
	if good != nil {
		r.Good = good
	}
	if err == nil && kind == KindTest {
		t := run
		t.Log = ""
		r.Tested = &t
	}
	m.saveRecords()
	m.mu.Unlock()

	problem := ""
	if err != nil {
		what := "Backup"
		if kind == KindTest {
			what = "Restore test"
		}
		problem = fmt.Sprintf("%s of the database container %s failed: %s", what, name, run.Message)
	}
	m.report(name, kind, problem)
	return err == nil
}

// learn keeps what a job found out about its repository: whether the password it was given
// opens it. A failed dump teaches that too. set is what the job ran with; the settings may
// have changed since. It reports whether it put back the password known before: the new
// repository somebody asked for cannot be made where the earlier one still is.
func (m *Manager) learn(set *store.DBBackup, repo string) (wentBack bool) {
	at := Repo(set)
	err := m.st.Update(func(s *store.State) error {
		b := s.DBBackup
		if b == nil {
			return errNoChange
		}
		known := b.Passwords[at] == set.Password
		notReady := !b.Ready && Repo(b) == at && b.Password == set.Password
		wentBack = repo == repoOther && notReady && !known && b.Passwords[at] != ""
		switch {
		case repo == repoOpen && (!known || notReady):
			if b.Passwords == nil {
				b.Passwords = map[string]string{}
			}
			b.Passwords[at] = set.Password
			b.Ready = b.Ready || notReady
		case repo == repoOther && known:
			delete(b.Passwords, at) // so that the right one can be entered
		case wentBack:
			b.Password, b.Ready = b.Passwords[at], true
		default:
			return errNoChange
		}
		return nil
	})
	if err != nil && !errors.Is(err, errNoChange) {
		log.Printf("db-backup: saving the settings: %v", err)
	}
	return wentBack
}

var errNoChange = errors.New("no change")

// report tells the admins when a database's backups or tests start to fail, and when they
// work again; not on every failure in between.
func (m *Manager) report(name, kind, problem string) {
	m.mu.Lock()
	r := m.record(name)
	slot, key := &r.Alert, "dbbackup."+name
	if kind == KindTest {
		slot, key = &r.TestAlert, "dbtest."+name
	}
	was := *slot
	*slot = problem
	if was != problem {
		m.saveRecords()
	}
	m.mu.Unlock()
	switch {
	case m.notify == nil:
	case problem != "" && was == "":
		m.notify(key, problem, true)
	case problem == "" && was != "":
		m.notify(key, "Resolved: "+was, false)
	}
}

// reportLate reports databases whose last good backup is too old, whatever the reason.
func (m *Manager) reportLate() {
	b := m.st.Snapshot().DBBackup
	if b == nil {
		return
	}
	now := m.now()
	late := map[string]string{}
	m.mu.Lock()
	for name, d := range b.DBs {
		since := d.From
		r := m.recs[name]
		if r != nil && r.Good != nil && r.Good.Started.After(since) {
			since = r.Good.Started
		}
		if (r == nil || r.Alert == "") && now.Sub(since) > lateAfter && (m.cur == nil || m.cur.Name != name) {
			late[name] = fmt.Sprintf("The database container %s has had no good backup for %d hours", name, int(now.Sub(since).Hours()))
		}
	}
	m.mu.Unlock()
	for name, msg := range late {
		m.report(name, KindBackup, msg)
	}
}

// Forget drops what was reported about a database that is not backed up any more.
func (m *Manager) Forget(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r := m.recs[name]; r != nil && (r.Alert != "" || r.TestAlert != "") {
		r.Alert, r.TestAlert = "", ""
		m.saveRecords()
	}
}

// backup dumps one database container into the repository.
func (m *Manager) backup(ctx context.Context, name string, set *store.DBBackup, run *Run) (*Good, error) {
	c, err := m.dc.Inspect(ctx, name)
	if docker.IsNotFound(err) || (err == nil && c.Name != name) { // Docker also accepts the start of an ID
		return nil, errors.New("there is no container with this name")
	}
	if err != nil {
		return nil, err
	}
	if !c.State.Running {
		return nil, errors.New("the container is not running, so its database cannot be dumped")
	}
	engine := engineOfImage(c.Config.Image)
	if engine == "" {
		env, err := m.dc.ContainerEnv(ctx, c.ID)
		if err != nil {
			return nil, err
		}
		engine = engineOfEnv(env)
	}
	if engine == "" {
		return nil, errors.New("this container does not look like PostgreSQL, MySQL or MariaDB")
	}
	res, err := m.runJob(ctx, &spec{kind: KindBackup, name: name, engine: engine, container: c.ID, set: *set})
	if err != nil {
		return nil, err
	}
	run.Log, run.Warning = res.log, res.warning
	if res.exit != 0 {
		return nil, failure(res)
	}
	if res.snapshot == "" {
		return nil, errors.New("the job ended without naming its snapshot")
	}
	for _, n := range res.counts {
		run.Tables += n
	}
	run.Snapshot, run.Size, run.Added = res.snapshot, res.size, res.added
	return &Good{Repo: Repo(set), Engine: engine, Image: c.Config.Image, ImageID: c.Image, Superuser: res.superuser,
		Counts: res.counts}, nil
}

func failure(res *result) error {
	switch {
	case res.exit == 137:
		return errors.New("the job was killed: it needed more than 1 GB of memory, or somebody stopped it")
	case res.message == "":
		return fmt.Errorf("the job failed with exit code %d", res.exit)
	}
	return errors.New(res.message)
}

// restoreTest restores the last good backup into a throw-away database made from the same
// image and counts its tables. The real database is never touched.
func (m *Manager) restoreTest(ctx context.Context, name string, set *store.DBBackup, run *Run) error {
	m.mu.Lock()
	var g *Good
	if r := m.recs[name]; r != nil && r.Good != nil {
		c := *r.Good
		g = &c
	}
	m.mu.Unlock()
	if g == nil || g.Repo != Repo(set) {
		return errNoBackup
	}
	if err := m.roomFor(ctx, g.Size); err != nil {
		return err
	}
	image := g.ImageID
	if _, err := m.dc.ImageInspect(ctx, image); docker.IsNotFound(err) {
		image = g.Image
		if _, err := m.dc.ImageInspect(ctx, image); err != nil {
			return fmt.Errorf("the image %s this database was backed up from is not on the server any more: make a new backup, then test that", g.Image)
		}
	} else if err != nil {
		return err
	}
	id, err := m.dc.Create(ctx, namePrefix+"throwaway-"+newID(), throwawayBody(g, image, name))
	if err != nil {
		return fmt.Errorf("creating the throw-away database: %w", err)
	}
	defer m.remove(ctx, id)
	if err := m.dc.Action(ctx, id, "start"); err != nil {
		return fmt.Errorf("starting the throw-away database: %w", err)
	}
	res, err := m.runJob(ctx, &spec{kind: KindTest, name: name, engine: g.Engine, container: id, snapshot: g.Snapshot, set: *set})
	if err != nil {
		return err
	}
	run.Log, run.Warning, run.Snapshot, run.Size = res.log, res.warning, g.Snapshot, g.Size
	if res.exit != 0 {
		return failure(res)
	}
	run.Tables, err = compareTables(g.Counts, res.counts)
	return err
}

// roomFor refuses a restore that could fill the disk Docker keeps its volumes on. A
// restored database takes more than its dump: its indexes and logs are not in there.
func (m *Manager) roomFor(ctx context.Context, dump int64) error {
	_, free, ok := m.dockerDisk(ctx)
	if need := 3*dump + 1<<30; ok && free < need {
		return fmt.Errorf("not enough free disk space for a restore test: it needs about %.1f GB and %.1f GB are free",
			float64(need)/(1<<30), float64(free)/(1<<30))
	}
	return nil
}

func (m *Manager) dockerDisk(ctx context.Context) (dev uint64, free int64, ok bool) {
	if m.hostRoot == "" {
		return 0, 0, false
	}
	root, err := m.dc.RootDir(ctx)
	if err != nil || root == "" {
		root = "/var/lib/docker"
	}
	p, whole := m.hostPath(root)
	if !whole {
		return 0, 0, false
	}
	return diskOf(p)
}

// hostPath is where a path of the host is seen from here. When a part does not exist or
// cannot be seen, it is the folder before that part, and whole is false.
func (m *Manager) hostPath(p string) (real string, whole bool) {
	at, _, err := m.follow(p)
	return filepath.Join(m.hostRoot, at), err == nil
}

// follow returns where a path of the host really leads, on the host. Links are followed one
// by one, because an absolute one starts at the host's /, not at ours. When a part does not
// exist or cannot be seen, it stops before that part and returns what is left with the error.
func (m *Manager) follow(p string) (at string, todo []string, err error) {
	at, todo = "/", strings.Split(p, "/")
	for links := 0; len(todo) > 0; {
		next := filepath.Join(at, todo[0]) // at holds no links, so ".." is right too
		full := filepath.Join(m.hostRoot, next)
		fi, err := os.Lstat(full)
		if err != nil {
			return at, todo, err
		}
		todo = todo[1:]
		if fi.Mode()&os.ModeSymlink == 0 {
			at = next
			continue
		}
		to, err := os.Readlink(full)
		if links++; err == nil && links > 40 {
			err = errors.New("too many links")
		}
		if err != nil {
			return at, todo, err
		}
		if filepath.IsAbs(to) {
			at = "/"
		}
		todo = append(strings.Split(to, "/"), todo...)
	}
	return at, nil, nil
}

// realFolder is where the backup folder really is. Docker mounts it as root and follows
// links, so one that somebody else on the server put in the way must not lead the backups
// into a system folder.
func (m *Manager) realFolder(dir string) (string, error) {
	if m.hostRoot == "" {
		return dir, nil
	}
	at, rest, err := m.follow(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("the gate cannot see where the backup folder %s leads, because it may not look into every folder on the way: choose one outside people's home folders, such as /var/backups/databases", dir)
	}
	real := filepath.Join(append([]string{at}, rest...)...)
	if real != dir && deploy.CheckDir(real) != nil {
		return "", fmt.Errorf("the backup folder %s is a link that leads to %s, where backups may not go: choose a folder of their own, such as /var/backups/databases", dir, real)
	}
	return real, nil
}

// CheckFolder tells the person who saves the settings what a backup would refuse.
func (m *Manager) CheckFolder(in Settings) error {
	dir := strings.TrimSpace(in.Dir)
	if in.Kind != KindFolder || deploy.CheckDir(dir) != nil {
		return nil // Apply says what is wrong with the text itself
	}
	_, err := m.realFolder(dir)
	return err
}

// CheckKnown refuses a name that is neither a database container here nor switched on.
func (m *Manager) CheckKnown(ctx context.Context, name string) error {
	if b := m.st.Snapshot().DBBackup; b != nil {
		if _, on := b.DBs[name]; on {
			return nil
		}
	}
	found, err := m.Detect(ctx)
	if err != nil {
		return err
	}
	for _, f := range found {
		if f.Name == name {
			return nil
		}
	}
	return ErrUnknown
}

// SameDisk reports whether a backup folder is on the disk that holds Docker's volumes.
// known is false when that cannot be seen from here.
func (m *Manager) SameDisk(ctx context.Context, dir string) (same, known bool) {
	data, _, ok := m.dockerDisk(ctx)
	if !ok {
		return false, false
	}
	p, _ := m.hostPath(dir) // the folder may not exist yet
	dev, _, ok := diskOf(p)
	return ok && dev == data, ok
}
