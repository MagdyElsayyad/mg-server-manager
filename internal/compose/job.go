package compose

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"servergate/internal/deploy"
	"servergate/internal/docker"
)

//go:embed run.sh
var runScript string

// jobDir is where the job container finds the script and the new text.
const jobDir = "/mg-compose"

// Labels of a job container, enough to follow it again after a restart of the gate.
const (
	labelJobID       = "mg-server-gate.compose.id"
	labelJobProject  = "mg-server-gate.compose.project"
	labelJobDir      = "mg-server-gate.compose.dir"
	labelJobAction   = "mg-server-gate.compose.action"
	labelJobUser     = "mg-server-gate.compose.user"
	labelJobDeadline = "mg-server-gate.compose.deadline" // unix seconds
)

const (
	pullTimeout = 10 * time.Minute
	jobTimeout  = 20 * time.Minute
	maxRunning  = 3  // jobs at the same time on this server
	maxKept     = 20 // finished jobs whose log stays in memory
	maxLog      = 64 << 10
)

// Actions.
const (
	Save    = "save"    // put the new text in place
	Apply   = "apply"   // the same, then up -d
	Restore = "restore" // put back the last file that worked, then up -d
	Up      = "up"      // up -d with the file as it is
)

// Job states.
const (
	StateRunning   = "running"
	StateSucceeded = "succeeded"
	StateFailed    = "failed"
)

// Why a job failed, for the panel to offer a way on.
const (
	ReasonInvalid = "invalid" // compose does not accept the file
	ReasonHome    = "home"    // it uses ~ or $HOME
	ReasonUnset   = "unset"   // it uses variables without a value
	ReasonFiles   = "files"   // a file could not be read or written
	ReasonChanged = "changed" // the file changed on the server
	ReasonUp      = "up"      // docker compose up failed or was cut off; a new file is in place
	ReasonOther   = "other"
)

// Exit codes of run.sh.
var exits = map[int]struct{ reason, message string }{
	10: {ReasonInvalid, "Docker Compose does not accept this file. Nothing was changed: the log says what is wrong."},
	11: {ReasonHome, "The file uses your home folder (~ or $HOME), which the gate does not know. Nothing was changed. Write the full path instead."},
	12: {ReasonUnset, "The file uses variables that have no value here, or an env_file outside the project's folder, so the values would be empty or missing. Nothing was changed: see the log. Set them in the project's .env on the server, or give them a value in the file."},
	13: {ReasonFiles, "The file could not be read or written. Nothing was changed: see the log."},
	14: {ReasonChanged, "The file changed on the server in the meantime. Nothing was changed. Open it again to see the new version."},
	15: {ReasonUp, "docker compose up failed: see the log. Some containers may already be changed."},
}

// Job is one change or start of a project.
type Job struct {
	ID       string    `json:"id"`
	Project  string    `json:"project"`
	Action   string    `json:"action"`
	User     string    `json:"user,omitempty"`
	State    string    `json:"state"`
	Reason   string    `json:"reason,omitempty"`
	Message  string    `json:"message,omitempty"`
	Log      string    `json:"log,omitempty"`
	Started  time.Time `json:"started,omitzero"`
	Finished time.Time `json:"finished,omitzero"`

	dir string
	cid string // its container, once made
}

// Request is what to do with a project, already checked by the caller (see Locked).
type Request struct {
	Project    string
	Source     Source
	Action     string
	Text       []byte // for Save and Apply
	Hash       string // the file's content now: another one stops the job
	AllowUnset bool   // go on although the file uses variables without a value
	User       string
}

// BusyError says a job already runs on this project or its folder.
type BusyError struct{ Job Job }

func (e *BusyError) Error() string {
	return "the gate is already working on this project's folder: wait until that is done"
}

var (
	// ErrNoJob means the gate does not know the job (any more).
	ErrNoJob = errors.New("this job is not known here any more: the gate restarted, or it was long ago")
	// ErrTooMany means maxRunning jobs run already.
	ErrTooMany = errors.New("too many compose jobs are running on this server: try again when one is done")
)

var jobIDRe = regexp.MustCompile(`^[0-9a-f]{12}$`)

// Runner runs jobs. Each has one goroutine while it runs; its result and the end of its
// log then stay in memory, and the container is removed.
type Runner struct {
	dc     *docker.Client
	image  string
	socket func(context.Context) (string, error) // the Docker socket's path on the host
	bg     context.Context
	every  time.Duration // between two looks at a running job

	mu      sync.Mutex
	jobs    []*Job // oldest first
	pulled  time.Time
	pulling bool
}

// NewRunner makes a Runner. bg ends with the process.
func NewRunner(bg context.Context, dc *docker.Client, image string, socket func(context.Context) (string, error)) *Runner {
	if image == "" {
		image = deploy.DefaultRunnerImage
	}
	return &Runner{dc: dc, image: image, socket: socket, bg: bg, every: time.Second}
}

func active(status string) bool {
	return status == "running" || status == "created" || status == "restarting"
}

// Start begins a job and returns at once.
func (r *Runner) Start(ctx context.Context, q Request) (*Job, error) {
	if err := q.Source.check(); err != nil {
		return nil, err
	}
	if !ValidProject(q.Project) || len(q.Source.Files) != 1 || !mountable(q.Source.Dir) || len(q.Text) > MaxFile {
		return nil, errors.New("the gate cannot change this project")
	}
	if err := r.adopt(ctx); err != nil {
		return nil, err
	}
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	j := &Job{ID: hex.EncodeToString(b), Project: q.Project, Action: q.Action, User: q.User, State: StateRunning,
		Started: time.Now(), dir: q.Source.Dir}
	r.mu.Lock()
	defer r.mu.Unlock()
	running := 0
	for _, o := range r.jobs {
		if o.State != StateRunning {
			continue
		}
		if o.Project == j.Project || o.dir == j.dir {
			return nil, &BusyError{Job: *o}
		}
		running++
	}
	if running >= maxRunning {
		return nil, ErrTooMany
	}
	r.jobs = append(r.jobs, j)
	r.trim()
	cp := *j
	go r.run(j, q)
	return &cp, nil
}

// trim drops the oldest finished jobs. The caller holds mu.
func (r *Runner) trim() {
	for i := 0; len(r.jobs) > maxKept && i < len(r.jobs); {
		if r.jobs[i].State == StateRunning {
			i++
			continue
		}
		r.jobs = append(r.jobs[:i], r.jobs[i+1:]...)
	}
}

func (r *Runner) run(j *Job, q Request) {
	log.Printf("compose: %s: %s started by %s", j.Project, j.Action, j.User)
	deadline := time.Now().Add(pullTimeout + jobTimeout)
	ctx, cancel := context.WithDeadline(r.bg, deadline)
	defer cancel()
	cid, err := r.launch(ctx, j, q)
	if err != nil {
		r.finish(j, ReasonOther, "The job could not start, so nothing was changed: "+err.Error(), "")
		return
	}
	r.mu.Lock()
	j.cid = cid
	r.mu.Unlock()
	r.watch(j, cid, time.Now().Add(jobTimeout))
}

// launch makes and starts the job's container.
func (r *Runner) launch(ctx context.Context, j *Job, q Request) (string, error) {
	if err := r.ensureImage(ctx); err != nil {
		return "", err
	}
	sock, err := r.socket(ctx)
	if err != nil {
		return "", err
	}
	files, err := jobFiles(q)
	if err != nil {
		return "", err
	}
	cid, err := r.dc.Create(ctx, "mg-compose-"+j.ID, r.jobBody(j, q, sock))
	if err != nil {
		return "", err
	}
	if err = r.dc.PutArchive(ctx, cid, "/", bytes.NewReader(files)); err == nil {
		err = r.dc.Action(ctx, cid, "start")
	}
	if err != nil {
		_ = r.dc.ForceRemove(context.WithoutCancel(ctx), cid)
		return "", err
	}
	return cid, nil
}

// ensureImage downloads the runner image when it is missing, and refreshes it in the
// background twice a day, as deploys do: a server without apps has nothing else that does.
func (r *Runner) ensureImage(ctx context.Context) error {
	_, err := r.dc.ImageInspect(ctx, r.image)
	if err != nil && !docker.IsNotFound(err) {
		return err
	}
	pull := func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, pullTimeout)
		defer cancel()
		err := r.dc.PullImage(ctx, r.image)
		r.mu.Lock()
		// Tried either way: an image built on this server has no registry to pull from.
		r.pulling, r.pulled = false, time.Now()
		r.mu.Unlock()
		return err
	}
	if err != nil {
		if err := pull(ctx); err != nil {
			return fmt.Errorf("could not download the runner image %s: %w (set GATE_RUNNER_IMAGE to an image with git, ssh and the docker CLI)", r.image, err)
		}
		return nil
	}
	r.mu.Lock()
	stale := time.Since(r.pulled) > 12*time.Hour && !r.pulling
	r.pulling = r.pulling || stale
	r.mu.Unlock()
	if stale {
		go func() {
			if err := pull(r.bg); err != nil {
				log.Printf("compose: could not refresh the runner image (the local copy is used): %v", err)
			}
		}()
	}
	return nil
}

func (r *Runner) jobBody(j *Job, q Request, sock string) map[string]any {
	allow := "0"
	if q.AllowUnset {
		allow = "1"
	}
	cmd := []string{jobDir + "/run.sh", q.Action, q.Project, q.Source.Dir, q.Source.Files[0], q.Hash, allow}
	for _, e := range q.Source.Env {
		cmd = append(cmd, "--env-file", e)
	}
	// Mounts, not bind strings: a path may hold a colon, and Docker would create a
	// missing folder for the latter.
	bind := func(from, to string) map[string]any {
		return map[string]any{"Type": "bind", "Source": from, "Target": to}
	}
	return map[string]any{
		"Image":      r.image,
		"Entrypoint": []string{"/bin/sh"},
		"Cmd":        cmd,
		"WorkingDir": "/",
		"Env":        []string{"DOCKER_HOST=unix:///var/run/docker.sock"},
		"Labels": map[string]string{docker.LabelJob: jobKind, labelJobID: j.ID, labelJobProject: j.Project, labelJobDir: j.dir,
			labelJobAction: j.Action, labelJobUser: j.User,
			labelJobDeadline: strconv.FormatInt(time.Now().Add(jobTimeout).Unix(), 10)},
		"HostConfig": map[string]any{
			// The folder has the same path as on the host, so relative paths in the file
			// mean what they mean there.
			"Mounts":    []map[string]any{bind(sock, "/var/run/docker.sock"), bind(q.Source.Dir, q.Source.Dir)},
			"Init":      true,
			"LogConfig": map[string]any{"Type": "json-file", "Config": map[string]string{"max-size": "5m", "max-file": "1"}},
		},
	}
}

// jobFiles is the tar the container gets: the script and the new text.
func jobFiles(q Request) ([]byte, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	now := time.Now()
	add := func(name string, kind byte, mode int64, body []byte) error {
		if err := tw.WriteHeader(&tar.Header{Name: strings.TrimPrefix(jobDir, "/") + "/" + name, Typeflag: kind, Mode: mode,
			Size: int64(len(body)), ModTime: now}); err != nil {
			return err
		}
		_, err := tw.Write(body)
		return err
	}
	err := errors.Join(add("", tar.TypeDir, 0o700, nil), add("run.sh", tar.TypeReg, 0o700, []byte(runScript)))
	if q.Action == Save || q.Action == Apply {
		err = errors.Join(err, add("new", tar.TypeReg, 0o600, q.Text))
	}
	err = errors.Join(err, tw.Close()) // before Bytes: it writes the end of the archive
	return buf.Bytes(), err
}

// watch waits for the job's container to end, or ends it at the deadline, keeps how it
// went and removes it. When the gate itself stops, the container goes on: adopt finds it.
// A job past its deadline is only over once its container is gone: until then it can still
// change the project, so no other job may start there.
func (r *Runner) watch(j *Job, cid string, deadline time.Time) {
	var out string
	stopping := false // the deadline passed and the container was still running
	wait := r.every
	for {
		c, err := r.dc.Inspect(r.bg, cid)
		gone := docker.IsNotFound(err)
		ended := err == nil && !active(c.State.Status)
		switch {
		case r.bg.Err() != nil:
			return
		case gone && !stopping:
			r.finish(j, ReasonOther, "The job's container was removed before it was done.", "")
			return
		case gone || ended || time.Now().After(deadline):
			if ended || out == "" {
				if s := r.readLog(r.bg, cid); s != "" {
					out = s
				}
			}
			first := !stopping
			stopping = stopping || !ended
			if rerr := r.dc.ForceRemove(r.bg, cid); rerr != nil && !docker.IsNotFound(rerr) {
				if first {
					log.Printf("compose: removing the container of job %s: %v", j.ID, rerr)
				}
				if !ended {
					wait = min(2*wait, 30*time.Second) // Docker is in trouble: do not add to it
					break                              // try again; one that ended is left to adopt
				}
			}
			code := -1
			if ended {
				code = c.State.ExitCode
			}
			var reason, message string
			if e, ok := exits[code]; ok {
				reason, message = e.reason, e.message
			} else if code != 0 && stopping {
				reason, message = cutOff(fmt.Sprintf("Stopped: it ran longer than %d minutes.", int(jobTimeout.Minutes())), out)
			} else if code != 0 {
				reason, message = cutOff(fmt.Sprintf("The job was stopped with exit code %d.", code), out)
			}
			r.finish(j, reason, message, out)
			return
		}
		select {
		case <-r.bg.Done():
			return
		case <-time.After(wait):
		}
	}
}

// Lines of run.sh that tell how far it came.
const (
	firstLine = "==> Checking the file\n"
	upLine    = "\n==> Running docker compose up -d\n"
)

// cutOff says what a job that did not end by itself was doing. During up the new file is
// already in place, so the panel must offer the way back. Only up prints so much that the
// first line is no longer in the end of the log that is kept.
func cutOff(what, out string) (reason, message string) {
	if out != "" && (!strings.HasPrefix(out, firstLine) || strings.Contains(out, upLine)) {
		return ReasonUp, what + " docker compose up was still running, so some containers may already be changed: see the log."
	}
	return ReasonOther, what + " Open the file again to see how it is now."
}

func (r *Runner) finish(j *Job, reason, message, out string) {
	r.mu.Lock()
	j.State, j.Reason, j.Message, j.Log, j.Finished, j.cid = StateSucceeded, reason, message, out, time.Now(), ""
	if reason != "" {
		j.State = StateFailed
	}
	r.trim()
	r.mu.Unlock()
	log.Printf("compose: %s: %s %s", j.Project, j.Action, strings.TrimSpace(j.State+" "+reason))
}

// readLog returns the end of the container's output.
func (r *Runner) readLog(ctx context.Context, cid string) string {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	rc, err := r.dc.Logs(ctx, cid, 2000, false, false)
	if err != nil {
		return ""
	}
	defer rc.Close()
	var t tail
	_, _ = io.Copy(&t, rc)
	return t.String()
}

// tail keeps the last maxLog bytes written to it, from a line's start.
type tail struct {
	b   []byte
	cut bool
}

func (t *tail) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > 2*maxLog {
		t.b, t.cut = append(t.b[:0], t.b[len(t.b)-maxLog:]...), true
	}
	return len(p), nil
}

func (t *tail) String() string {
	b, cut := t.b, t.cut
	if len(b) > maxLog {
		b, cut = b[len(b)-maxLog:], true
	}
	if cut {
		if i := bytes.IndexByte(b, '\n'); i >= 0 {
			b = b[i+1:]
		}
	}
	return strings.ToValidUTF8(string(b), "?")
}

// Get returns a job, with its log so far.
func (r *Runner) Get(ctx context.Context, id string) (*Job, error) {
	if !jobIDRe.MatchString(id) {
		return nil, ErrNoJob
	}
	j := r.find(func(j *Job) bool { return j.ID == id })
	if j == nil {
		if err := r.adopt(ctx); err != nil {
			return nil, err
		}
		if j = r.find(func(j *Job) bool { return j.ID == id }); j == nil {
			return nil, ErrNoJob
		}
	}
	if j.State == StateRunning && j.cid != "" {
		j.Log = r.readLog(ctx, j.cid)
	} else if j.State == StateRunning {
		j.Log = "Getting ready. The first time, the runner image is downloaded, which can take a minute.\n"
	}
	return j, nil
}

// Last returns the project's latest job without its log, or nil.
func (r *Runner) Last(ctx context.Context, project string) *Job {
	_ = r.adopt(ctx) // without Docker there is no newer one to find
	j := r.find(func(j *Job) bool { return j.Project == project })
	if j != nil {
		j.Log = ""
	}
	return j
}

// find returns a copy of the newest job that matches.
func (r *Runner) find(match func(*Job) bool) *Job {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := len(r.jobs) - 1; i >= 0; i-- {
		if match(r.jobs[i]) {
			cp := *r.jobs[i]
			return &cp
		}
	}
	return nil
}

// adopt follows the jobs a gate that stopped left behind, and removes what is left of
// helpers and of jobs that are over.
func (r *Runner) adopt(ctx context.Context) error {
	list, err := r.dc.ContainersWithLabel(ctx, docker.LabelJob, jobKind)
	if err != nil {
		return err
	}
	for _, c := range list {
		l := c.Labels
		if l[labelJobID] == "" {
			if time.Since(time.Unix(c.Created, 0)) > 5*time.Minute {
				_ = r.dc.ForceRemove(ctx, c.ID)
			}
			continue
		}
		r.mu.Lock()
		known, over := false, false
		for _, j := range r.jobs {
			if j.ID == l[labelJobID] {
				known, over = true, j.State != StateRunning
			}
		}
		if !known {
			dl, _ := strconv.ParseInt(l[labelJobDeadline], 10, 64)
			j := &Job{ID: l[labelJobID], Project: l[labelJobProject], Action: l[labelJobAction], User: l[labelJobUser],
				State: StateRunning, Started: time.Unix(c.Created, 0), dir: l[labelJobDir], cid: c.ID}
			r.jobs = append(r.jobs, j)
			go r.watch(j, c.ID, time.Unix(dl, 0))
		}
		r.mu.Unlock()
		if over {
			_ = r.dc.ForceRemove(ctx, c.ID)
		}
	}
	return nil
}
