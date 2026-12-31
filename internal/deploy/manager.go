package deploy

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"servergate/internal/store"
)

// CallError is a server's error answer to a node API call.
type CallError struct {
	Status int
	Msg    string
}

func (e *CallError) Error() string { return e.Msg }

func callStatus(err error) int {
	var ce *CallError
	if errors.As(err, &ce) {
		return ce.Status
	}
	return 0
}

// Caller reaches the node API of a server: the core's own ("local") or an agent.
type Caller interface {
	Call(ctx context.Context, server, method, path string, body, out any) error
	// Name is how notifications and logs name the server.
	Name(server string) string
}

// Notifier tells the admins about a deploy (the alert webhook and email).
type Notifier func(server, message string, ok bool)

// Manager is the core's side: it decides when to deploy, asks the target servers to,
// follows each deploy to its end and records the outcome in the store.
type Manager struct {
	st     *store.Store
	call   Caller
	notify Notifier
	bg     context.Context

	mu         sync.Mutex
	jobs       map[string]*job            // by app|target
	lanes      map[string][]chan struct{} // by app|server: the turns not over yet, oldest first
	polling    map[string]bool
	deliveries map[string]time.Time // app|delivery ID of webhooks already handled

	cmu     sync.Mutex
	commits map[string]commitsSeen // newest commits of each app's branch, by app
	reading map[string]bool        // apps whose commits are being read in the background
}

// deliveryTTL is how long a webhook delivery ID is remembered, so the same signed
// delivery cannot be sent again to start deploys.
const (
	deliveryTTL   = 24 * time.Hour
	maxDeliveries = 5000
	tipTries      = 4
)

// tipWait is the pause between reads of the branch when its tip is not yet the
// pushed commit (a git host may answer from a replica a moment behind the push).
var tipWait = 2 * time.Second

type request struct {
	Commit  string
	Trigger string
	User    string
	// Expect is the commit a webhook says was pushed. It is never deployed on its
	// word: a webhook deploys the branch's tip as the git host reports it, and Expect
	// only says which tip to wait for (see tip).
	Expect string
	// prev is the outcome before a deploy that this one replaced while it waited.
	prev string
}

type job struct {
	server string        // where the target lives
	next   *request      // the newest deploy asked for while this one runs
	stop   chan struct{} // set while the job waits for its turn; closed to give up
}

// drop forgets what the job has not started yet: the queued deploy, and the one
// waiting for its turn. It reports whether one was waiting. The caller holds mu.
func (j *job) drop() bool {
	j.next = nil
	if j.stop == nil {
		return false
	}
	close(j.stop)
	j.stop = nil
	return true
}

// turn is a deploy's place among those of its app on one server. Every deploy takes
// one, so that the order is the one they were asked for in.
type turn struct {
	lane  string
	after []chan struct{} // the turns before it, each closed when over
	done  chan struct{}
}

// takeTurn lines up behind the app's other deploys on server. The caller holds mu.
func (m *Manager) takeTurn(app, server string) *turn {
	t := &turn{lane: key(app, server), done: make(chan struct{})}
	t.after = slices.Clone(m.lanes[t.lane])
	m.lanes[t.lane] = append(m.lanes[t.lane], t.done)
	return t
}

// endTurn lets the next ones go. The caller holds mu.
func (m *Manager) endTurn(t *turn) {
	close(t.done)
	left := slices.DeleteFunc(m.lanes[t.lane], func(c chan struct{}) bool { return c == t.done })
	if len(left) == 0 {
		delete(m.lanes, t.lane)
		return
	}
	m.lanes[t.lane] = left
}

// come reports whether every turn before t is over.
func (t *turn) come() bool {
	for _, c := range t.after {
		select {
		case <-c:
		default:
			return false
		}
	}
	return true
}

// wait blocks until t has come. It reports false if stop or ctx ended the wait.
func (t *turn) wait(ctx context.Context, stop <-chan struct{}) bool {
	for _, c := range t.after {
		select {
		case <-c:
		case <-stop:
			return false
		case <-ctx.Done():
			return false
		}
	}
	return true
}

func NewManager(ctx context.Context, st *store.Store, c Caller, n Notifier) *Manager {
	return &Manager{st: st, call: c, notify: n, bg: ctx, jobs: map[string]*job{}, lanes: map[string][]chan struct{}{}, polling: map[string]bool{},
		deliveries: map[string]time.Time{}, commits: map[string]commitsSeen{}, reading: map[string]bool{}}
}

func key(app, target string) string { return app + "|" + target }

func access(a *store.App) Access {
	return Access{Auth: a.Auth, Key: a.KeyPriv, Token: a.Token, KnownHosts: a.KnownHosts}
}

// watchEvery is how often a running deploy is asked how it is doing.
var watchEvery = 3 * time.Second

// Queued is the commit (or "latest") waiting to deploy after the current one, if any.
func (m *Manager) Queued(app, target string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if j := m.jobs[key(app, target)]; j != nil && j.next != nil {
		if j.next.Commit == "" {
			return "latest"
		}
		return j.next.Commit
	}
	return ""
}

// Deploy deploys an app to targets (all of them when targets is empty). A target
// already deploying does this one right after, newest request first.
func (m *Manager) Deploy(appID string, targets []string, commit, trigger, user string) (int, error) {
	return m.deploy(appID, targets, request{Commit: commit, Trigger: trigger, User: user})
}

func (m *Manager) deploy(appID string, targets []string, req request) (int, error) {
	snap := m.st.Snapshot()
	a := snap.App(appID)
	if a == nil {
		return 0, errors.New("app not found")
	}
	if len(targets) == 0 {
		for _, t := range a.Targets {
			targets = append(targets, t.ID)
		}
	}
	if len(targets) == 0 {
		return 0, errors.New("this app has no servers yet: add one on its page")
	}
	for _, id := range targets {
		if a.Target(id) == nil {
			return 0, fmt.Errorf("%q is not one of this app's servers", id)
		}
	}
	for _, id := range targets {
		m.start(appID, a.Target(id).Server, id, req, "")
	}
	return len(targets), nil
}

// start runs req on one target, or queues it behind the deploy already running there.
// With watch set, the job first follows that already started run.
func (m *Manager) start(appID, server, target string, req request, watch string) {
	k := key(appID, target)
	m.mu.Lock()
	if j := m.jobs[k]; j != nil {
		r := req
		j.next = &r
		m.mu.Unlock()
		return
	}
	m.jobs[k] = &job{server: server}
	tn := m.takeTurn(appID, server)
	m.mu.Unlock()
	go func() {
		replaced := false
		if watch != "" {
			m.follow(appID, target, watch)
		} else {
			replaced = m.once(appID, target, req, tn)
		}
		for {
			m.mu.Lock()
			j := m.jobs[k]
			if j.next == nil {
				m.endTurn(tn)
				delete(m.jobs, k)
				m.mu.Unlock()
				return
			}
			req = *j.next
			j.next = nil
			if !replaced { // a deploy that replaced a waiting one keeps its turn
				m.endTurn(tn)
				tn = m.takeTurn(appID, server)
			}
			m.mu.Unlock()
			replaced = m.once(appID, target, req, tn)
		}
	}()
}

func (m *Manager) setLast(appID, target string, ref store.AppRunRef) {
	err := m.st.Update(func(s *store.State) error {
		a := s.App(appID)
		if a == nil {
			return errors.New("app removed")
		}
		t := a.Target(target)
		if t == nil {
			return errors.New("target removed")
		}
		r := ref
		t.Last = &r
		if ref.State == StateSucceeded {
			t.Deployed, t.At = ref.Commit, ref.Finished
		}
		return nil
	})
	if err != nil && err.Error() != "app removed" && err.Error() != "target removed" {
		log.Printf("deploy: saving the state of %s, target %s: %v", appID, target, err)
	}
}

// learn pins a host key found on first contact with the app's git server.
func (m *Manager) learn(appID, line string) {
	if line == "" {
		return
	}
	_ = m.st.Update(func(s *store.State) error {
		if a := s.App(appID); a != nil && !strings.Contains(a.KnownHosts, line) {
			a.KnownHosts = strings.TrimSpace(a.KnownHosts + "\n" + line)
			log.Printf("deploy: %s: pinned the SSH host key %s", a.Name, line)
		}
		return nil
	})
}

// SpecFor builds what a server needs for one deploy of a to its target t.
func SpecFor(a *store.App, t *store.AppTarget, serverName, commit, trigger, user string) Spec {
	return Spec{App: a.ID, Target: t.ID, Name: a.Name, Server: serverName, Repo: a.Repo, Branch: a.Branch, Commit: commit,
		Auth: a.Auth, Key: a.KeyPriv, Token: a.Token, KnownHosts: a.KnownHosts, Dir: t.Dir, Command: t.Command,
		EnvFile: t.EnvFile, Env: EnvFor(a, t), TimeoutMin: t.TimeoutMin, Trigger: trigger, User: user,
		PausePeaks: !t.PeaksWhileDeploying, CheckUp: t.CheckUp}
}

// EnvFor returns the environment of a deploy to t: the app's shared variables, with
// the target's own added or replacing those of the same name.
func EnvFor(a *store.App, t *store.AppTarget) []EnvVar {
	return MergeEnv(EnvVars(a.Env), EnvVars(t.Env))
}

// SharedDir is t's folder when the app has another target on the same server, so logs
// and notifications can tell the two apart, and "" otherwise.
func SharedDir(a *store.App, t *store.AppTarget) string {
	for _, o := range a.Targets {
		if o.ID != t.ID && o.Server == t.Server {
			return t.Dir
		}
	}
	return ""
}

// EnvVars drops what a deploy does not need of stored variables.
func EnvVars(list []store.AppEnv) []EnvVar {
	out := make([]EnvVar, len(list))
	for i, e := range list {
		out[i] = EnvVar{Name: e.Name, Value: e.Value}
	}
	return out
}

// MergeEnv returns base with over applied: a variable of over replaces the one of the
// same name in base, in its place, and the others follow base's.
func MergeEnv(base, over []EnvVar) []EnvVar {
	if len(base)+len(over) == 0 {
		return nil
	}
	out := make([]EnvVar, 0, len(base)+len(over))
	at := map[string]int{}
	for _, l := range [][]EnvVar{base, over} {
		for _, e := range l {
			if i, ok := at[e.Name]; ok {
				out[i].Value = e.Value
				continue
			}
			at[e.Name] = len(out)
			out = append(out, e)
		}
	}
	return out
}

// once runs one deploy to its end, when its turn tn has come unless the app deploys in
// parallel. It reports true if it did not start because a newer request, now the job's
// next, came in while it waited.
func (m *Manager) once(appID, target string, req request, tn *turn) (replaced bool) {
	ctx := m.bg
	snap := m.st.Snapshot()
	a := snap.App(appID)
	if a == nil || a.Target(target) == nil {
		return false
	}
	t := a.Target(target)
	server := t.Server
	dir := SharedDir(a, t)
	prev := m.previousState(appID, target)
	if prev == "" {
		prev = req.prev
	}
	commit := req.Commit
	if commit == "" {
		// Name the commit up front, so every server gets the same one. If the git host
		// cannot be read, commit stays empty and the runner checks out the branch tip.
		commit = m.tip(ctx, a, req.Expect)
		// Only a webhook deploy, which goes to every auto server, marks the tip as seen.
		// A manual one may skip some, and the poller must still deploy it to them.
		if commit != "" && req.Trigger == "webhook" {
			_ = m.st.Update(func(s *store.State) error {
				if x := s.App(appID); x != nil {
					x.Head, x.HeadSeen = commit, time.Now()
				}
				return nil
			})
		}
	}
	ref := store.AppRunRef{State: StateStarting, Commit: commit, Trigger: req.Trigger, Started: time.Now()}
	if !a.Parallel && !tn.come() {
		k, stop := key(appID, target), make(chan struct{})
		m.mu.Lock()
		m.jobs[k].stop = stop
		m.mu.Unlock()
		ref.State, ref.Message = StateWaiting, "Waiting for the app's other copy on this server to finish deploying"
		m.setLast(appID, target, ref)
		tn.wait(ctx, stop)
		if ctx.Err() != nil {
			return false // still waiting in the store: Resume picks it up
		}
		m.mu.Lock()
		j := m.jobs[k]
		dropped := j.stop == nil
		j.stop = nil
		if !dropped && j.next != nil {
			j.next.prev = prev
			m.mu.Unlock()
			return true
		}
		m.mu.Unlock()
		if dropped {
			ref.State, ref.Message, ref.Finished = StateCanceled, "Canceled before it started", time.Now()
			m.setLast(appID, target, ref)
			m.report(a.Name, server, dir, ref, prev)
			return false
		}
		// The app may have been changed meanwhile: deploy it as it is now.
		snap = m.st.Snapshot()
		if a = snap.App(appID); a == nil || a.Target(target) == nil {
			return false
		}
		t = a.Target(target)
		server, dir = t.Server, SharedDir(a, t)
		ref.State, ref.Message, ref.Started = StateStarting, "", time.Now()
	}
	m.setLast(appID, target, ref)
	spec := SpecFor(a, t, m.call.Name(server), commit, req.Trigger, req.User)
	if spec.CheckUp > 0 {
		spec.CheckSkip = NestedDirs(&snap, t)
	}
	limit := time.Duration(max(t.TimeoutMin, 1)) * time.Minute

	var run Run
	var err error
	for waited := time.Duration(0); ; waited += 10 * time.Second {
		cctx, cancel := context.WithTimeout(ctx, 10*time.Minute) // the first deploy may pull the runner image
		err = m.call.Call(cctx, server, http.MethodPost, "/deploys", spec, &run)
		cancel()
		// Already deploying there (started before the core restarted): wait for it.
		if callStatus(err) != http.StatusConflict || waited > limit {
			break
		}
		ref.Message = "Waiting for the deploy already running in this folder"
		m.setLast(appID, target, ref)
		select {
		case <-ctx.Done():
			return false
		case <-time.After(10 * time.Second):
		}
	}
	if err != nil {
		ref.State, ref.Message, ref.Finished = StateFailed, "Could not start: "+err.Error(), time.Now()
		m.setLast(appID, target, ref)
		m.report(a.Name, server, dir, ref, prev)
		return false
	}
	ref.ID, ref.State, ref.Message = run.ID, StateRunning, ""
	// A server that echoes no wait does not know the check: it deploys without it.
	ref.Unchecked = spec.CheckUp > 0 && run.CheckUp == 0
	if ref.Unchecked {
		log.Printf("deploy: %s on %s: the server is too old to check that the app came up", a.Name, where(m.call.Name(server), dir))
	}
	m.setLast(appID, target, ref)
	m.watch(ctx, a.Name, appID, server, target, dir, ref, limit, prev)
	return false
}

// tip reads the commit at the tip of a's branch ("" if the git host cannot be read).
// With expect set (the commit a webhook named) it reads again for a few seconds until
// the tip is that commit, then settles for whatever the tip is: an old delivery sent
// again therefore deploys the current code, never the old commit it names.
func (m *Manager) tip(ctx context.Context, a *store.App, expect string) string {
	head := ""
	for try := 0; try < tipTries; try++ {
		h, learned, err := Head(ctx, a.Repo, a.Branch, access(a))
		if learned != "" {
			m.learn(a.ID, learned)
			a.KnownHosts = strings.TrimSpace(a.KnownHosts + "\n" + learned)
		}
		if err != nil {
			return head
		}
		head = h
		if expect == "" || h == expect {
			return h
		}
		select {
		case <-ctx.Done():
			return head
		case <-time.After(tipWait):
		}
	}
	log.Printf("deploy: %s: the webhook named %s, but the tip of %s is %s: deploying the tip", a.Name, short(expect), a.Branch, short(head))
	return head
}

// follow resumes watching a run the core started before it restarted.
func (m *Manager) follow(appID, target, runID string) {
	snap := m.st.Snapshot()
	a := snap.App(appID)
	if a == nil || a.Target(target) == nil || a.Target(target).Last == nil {
		return
	}
	t := a.Target(target)
	m.watch(m.bg, a.Name, appID, t.Server, target, SharedDir(a, t), *t.Last,
		time.Duration(max(t.TimeoutMin, 1))*time.Minute, "")
}

// watch polls the server until the run ends, then records and reports the outcome.
func (m *Manager) watch(ctx context.Context, name, appID, server, target, dir string, ref store.AppRunRef, limit time.Duration, prev string) {
	deadline := time.Now().Add(limit + 10*time.Minute)
	lastErr := ""
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(watchEvery):
		}
		var run Run
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := m.call.Call(cctx, server, http.MethodGet, "/deploys/"+ref.ID, nil, &run)
		cancel()
		if err != nil {
			if callStatus(err) == http.StatusNotFound {
				ref.State, ref.Message, ref.Finished = StateFailed, "The server has no record of this deploy any more", time.Now()
				break
			}
			if time.Now().After(deadline) {
				ref.State, ref.Message, ref.Finished = StateFailed, "Lost contact with the server during the deploy: "+err.Error(), time.Now()
				break
			}
			if e := err.Error(); e != lastErr {
				lastErr = e
				log.Printf("deploy: %s on %s: %v (retrying)", name, where(m.call.Name(server), dir), err)
			}
			continue
		}
		if run.Commit != "" && run.Commit != ref.Commit {
			ref.Commit = run.Commit
			m.setLast(appID, target, ref)
		}
		if !Finished(run.State) {
			continue
		}
		ref.State, ref.Message, ref.Finished = run.State, run.Message, run.Finished
		if ref.Finished.IsZero() {
			ref.Finished = time.Now()
		}
		if ref.Unchecked && ref.State == StateSucceeded {
			ref.Message = "Deployed without checking that the app came up: the agent on " + m.call.Name(server) + " is too old for the check. Update it"
		}
		break
	}
	m.setLast(appID, target, ref)
	m.report(name, server, dir, ref, prev)
}

// where names a server, and the folder when it holds more than one target of the app.
func where(serverName, dir string) string {
	if dir == "" {
		return serverName
	}
	return serverName + " (" + dir + ")"
}

func (m *Manager) previousState(appID, target string) string {
	snap := m.st.Snapshot()
	if a := snap.App(appID); a != nil {
		if t := a.Target(target); t != nil && t.Last != nil && Finished(t.Last.State) {
			return t.Last.State
		}
	}
	return ""
}

func short(c string) string {
	if len(c) > 7 {
		return c[:7]
	}
	return c
}

// report logs the outcome and notifies about failures, automatic deploys and recoveries.
// dir is the target's folder when the app has several on that server, else "".
func (m *Manager) report(name, server, dir string, ref store.AppRunRef, prev string) {
	where := where(m.call.Name(server), dir)
	commit := ""
	if ref.Commit != "" {
		commit = " (" + short(ref.Commit) + ")"
	}
	// A notification already names the server: the folder tells two targets there apart.
	if dir != "" {
		commit += " in " + dir
	}
	switch ref.State {
	case StateSucceeded:
		log.Printf("deploy: %s deployed%s on %s", name, commit, where)
		if m.notify != nil && (ref.Trigger == "webhook" || ref.Trigger == "poll" || prev == StateFailed) {
			m.notify(server, fmt.Sprintf("Deployed %s%s", name, commit), true)
		}
	case StateCanceled:
		log.Printf("deploy: %s%s on %s was canceled", name, commit, where)
	default:
		log.Printf("deploy: %s%s on %s failed: %s", name, commit, where, ref.Message)
		if m.notify != nil {
			m.notify(server, fmt.Sprintf("Deploy of %s%s failed: %s", name, commit, ref.Message), false)
		}
	}
}

// Resume follows the deploys that were running when the core stopped, then lines up
// again those that were waiting for them.
func (m *Manager) Resume() {
	snap := m.st.Snapshot()
	for _, a := range snap.Apps {
		for _, t := range a.Targets {
			if t.Last == nil || Finished(t.Last.State) || t.Last.State == StateWaiting {
				continue
			}
			if t.Last.ID == "" {
				ref := *t.Last
				ref.State, ref.Message, ref.Finished = StateFailed, "Interrupted: the core restarted before the deploy started", time.Now()
				m.setLast(a.ID, t.ID, ref)
				continue
			}
			m.start(a.ID, t.Server, t.ID, request{}, t.Last.ID)
		}
	}
	for _, a := range snap.Apps {
		for _, t := range a.Targets {
			if t.Last != nil && t.Last.State == StateWaiting {
				m.start(a.ID, t.Server, t.ID, request{Commit: t.Last.Commit, Trigger: t.Last.Trigger}, "")
			}
		}
	}
}

// Cancel stops an app's running deploy on one target, or the one waiting for its turn.
func (m *Manager) Cancel(ctx context.Context, appID, target string) error {
	snap := m.st.Snapshot()
	a := snap.App(appID)
	if a == nil || a.Target(target) == nil {
		return errors.New("app or server not found")
	}
	m.mu.Lock()
	waiting := false
	if j := m.jobs[key(appID, target)]; j != nil {
		waiting = j.drop() // a cancel also drops what was queued
	}
	m.mu.Unlock()
	if waiting {
		return nil
	}
	t := a.Target(target)
	if t.Last == nil || t.Last.ID == "" || Finished(t.Last.State) {
		return errors.New("nothing is deploying there")
	}
	return m.call.Call(ctx, t.Server, http.MethodPost, "/deploys/"+t.Last.ID+"/cancel", map[string]any{}, nil)
}

// Gone is a target that was removed, as Forget needs it.
type Gone struct{ ID, Server string }

// Forget drops any queued deploys of removed targets and deletes their runs (and logs)
// from their servers, in the background. With all set the whole app was removed.
func (m *Manager) Forget(appID string, gone []Gone, all bool) {
	m.mu.Lock()
	for _, g := range gone {
		if j := m.jobs[key(appID, g.ID)]; j != nil {
			j.drop()
		}
	}
	m.mu.Unlock()
	done := map[string]bool{}
	for _, g := range gone {
		path := "/deploys?app=" + appID + "&target=" + g.ID
		if all {
			if done[g.Server] {
				continue
			}
			done[g.Server], path = true, "/deploys?app="+appID
		}
		go func() {
			ctx, cancel := context.WithTimeout(m.bg, time.Minute)
			defer cancel()
			if err := m.call.Call(ctx, g.Server, http.MethodDelete, path, nil, nil); err != nil {
				log.Printf("deploy: removing the runs of %s from %s: %v", appID, g.Server, err)
			}
		}()
	}
}

// DropServer cancels any queued deploys to a server that was removed from the core.
func (m *Manager) DropServer(server string) {
	m.mu.Lock()
	for _, j := range m.jobs {
		if j.server == server {
			j.drop()
		}
	}
	m.mu.Unlock()
}

// Check reads the branch's tip now: it tests the app's access and pins the host key.
func (m *Manager) Check(ctx context.Context, appID string) (string, error) {
	snap := m.st.Snapshot()
	a := snap.App(appID)
	if a == nil {
		return "", errors.New("app not found")
	}
	head, learned, err := Head(ctx, a.Repo, a.Branch, access(a))
	m.learn(appID, learned)
	_ = m.st.Update(func(s *store.State) error {
		x := s.App(appID)
		if x == nil {
			return nil
		}
		x.Polled = time.Now()
		if err != nil {
			x.PollError = err.Error()
			return nil
		}
		x.PollError = ""
		if x.Head == "" { // a newer tip is left for the poller to notice and deploy
			x.Head, x.HeadSeen = head, time.Now()
		}
		return nil
	})
	return head, err
}

// ---- triggers -------------------------------------------------------------------------

// autoTargets lists the targets a push or a new commit deploys to: none while the
// app's auto-deploy is paused.
func autoTargets(a *store.App) []string {
	if a.AutoPaused {
		return nil
	}
	return autoTargetsSet(a)
}

// autoTargetsSet lists the targets set to deploy on push, paused or not.
func autoTargetsSet(a *store.App) []string {
	var out []string
	for _, t := range a.Targets {
		if t.Auto {
			out = append(out, t.ID)
		}
	}
	return out
}

// Webhook handles a push event for an app. It returns the HTTP status and a message
// for the git host's delivery log.
func (m *Manager) Webhook(appID string, h http.Header, body []byte) (int, string) {
	snap := m.st.Snapshot()
	a := snap.App(appID)
	if a == nil {
		return http.StatusNotFound, "unknown app"
	}
	if err := VerifyWebhook(a.WebhookSecret, h, body); err != nil {
		log.Printf("deploy: %s: refused a webhook: %v", a.Name, err)
		return http.StatusUnauthorized, err.Error()
	}
	push, ignore, err := ParsePush(h, body)
	if err != nil {
		return http.StatusBadRequest, err.Error()
	}
	if ignore != "" {
		return http.StatusOK, ignore
	}
	if !m.firstDelivery(appID, DeliveryID(h)) {
		log.Printf("deploy: %s: ignored a webhook delivery received before (%s)", a.Name, DeliveryID(h))
		return http.StatusOK, "ignored: this delivery was received before; use Deploy in the panel to deploy again"
	}
	if push.Ref != "refs/heads/"+a.Branch {
		return http.StatusOK, fmt.Sprintf("ignored: push to %s; this app deploys refs/heads/%s", push.Ref, a.Branch)
	}
	if push.Deleted {
		return http.StatusOK, "ignored: the branch was deleted"
	}
	if a.AutoPaused {
		return http.StatusOK, "ignored: auto-deploy is turned off for this app; turn it on in the panel, or use Deploy"
	}
	targets := autoTargets(a)
	if len(targets) == 0 {
		return http.StatusOK, "no server deploys this app automatically: turn on auto-deploy for a server on the app's page"
	}
	user := push.Pusher
	if user == "" {
		user = "webhook"
	}
	// The signature proves who sent the body, not when: a delivery sent again later
	// would name an old commit. So the deploy takes the tip of the branch from the git
	// host itself, waiting a moment for it to become the pushed commit.
	n, err := m.deploy(appID, targets, request{Trigger: "webhook", User: user, Expect: push.After})
	if err != nil {
		return http.StatusInternalServerError, err.Error()
	}
	log.Printf("deploy: %s: push of %s by %s, deploying the tip of %s to %d server(s)", a.Name, short(push.After), user, a.Branch, n)
	return http.StatusAccepted, fmt.Sprintf("deploying the tip of %s (pushed: %s) to %d server(s)", a.Branch, short(push.After), n)
}

// DeliveryID is the git host's ID of one webhook delivery ("" if it sends none).
func DeliveryID(h http.Header) string {
	for _, k := range []string{"X-GitHub-Delivery", "X-Gitea-Delivery", "X-Gogs-Delivery", "X-Gitlab-Event-UUID", "X-Gitlab-Webhook-UUID"} {
		if v := strings.TrimSpace(h.Get(k)); v != "" {
			if len(v) > 128 {
				v = v[:128]
			}
			return k + ":" + v
		}
	}
	return ""
}

// firstDelivery records a delivery ID and reports whether it is new.
func (m *Manager) firstDelivery(appID, id string) bool {
	if id == "" {
		return true
	}
	k := appID + "|" + id
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	if t, ok := m.deliveries[k]; ok && now.Sub(t) < deliveryTTL {
		return false
	}
	if len(m.deliveries) >= maxDeliveries {
		for dk, t := range m.deliveries {
			if now.Sub(t) >= deliveryTTL {
				delete(m.deliveries, dk)
			}
		}
		for dk := range m.deliveries { // still full: forget an arbitrary one
			if len(m.deliveries) < maxDeliveries {
				break
			}
			delete(m.deliveries, dk)
		}
	}
	m.deliveries[k] = now
	return true
}

// Run polls the branches of apps that poll, each at its own interval.
func (m *Manager) Run(ctx context.Context) {
	t := time.NewTicker(20 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		snap := m.st.Snapshot()
		for i := range snap.Apps {
			a := &snap.Apps[i]
			every := time.Duration(max(a.PollMinutes, 1)) * time.Minute
			// A paused app is still polled, so its tip stays known: turning auto-deploy
			// back on then deploys only what is pushed after that.
			if !a.Poll || len(autoTargetsSet(a)) == 0 || time.Since(a.Polled) < every {
				continue
			}
			m.mu.Lock()
			busy := m.polling[a.ID]
			m.polling[a.ID] = true
			m.mu.Unlock()
			if busy {
				continue
			}
			go func(id string) {
				defer func() { m.mu.Lock(); delete(m.polling, id); m.mu.Unlock() }()
				m.poll(ctx, id)
			}(a.ID)
		}
	}
}

func (m *Manager) poll(ctx context.Context, appID string) {
	snap := m.st.Snapshot()
	a := snap.App(appID)
	if a == nil {
		return
	}
	head, learned, err := Head(ctx, a.Repo, a.Branch, access(a))
	m.learn(appID, learned)
	old := ""
	_ = m.st.Update(func(s *store.State) error {
		x := s.App(appID)
		if x == nil {
			return nil
		}
		x.Polled = time.Now()
		if err != nil {
			if x.PollError != err.Error() {
				log.Printf("deploy: %s: polling %s: %v", x.Name, x.Branch, err)
			}
			x.PollError = err.Error()
			return nil
		}
		x.PollError = ""
		old = x.Head
		if head != x.Head {
			x.Head, x.HeadSeen = head, time.Now()
		}
		return nil
	})
	if err != nil || old == "" || old == head {
		return // the first look only records where the branch is
	}
	// Read again: auto-deploy may have been paused while the git host answered. An
	// empty list would mean every target, so none is no deploy.
	snap = m.st.Snapshot()
	if a = snap.App(appID); a == nil {
		return
	}
	targets := autoTargets(a)
	if len(targets) == 0 {
		return
	}
	if n, err := m.Deploy(appID, targets, head, "poll", "polling"); err == nil {
		log.Printf("deploy: %s: %s moved to %s, deploying to %d server(s)", a.Name, a.Branch, short(head), n)
	}
}
