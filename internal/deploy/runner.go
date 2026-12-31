package deploy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"servergate/internal/docker"
)

// Labels on a runner container. Together with the container's own state they are the
// server's whole record of a deploy, so history survives restarts of the gate.
const (
	labelApp      = "mg-server-gate.app"
	labelTarget   = "mg-server-gate.target" // absent on runs started by older cores
	labelCommit   = "mg-server-gate.commit"
	labelBranch   = "mg-server-gate.branch"
	labelTrigger  = "mg-server-gate.trigger"
	labelUser     = "mg-server-gate.user"
	labelDeadline = "mg-server-gate.deadline" // unix seconds
	labelTimeout  = "mg-server-gate.timeout"  // minutes
	labelPause    = "mg-server-gate.pausepeaks"
	labelCheckUp  = "mg-server-gate.checkup" // seconds; absent: no check, or a server too old for it
)

// peakSettle is how long peaks stay paused after a deploy: the containers it started
// are still warming up, and a sample covers the seconds before it.
const peakSettle = time.Minute

// KeepRuns is how many finished deploys of each target a server keeps, logs included.
const KeepRuns = 10

// DefaultRunnerImage is the image deploys run in: git, ssh and the docker CLI with
// compose. GATE_RUNNER_IMAGE overrides it.
const DefaultRunnerImage = "ghcr.io/magdyelsayyad/mg-server-gate-runner:latest"

// BusyError says the app is already deploying into that folder on this server.
type BusyError struct{ Run *Run }

func (e *BusyError) Error() string {
	return "a deploy of this app into this folder is already running here (" + e.Run.ID + ")"
}

// ofTarget reports whether a runner belongs to target. A run without a target label
// was started by an older core, which had one target per server: it belongs to all.
func ofTarget(labels map[string]string, target string) bool {
	return target == "" || labels[labelTarget] == "" || labels[labelTarget] == target
}

// Runner starts and tracks deploys on this server.
type Runner struct {
	dc    *docker.Client
	image string
	// socket returns where the Docker socket is on the host, to hand it to the runner.
	socket func(context.Context) (string, error)

	mu       sync.Mutex
	pulled   time.Time
	pulling  bool
	stopped  map[string]string // run ID -> canceled | timeout, for runs this process stopped
	finished map[string]*Run   // final views, which never change
}

func NewRunner(dc *docker.Client, image string, socket func(context.Context) (string, error)) *Runner {
	if image == "" {
		image = DefaultRunnerImage
	}
	return &Runner{dc: dc, image: image, socket: socket, stopped: map[string]string{}, finished: map[string]*Run{}}
}

func newID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Start launches a deploy and returns at once; the runner container does the work.
func (r *Runner) Start(ctx context.Context, s Spec) (*Run, error) {
	if err := s.Check(); err != nil {
		return nil, err
	}
	if cur := r.active(ctx, s.App, s.Target); cur != nil {
		return nil, &BusyError{Run: cur}
	}
	if err := r.ensureImage(ctx); err != nil {
		return nil, err
	}
	sock, err := r.socket(ctx)
	if err != nil {
		return nil, err
	}
	files, err := s.Files()
	if err != nil {
		return nil, err
	}
	id := newID()
	labels := map[string]string{
		docker.LabelDeploy: id, labelApp: s.App, labelTarget: s.Target, labelCommit: s.Commit, labelBranch: s.Branch,
		labelTrigger: s.Trigger, labelUser: s.User, labelTimeout: strconv.Itoa(s.TimeoutMin),
		labelDeadline: strconv.FormatInt(time.Now().Add(time.Duration(s.TimeoutMin)*time.Minute).Unix(), 10),
	}
	body := map[string]any{
		"Image":      r.image,
		"Entrypoint": []string{"/bin/sh"},
		"Cmd":        []string{"/mg-deploy/run.sh"},
		"WorkingDir": "/",
		"Labels":     labels,
		"Env":        []string{"DOCKER_HOST=unix:///var/run/docker.sock"},
		"HostConfig": map[string]any{
			// The checkout has the same path inside the runner as on the host, so
			// relative bind mounts in the app's compose file point where they should.
			"Binds":     []string{sock + ":/var/run/docker.sock", s.Dir + ":" + s.Dir},
			"Init":      true,
			"LogConfig": map[string]any{"Type": "json-file", "Config": map[string]string{"max-size": "5m", "max-file": "1"}},
		},
	}
	if s.PausePeaks {
		labels[labelPause] = "1"
	}
	if s.CheckUp > 0 {
		labels[labelCheckUp] = strconv.Itoa(s.CheckUp)
	}
	cid, err := r.dc.Create(ctx, "mg-deploy-"+s.App+"-"+id, body)
	if err != nil {
		return nil, fmt.Errorf("creating the deploy runner: %w", err)
	}
	if err := r.dc.PutArchive(ctx, cid, "/", bytes.NewReader(files)); err != nil {
		_ = r.dc.ForceRemove(context.WithoutCancel(ctx), cid)
		return nil, fmt.Errorf("giving the runner its files: %w", err)
	}
	if err := r.dc.Action(ctx, cid, "start"); err != nil {
		_ = r.dc.ForceRemove(context.WithoutCancel(ctx), cid)
		return nil, fmt.Errorf("starting the deploy runner: %w", err)
	}
	log.Printf("deploy: %s (%s) started run %s on %s, trigger %s", s.Name, s.App, id, s.Dir, s.Trigger)
	return r.Get(ctx, id)
}

// ensureImage pulls the runner image when it is missing, and refreshes it in the
// background twice a day.
func (r *Runner) ensureImage(ctx context.Context) error {
	if _, err := r.dc.ImageInspect(ctx, r.image); err != nil {
		log.Printf("deploy: pulling the runner image %s", r.image)
		if err := r.dc.PullImage(ctx, r.image); err != nil {
			return fmt.Errorf("could not download the runner image %s: %v (set GATE_RUNNER_IMAGE to an image with git, ssh and the docker CLI)", r.image, err)
		}
		r.mu.Lock()
		r.pulled = time.Now()
		r.mu.Unlock()
		return nil
	}
	r.mu.Lock()
	stale := time.Since(r.pulled) > 12*time.Hour && !r.pulling
	if stale {
		r.pulling = true
	}
	r.mu.Unlock()
	if stale {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
			defer cancel()
			err := r.dc.PullImage(ctx, r.image)
			r.mu.Lock()
			// Tried either way: an image built on this server has no registry to pull from.
			r.pulling, r.pulled = false, time.Now()
			r.mu.Unlock()
			if err != nil {
				log.Printf("deploy: could not refresh the runner image (the local copy is used): %v", err)
			}
		}()
	}
	return nil
}

func (r *Runner) containers(ctx context.Context, label, value string) ([]docker.Container, error) {
	return r.dc.ContainersWithLabel(ctx, label, value)
}

func active(c docker.Container) bool {
	return c.State == "running" || c.State == "created" || c.State == "restarting"
}

// PeaksPaused reports whether a deploy that pauses peak recording is running here,
// or ended within peakSettle. It asks Docker, so it holds across a restart of the gate
// and sees a deploy that started and ended between two samples.
func (r *Runner) PeaksPaused(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	list, err := r.containers(ctx, labelPause, "")
	if err != nil {
		return false
	}
	for _, c := range list {
		if active(c) {
			return true
		}
		if run, err := r.Get(ctx, c.Labels[docker.LabelDeploy]); err == nil && time.Since(run.Finished) < peakSettle {
			return true
		}
	}
	return false
}

// active returns the target's running deploy, if any.
func (r *Runner) active(ctx context.Context, app, target string) *Run {
	list, err := r.containers(ctx, labelApp, app)
	if err != nil {
		return nil
	}
	for _, c := range list {
		if c.Labels[docker.LabelDeploy] != "" && active(c) && ofTarget(c.Labels, target) {
			if run, err := r.Get(ctx, c.Labels[docker.LabelDeploy]); err == nil {
				return run
			}
		}
	}
	return nil
}

func (r *Runner) find(ctx context.Context, id string) (*docker.ContainerJSON, error) {
	if !idRe.MatchString(id) {
		return nil, errors.New("invalid run id")
	}
	list, err := r.containers(ctx, docker.LabelDeploy, id)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, ErrNotFound
	}
	return r.dc.Inspect(ctx, list[0].ID)
}

// ErrNotFound means the server has no record of the run (it was cleaned up).
var ErrNotFound = errors.New("no such deploy on this server")

// Get reports one run.
func (r *Runner) Get(ctx context.Context, id string) (*Run, error) {
	r.mu.Lock()
	if f := r.finished[id]; f != nil {
		r.mu.Unlock()
		cp := *f
		return &cp, nil
	}
	r.mu.Unlock()
	c, err := r.find(ctx, id)
	if err != nil {
		return nil, err
	}
	l := c.Config.Labels
	run := &Run{ID: id, App: l[labelApp], Target: l[labelTarget], Commit: l[labelCommit], Branch: l[labelBranch], Trigger: l[labelTrigger],
		User: l[labelUser], ExitCode: c.State.ExitCode}
	run.CheckUp, _ = strconv.Atoi(l[labelCheckUp])
	run.Started = parseTime(c.State.StartedAt)
	if run.Started.IsZero() {
		run.Started = parseTime(c.Created)
	}
	if c.State.Running || c.State.Restarting || c.State.Status == "created" {
		run.State = StateRunning
		return run, nil
	}
	run.Finished = parseTime(c.State.FinishedAt)
	commit, tail := r.logLines(ctx, c.ID)
	if commit != "" {
		run.Commit = commit
	}
	if len(tail) > 0 {
		run.Message = strings.TrimPrefix(tail[len(tail)-1], "==> ")
	}
	r.mu.Lock()
	why := r.stopped[id]
	r.mu.Unlock()
	// stop renames the runner, so the reason outlives this process.
	for _, w := range []string{"canceled", "timeout"} {
		if strings.HasSuffix(c.Name, "-"+w) {
			why = w
		}
	}
	if why == "" && (run.ExitCode == 137 || run.ExitCode == 143) {
		if dl, err := strconv.ParseInt(l[labelDeadline], 10, 64); err == nil && !run.Finished.IsZero() && run.Finished.Unix() >= dl {
			why = "timeout"
		}
	}
	switch {
	case why == "canceled":
		run.State, run.Message = StateCanceled, "Canceled"
	case why == "timeout":
		run.State, run.Message = StateFailed, fmt.Sprintf("Stopped: it ran longer than the app's time limit (%s min)", l[labelTimeout])
	case run.ExitCode == 0:
		run.State = StateSucceeded
	default:
		run.State = StateFailed
		if run.Message == "" {
			run.Message = fmt.Sprintf("The deploy failed with exit code %d", run.ExitCode)
		}
	}
	r.mu.Lock()
	cp := *run
	r.finished[id] = &cp
	r.mu.Unlock()
	return run, nil
}

// logLines scans a finished run's log for the commit the runner checked out (before
// the user's deploy command runs) and returns its last non-empty lines.
func (r *Runner) logLines(ctx context.Context, cid string) (commit string, tail []string) {
	rc, err := r.dc.Logs(ctx, cid, 100000, false, false)
	if err != nil {
		return "", nil
	}
	defer rc.Close()
	sc := bufio.NewScanner(io.LimitReader(rc, 16<<20))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	inCommand := false
	for sc.Scan() {
		line := strings.TrimSpace(stripANSI(sc.Text()))
		if line == "" {
			continue
		}
		if !inCommand {
			if line == "==> Running the deploy command" {
				inCommand = true
			} else if commit == "" {
				if sha, ok := strings.CutPrefix(line, CommitPrefix); ok && isSHA(strings.TrimSpace(sha)) {
					commit = strings.TrimSpace(sha)
				}
			}
		}
		tail = append(tail, line)
		if len(tail) > 5 {
			tail = tail[1:]
		}
	}
	return commit, tail
}

func stripANSI(s string) string {
	if !strings.Contains(s, "\x1b") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '[' {
			j := i + 2
			for j < len(s) && (s[j] < 0x40 || s[j] > 0x7e) {
				j++
			}
			i = j
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func parseTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil || t.Year() < 2000 {
		return time.Time{}
	}
	return t
}

// List returns an app's runs on this server, newest first: those of one target when
// target is set. Runs from before targets (without the label) are left out with
// noLegacy: the core sets it for every target but the one those runs belong to.
func (r *Runner) List(ctx context.Context, app, target string, noLegacy bool) ([]Run, error) {
	list, err := r.containers(ctx, labelApp, app)
	if err != nil {
		return nil, err
	}
	out := []Run{}
	for _, c := range list {
		id := c.Labels[docker.LabelDeploy]
		if id == "" || !ofTarget(c.Labels, target) || (noLegacy && c.Labels[labelTarget] == "") {
			continue
		}
		if run, err := r.Get(ctx, id); err == nil {
			out = append(out, *run)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Started.After(out[j].Started) })
	return out, nil
}

// ContainerID returns the runner container of a run, for its logs.
func (r *Runner) ContainerID(ctx context.Context, id string) (string, error) {
	c, err := r.find(ctx, id)
	if err != nil {
		return "", err
	}
	return c.ID, nil
}

// Cancel stops a running deploy.
func (r *Runner) Cancel(ctx context.Context, id string) error {
	return r.stop(ctx, id, "canceled")
}

func (r *Runner) stop(ctx context.Context, id, why string) error {
	c, err := r.find(ctx, id)
	if err != nil {
		return err
	}
	if !c.State.Running {
		return errors.New("this deploy is not running")
	}
	r.mu.Lock()
	r.stopped[id] = why
	r.mu.Unlock()
	if err := r.dc.Rename(ctx, c.ID, c.Name+"-"+why); err != nil {
		log.Printf("deploy: marking run %s as %s: %v", id, why, err)
	}
	return r.dc.Kill(ctx, c.ID)
}

// Remove deletes the runners of an app (deleted on the core), or of one of its targets.
// A target's removal leaves runs without a target label alone: they may be another's.
func (r *Runner) Remove(ctx context.Context, app, target string) error {
	list, err := r.containers(ctx, labelApp, app)
	if err != nil {
		return err
	}
	for _, c := range list {
		if c.Labels[docker.LabelDeploy] == "" || (target != "" && c.Labels[labelTarget] != target) {
			continue
		}
		if err := r.dc.ForceRemove(ctx, c.ID); err != nil && !docker.IsNotFound(err) {
			return err
		}
	}
	return nil
}

// Run enforces time limits and keeps only the newest KeepRuns finished runs per target.
func (r *Runner) Run(ctx context.Context) {
	t := time.NewTicker(20 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		r.sweep(ctx)
	}
}

func (r *Runner) sweep(ctx context.Context) {
	list, err := r.containers(ctx, docker.LabelDeploy, "")
	if err != nil {
		return
	}
	byApp := map[string][]docker.Container{}
	live := map[string]bool{}
	for _, c := range list {
		id := c.Labels[docker.LabelDeploy]
		live[id] = true
		if c.State == "running" {
			if dl, err := strconv.ParseInt(c.Labels[labelDeadline], 10, 64); err == nil && time.Now().Unix() > dl {
				log.Printf("deploy: run %s passed its time limit, stopping it", id)
				_ = r.stop(ctx, id, "timeout")
			}
			continue
		}
		if !active(c) {
			k := c.Labels[labelApp] + "|" + c.Labels[labelTarget]
			byApp[k] = append(byApp[k], c)
		}
	}
	for _, runs := range byApp {
		sort.Slice(runs, func(i, j int) bool { return runs[i].Created > runs[j].Created })
		for _, c := range runs[min(len(runs), KeepRuns):] {
			if err := r.dc.ForceRemove(ctx, c.ID); err == nil {
				delete(live, c.Labels[docker.LabelDeploy])
			}
		}
	}
	r.mu.Lock()
	for id := range r.finished {
		if !live[id] {
			delete(r.finished, id)
		}
	}
	for id := range r.stopped {
		if !live[id] {
			delete(r.stopped, id)
		}
	}
	r.mu.Unlock()
}
