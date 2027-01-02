package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"servergate/internal/alerts"
	"servergate/internal/auth"
	"servergate/internal/deploy"
	"servergate/internal/fleet"
	"servergate/internal/node"
	"servergate/internal/store"
)

// ---- reaching servers for deploys -------------------------------------------------

// nodeCaller calls the node API of the core's own server in process, and of agents
// through the pinned link.
type nodeCaller struct{ s *Server }

// raw calls a server's node API as the core and returns the answer as it is.
func (c nodeCaller) raw(ctx context.Context, server, method, path string, body any) (status int, resp []byte, err error) {
	var b []byte
	if body != nil {
		if b, err = json.Marshal(body); err != nil {
			return 0, nil, err
		}
	}
	if server == fleet.LocalID {
		req := httptest.NewRequestWithContext(ctx, method, path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(node.UserHeader, "the core")
		rec := httptest.NewRecorder()
		c.s.node.ServeHTTP(rec, req)
		return rec.Code, rec.Body.Bytes(), nil
	}
	return c.s.fleet.Request(ctx, server, method, path, b)
}

func (c nodeCaller) Call(ctx context.Context, server, method, path string, body, out any) error {
	status, resp, err := c.raw(ctx, server, method, path, body)
	if err != nil {
		return err
	}
	if status >= 300 {
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(resp, &e) != nil || e.Error == "" {
			e.Error = fmt.Sprintf("the server answered HTTP %d", status)
		}
		return &deploy.CallError{Status: status, Msg: e.Error}
	}
	if out != nil {
		return json.Unmarshal(resp, out)
	}
	return nil
}

func (c nodeCaller) Name(server string) string {
	if server == fleet.LocalID {
		return "the core's server"
	}
	snap := c.s.st.Snapshot()
	if a := snap.Server(server); a != nil {
		return a.Name
	}
	return server
}

// notifyDeploy sends a deploy's outcome through the alert channels.
func (s *Server) notifyDeploy(server, msg string, ok bool) {
	settings := s.st.Snapshot().Alerts
	e := alerts.Event{T: time.Now(), Key: "deploy", State: "firing", Message: msg}
	if ok {
		e.State = "resolved"
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		var err error
		if server == fleet.LocalID {
			err = alerts.Notify(ctx, settings, e)
		} else {
			err = alerts.NotifyAs(ctx, settings, nodeCaller{s}.Name(server), e)
		}
		if err != nil {
			log.Printf("deploy: notify: %v", err)
		}
	}()
}

// ---- views -------------------------------------------------------------------------

type targetView struct {
	store.AppTarget
	Env     []envView `json:"env"` // shadows AppTarget.Env, whose secrets the panel never gets
	Name    string    `json:"name"`
	Missing bool      `json:"missing,omitempty"` // the server was removed from the core
	Queued  string    `json:"queued,omitempty"`
}

type appView struct {
	ID            string       `json:"id"`
	Name          string       `json:"name"`
	Repo          string       `json:"repo"`
	Branch        string       `json:"branch"`
	Auth          string       `json:"auth"`
	KeyPub        string       `json:"keyPub,omitempty"`
	HasToken      bool         `json:"hasToken,omitempty"`
	KnownHosts    string       `json:"knownHosts,omitempty"`
	Env           []envView    `json:"env"` // shared by every target
	WebhookPath   string       `json:"webhookPath"`
	WebhookSecret string       `json:"webhookSecret"`
	AutoDeploy    bool         `json:"autoDeploy"`
	Poll          bool         `json:"poll"`
	PollMinutes   int          `json:"pollMinutes"`
	Parallel      bool         `json:"parallel"` // copies on one server deploy at the same time
	Head          string       `json:"head,omitempty"`
	HeadSeen      time.Time    `json:"headSeen,omitzero"`
	PollError     string       `json:"pollError,omitempty"`
	Polled        time.Time    `json:"polled,omitzero"`
	Targets       []targetView `json:"targets"`
	Created       time.Time    `json:"created"`
	Updated       time.Time    `json:"updated"`

	// HeadCommit is the commit at the branch tip, on the list only, once it was read.
	HeadCommit *deploy.Commit `json:"headCommit,omitempty"`
}

// envView is one environment variable as the panel sees it: a secret's value is left out.
type envView struct {
	Name   string `json:"name"`
	Value  string `json:"value"`
	Secret bool   `json:"secret,omitempty"`
	Set    bool   `json:"set,omitempty"` // a secret has a saved value
}

func envViews(list []store.AppEnv) []envView {
	out := make([]envView, 0, len(list))
	for _, e := range list {
		ev := envView{Name: e.Name, Secret: e.Secret, Value: e.Value}
		if e.Secret {
			ev.Value, ev.Set = "", e.Value != ""
		}
		out = append(out, ev)
	}
	return out
}

func (s *Server) appView(snap *store.State, a store.App) appView {
	v := appView{ID: a.ID, Name: a.Name, Repo: a.Repo, Branch: a.Branch, Auth: a.Auth, KeyPub: a.KeyPub,
		HasToken: a.Token != "", KnownHosts: a.KnownHosts, WebhookPath: "/hooks/" + a.ID, WebhookSecret: a.WebhookSecret,
		AutoDeploy: !a.AutoPaused, Poll: a.Poll, PollMinutes: a.PollMinutes, Parallel: a.Parallel, Head: a.Head, HeadSeen: a.HeadSeen, PollError: a.PollError, Polled: a.Polled,
		Created: a.Created, Updated: a.Updated, Targets: []targetView{}, Env: envViews(a.Env)}
	for _, t := range a.Targets {
		tv := targetView{AppTarget: t, Env: envViews(t.Env), Queued: s.apps.Queued(a.ID, t.ID)}
		tv.AppTarget.Env = nil
		if t.Server == fleet.LocalID {
			tv.Name = "This server (core)"
		} else if x := snap.Server(t.Server); x != nil {
			tv.Name = x.Name
		} else {
			tv.Name, tv.Missing = t.Server, true
		}
		v.Targets = append(v.Targets, tv)
	}
	return v
}

func (s *Server) getApps(w http.ResponseWriter, r *http.Request, _ store.User) {
	snap := s.st.Snapshot()
	out := make([]appView, 0, len(snap.Apps))
	for _, a := range snap.Apps {
		v := s.appView(&snap, a)
		if c, ok := s.apps.HeadCommit(a.ID); ok {
			v.HeadCommit = &c
		}
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	writeJSON(w, http.StatusOK, map[string]any{"apps": out, "runnerImage": s.cfg.RunnerImage})
}

func (s *Server) getApp(w http.ResponseWriter, r *http.Request, _ store.User) {
	snap := s.st.Snapshot()
	a := snap.App(r.PathValue("id"))
	if a == nil {
		writeErr(w, http.StatusNotFound, "app not found")
		return
	}
	writeJSON(w, http.StatusOK, s.appView(&snap, *a))
}

// ---- create, change, delete ---------------------------------------------------------

type appInput struct {
	Name            string     `json:"name"`
	Repo            string     `json:"repo"`
	Branch          string     `json:"branch"`
	Auth            string     `json:"auth"`
	Token           string     `json:"token"` // empty keeps the saved token
	Env             []envInput `json:"env"`   // shared by every target
	Poll            bool       `json:"poll"`
	PollMinutes     int        `json:"pollMinutes"`
	Parallel        bool       `json:"parallel"` // left out: copies on one server deploy one by one
	ClearKnownHosts bool       `json:"clearKnownHosts"`
	// CopyFrom, on a new app, names the app it duplicates: what the panel never gets
	// back (the token, secret values, the deploy key) is taken from that app.
	CopyFrom string `json:"copyFrom"`
}

// targetInput is one place the app runs: a folder on a server, and how to deploy there.
type targetInput struct {
	Server     string     `json:"server"`
	Dir        string     `json:"dir"`
	Command    string     `json:"command"`
	EnvFile    string     `json:"envFile"`
	Env        []envInput `json:"env"` // added to the app's shared variables
	TimeoutMin int        `json:"timeoutMin"`
	Auto       bool       `json:"auto"`
	// PeaksWhileDeploying records peaks during deploys too.
	PeaksWhileDeploying bool `json:"peaksWhileDeploying"`
	// CheckUp is how many seconds to wait for the app to come up; 0 does not check.
	CheckUp int `json:"checkUp"`
}

// maxTargets is how many servers and folders one app can deploy to.
const maxTargets = 50

type envInput struct {
	Name   string `json:"name"`
	Value  string `json:"value"` // empty for a secret keeps its saved value
	Secret bool   `json:"secret"`
}

// checkEnv tidies and validates a list of variables from the panel.
func checkEnv(list []envInput) error {
	vars := make([]deploy.EnvVar, len(list))
	for i := range list {
		list[i].Name = strings.TrimSpace(list[i].Name)
		list[i].Value = strings.ReplaceAll(list[i].Value, "\r\n", "\n")
		vars[i] = deploy.EnvVar{Name: list[i].Name, Value: list[i].Value}
	}
	return deploy.CheckEnv(vars)
}

// applyEnv turns variables from the panel into stored ones. The panel never gets a
// secret back, so it sends it empty: that keeps the value saved under its name in old.
func applyEnv(old []store.AppEnv, list []envInput) []store.AppEnv {
	saved := map[string]string{}
	for _, e := range old {
		if e.Secret {
			saved[e.Name] = e.Value
		}
	}
	out := make([]store.AppEnv, 0, len(list))
	for _, e := range list {
		v := e.Value
		if e.Secret && v == "" {
			v = saved[e.Name]
		}
		out = append(out, store.AppEnv{Name: e.Name, Value: v, Secret: e.Secret})
	}
	return out
}

func serverName(snap *store.State, id string) string {
	if id == fleet.LocalID {
		return "this server"
	}
	if x := snap.Server(id); x != nil {
		return x.Name
	}
	return id
}

var nameBad = regexp.MustCompile(`[\x00-\x1f<>]`)

func (in *appInput) check(snap *store.State, self string) error {
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" || len(in.Name) > 64 || nameBad.MatchString(in.Name) {
		return errors.New("give the app a name of 1-64 characters")
	}
	in.Repo = strings.TrimSpace(in.Repo)
	rem, err := deploy.ParseRemote(in.Repo)
	if err != nil {
		return err
	}
	in.Branch = strings.TrimSpace(in.Branch)
	if in.Branch == "" {
		in.Branch = "master"
	}
	if !deploy.ValidBranch(in.Branch) {
		return fmt.Errorf("%q is not a valid branch name", in.Branch)
	}
	if err := deploy.CheckAccess(rem, in.Auth); err != nil {
		return err
	}
	in.Token = strings.TrimSpace(in.Token)
	if len(in.Token) > 1024 || strings.ContainsAny(in.Token, " \t\r\n") {
		return errors.New("the token is not valid")
	}
	if err := checkEnv(in.Env); err != nil {
		return err
	}
	if in.PollMinutes == 0 {
		in.PollMinutes = 2
	}
	if in.PollMinutes < 1 || in.PollMinutes > 1440 {
		return errors.New("check for new commits every 1 to 1440 minutes")
	}
	return nil
}

// apply copies the input onto a. Its targets are changed on their own (see targetInput).
func (in *appInput) apply(a *store.App) error {
	// A saved token is for the git host it was entered for: another host needs a new one.
	if a.Repo != "" && !sameGitHost(a.Repo, in.Repo) {
		a.Token = ""
	}
	a.Name, a.Repo, a.Branch, a.Auth = in.Name, in.Repo, in.Branch, in.Auth
	a.Poll, a.PollMinutes, a.Parallel = in.Poll, in.PollMinutes, in.Parallel
	a.Env = applyEnv(a.Env, in.Env)
	// What one deploy gets, the shared variables and a target's own together, must fit.
	for i := range a.Targets {
		if err := checkMerged(a, &a.Targets[i]); err != nil {
			return err
		}
	}
	if in.Token != "" {
		a.Token = in.Token
	}
	if a.Auth != "token" {
		a.Token = ""
	} else if a.Token == "" {
		return errors.New("paste an access token that can read the repository")
	}
	if a.Auth == "key" && a.KeyPriv == "" {
		priv, pub, err := deploy.NewDeployKey("mg-server-gate " + a.Name)
		if err != nil {
			return err
		}
		a.KeyPriv, a.KeyPub = priv, pub
	}
	if in.ClearKnownHosts {
		a.KnownHosts = ""
	}
	a.Updated = time.Now()
	return nil
}

func checkMerged(a *store.App, t *store.AppTarget) error {
	if err := deploy.CheckEnv(deploy.EnvFor(a, t)); err != nil {
		return fmt.Errorf("the shared variables with those of %s: %w", t.Dir, err)
	}
	return nil
}

// check tidies and validates a target of the app appID; self is the target's own ID
// when it is changed, "" when it is added.
func (in *targetInput) check(snap *store.State, appID, self string) error {
	if in.Server != fleet.LocalID && snap.Server(in.Server) == nil {
		return errors.New("choose a server")
	}
	in.Dir = strings.TrimSpace(in.Dir)
	if err := deploy.CheckDir(in.Dir); err != nil {
		return err
	}
	in.Command = strings.TrimSpace(strings.ReplaceAll(in.Command, "\r\n", "\n"))
	if in.Command == "" {
		in.Command = deploy.DefaultCommand
	}
	if len(in.Command) > 16<<10 {
		return errors.New("the deploy command can be at most 16 KB")
	}
	in.EnvFile = strings.ReplaceAll(in.EnvFile, "\r\n", "\n")
	if len(in.EnvFile) > 64<<10 {
		return errors.New("the .env file can be at most 64 KB")
	}
	if err := checkEnv(in.Env); err != nil {
		return err
	}
	if in.TimeoutMin == 0 {
		in.TimeoutMin = deploy.DefaultTimeout
	}
	if in.TimeoutMin < 1 || in.TimeoutMin > deploy.MaxTimeout {
		return fmt.Errorf("the time limit must be 1 to %d minutes", deploy.MaxTimeout)
	}
	if err := deploy.CheckUpLimit(in.CheckUp, in.TimeoutMin); err != nil {
		return err
	}
	// One folder of one server holds one checkout: two targets there, of this app or
	// another, would overwrite each other. The same server in another folder is fine.
	for _, o := range snap.Apps {
		for _, t := range o.Targets {
			if t.ID == self || t.Server != in.Server || t.Dir != in.Dir {
				continue
			}
			if o.ID == appID {
				return fmt.Errorf("this app is already deployed to %s on %s: choose another folder", in.Dir, serverName(snap, in.Server))
			}
			return fmt.Errorf("the app %s already lives in %s on %s: choose another folder", o.Name, in.Dir, serverName(snap, in.Server))
		}
	}
	return nil
}

// apply copies the input onto t, keeping what it already deployed.
func (in *targetInput) apply(a *store.App, t *store.AppTarget) error {
	t.Server, t.Dir, t.Command, t.EnvFile = in.Server, in.Dir, in.Command, in.EnvFile
	t.TimeoutMin, t.Auto = in.TimeoutMin, in.Auto
	t.PeaksWhileDeploying = in.PeaksWhileDeploying
	t.CheckUp = in.CheckUp
	t.Env = applyEnv(t.Env, in.Env)
	return checkMerged(a, t)
}

func newAppID() string {
	const letters = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := []byte(strings.ToLower(auth.RandomToken(16)))
	for i := range b {
		b[i] = letters[int(b[i])%len(letters)]
	}
	return string(b[:12])
}

func (s *Server) checkLater(id string) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_, _ = s.apps.Check(ctx, id)
	}()
}

func (s *Server) postApp(w http.ResponseWriter, r *http.Request, u store.User) {
	var in appInput
	if err := readJSON(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	a := store.App{ID: newAppID(), WebhookSecret: auth.RandomToken(32), Created: time.Now()}
	if err := s.st.Update(func(st *store.State) error {
		if err := in.check(st, ""); err != nil {
			return err
		}
		if in.CopyFrom != "" {
			src := st.App(in.CopyFrom)
			if src == nil {
				return errors.New("the app to copy no longer exists")
			}
			seedCopy(&a, src, in.Repo)
		}
		if len(st.Apps) >= 500 {
			return errors.New("at most 500 apps")
		}
		if err := in.apply(&a); err != nil {
			return err
		}
		st.Apps = append(st.Apps, a)
		return nil
	}); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	log.Printf("deploy: %s added the app %s (%s)", u.Name, a.Name, a.Repo)
	s.checkLater(a.ID)
	snap := s.st.Snapshot()
	writeJSON(w, http.StatusCreated, s.appView(&snap, *snap.App(a.ID)))
}

// sameGitHost reports whether two repository URLs name the same host and port.
func sameGitHost(a, b string) bool {
	x, err1 := deploy.ParseRemote(a)
	y, err2 := deploy.ParseRemote(b)
	return err1 == nil && err2 == nil && x.Host == y.Host && x.Port == y.Port
}

// seedCopy gives a new app the saved secrets of src, so that apply keeps those the
// panel sent back empty. Deploy history, the webhook secret and the targets are not
// copied: a copy in the same folders would overwrite the original. The deploy key is
// kept only for the same repository: a git host takes a key only once. The token goes
// only to the git host it was saved for.
func seedCopy(a, src *store.App, repo string) {
	if sameGitHost(src.Repo, repo) {
		a.Token = src.Token
	}
	a.Env = slices.Clone(src.Env)
	if src.Repo == repo {
		a.KeyPriv, a.KeyPub, a.KnownHosts = src.KeyPriv, src.KeyPub, src.KnownHosts
	}
}

func (s *Server) putApp(w http.ResponseWriter, r *http.Request, u store.User) {
	id := r.PathValue("id")
	var in appInput
	if err := readJSON(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.st.Update(func(st *store.State) error {
		a := st.App(id)
		if a == nil {
			return errors.New("app not found")
		}
		if err := in.check(st, id); err != nil {
			return err
		}
		repoChanged := a.Repo != in.Repo || a.Branch != in.Branch
		if err := in.apply(a); err != nil {
			return err
		}
		if repoChanged {
			a.Head, a.HeadSeen, a.PollError = "", time.Time{}, ""
		}
		return nil
	}); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	log.Printf("deploy: %s changed the app %s", u.Name, in.Name)
	s.checkLater(id)
	snap := s.st.Snapshot()
	writeJSON(w, http.StatusOK, s.appView(&snap, *snap.App(id)))
}

func (s *Server) deleteApp(w http.ResponseWriter, r *http.Request, u store.User) {
	id := r.PathValue("id")
	var gone store.App
	if err := s.st.Update(func(st *store.State) error {
		a := st.App(id)
		if a == nil {
			return errors.New("app not found")
		}
		gone = *a
		st.Apps = slices.DeleteFunc(st.Apps, func(x store.App) bool { return x.ID == id })
		return nil
	}); err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	s.apps.Forget(id, goneTargets(gone.Targets), true)
	log.Printf("deploy: %s removed the app %s", u.Name, gone.Name)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func goneTargets(list []store.AppTarget) []deploy.Gone {
	out := make([]deploy.Gone, len(list))
	for i, t := range list {
		out[i] = deploy.Gone{ID: t.ID, Server: t.Server}
	}
	return out
}

// ---- the app's targets: one folder on one server each ---------------------------------

func (s *Server) postAppTarget(w http.ResponseWriter, r *http.Request, u store.User) {
	id := r.PathValue("id")
	var in targetInput
	if err := readJSON(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	var name string
	if err := s.st.Update(func(st *store.State) error {
		a := st.App(id)
		if a == nil {
			return errors.New("app not found")
		}
		if len(a.Targets) >= maxTargets {
			return fmt.Errorf("an app can deploy to at most %d servers and folders", maxTargets)
		}
		if err := in.check(st, id, ""); err != nil {
			return err
		}
		t := store.AppTarget{ID: st.NewTargetID()}
		if err := in.apply(a, &t); err != nil {
			return err
		}
		a.Targets = append(a.Targets, t)
		a.Updated, name = time.Now(), a.Name
		return nil
	}); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	snap := s.st.Snapshot()
	log.Printf("deploy: %s added %s on %s to the app %s", u.Name, in.Dir, serverName(&snap, in.Server), name)
	writeJSON(w, http.StatusCreated, s.appView(&snap, *snap.App(id)))
}

func (s *Server) putAppTarget(w http.ResponseWriter, r *http.Request, u store.User) {
	id, tid := r.PathValue("id"), r.PathValue("target")
	var in targetInput
	if err := readJSON(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	var moved *deploy.Gone // the target left its server: its runs there are forgotten
	var name string
	if err := s.st.Update(func(st *store.State) error {
		a := st.App(id)
		if a == nil {
			return errors.New("app not found")
		}
		t := a.Target(tid)
		if t == nil {
			return errors.New("this server is no longer part of the app")
		}
		if err := in.check(st, id, tid); err != nil {
			return err
		}
		if t.Server != in.Server {
			if t.Last != nil && !deploy.Finished(t.Last.State) {
				return errors.New("wait for the running deploy to end before moving it to another server")
			}
			moved = &deploy.Gone{ID: t.ID, Server: t.Server}
			t.Deployed, t.At, t.Last = "", time.Time{}, nil
		}
		if err := in.apply(a, t); err != nil {
			return err
		}
		a.Updated, name = time.Now(), a.Name
		return nil
	}); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if moved != nil {
		s.apps.Forget(id, []deploy.Gone{*moved}, false)
	}
	snap := s.st.Snapshot()
	log.Printf("deploy: %s changed %s on %s of the app %s", u.Name, in.Dir, serverName(&snap, in.Server), name)
	writeJSON(w, http.StatusOK, s.appView(&snap, *snap.App(id)))
}

func (s *Server) deleteAppTarget(w http.ResponseWriter, r *http.Request, u store.User) {
	id, tid := r.PathValue("id"), r.PathValue("target")
	var gone store.AppTarget
	var name string
	if err := s.st.Update(func(st *store.State) error {
		a := st.App(id)
		if a == nil {
			return errors.New("app not found")
		}
		t := a.Target(tid)
		if t == nil {
			return errors.New("this server is no longer part of the app")
		}
		gone, name = *t, a.Name
		a.Targets = slices.DeleteFunc(a.Targets, func(x store.AppTarget) bool { return x.ID == tid })
		a.Updated = time.Now()
		return nil
	}); err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	s.apps.Forget(id, goneTargets([]store.AppTarget{gone}), false)
	snap := s.st.Snapshot()
	log.Printf("deploy: %s removed %s on %s from the app %s", u.Name, gone.Dir, serverName(&snap, gone.Server), name)
	writeJSON(w, http.StatusOK, s.appView(&snap, *snap.App(id)))
}

// postAppKey replaces the deploy key: the old one stops working once removed from the repository.
func (s *Server) postAppKey(w http.ResponseWriter, r *http.Request, u store.User) {
	id := r.PathValue("id")
	if err := s.st.Update(func(st *store.State) error {
		a := st.App(id)
		if a == nil {
			return errors.New("app not found")
		}
		if a.Auth != "key" {
			return errors.New("this app does not use a deploy key")
		}
		priv, pub, err := deploy.NewDeployKey("mg-server-gate " + a.Name)
		if err != nil {
			return err
		}
		a.KeyPriv, a.KeyPub, a.Updated = priv, pub, time.Now()
		return nil
	}); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	log.Printf("deploy: %s made a new deploy key for app %s", u.Name, id)
	snap := s.st.Snapshot()
	writeJSON(w, http.StatusOK, s.appView(&snap, *snap.App(id)))
}

func (s *Server) postAppSecret(w http.ResponseWriter, r *http.Request, u store.User) {
	id := r.PathValue("id")
	if err := s.st.Update(func(st *store.State) error {
		a := st.App(id)
		if a == nil {
			return errors.New("app not found")
		}
		a.WebhookSecret, a.Updated = auth.RandomToken(32), time.Now()
		return nil
	}); err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	log.Printf("deploy: %s made a new webhook secret for app %s", u.Name, id)
	snap := s.st.Snapshot()
	writeJSON(w, http.StatusOK, s.appView(&snap, *snap.App(id)))
}

// postAppAuto turns the app's auto-deploy on or off, for all of its targets at once.
// Each target keeps its own setting, which applies again once it is back on.
func (s *Server) postAppAuto(w http.ResponseWriter, r *http.Request, u store.User) {
	id := r.PathValue("id")
	var in struct {
		On *bool `json:"on"`
	}
	if err := readJSON(r, &in); err != nil || in.On == nil {
		writeErr(w, http.StatusBadRequest, `send {"on": true} or {"on": false}`)
		return
	}
	name := ""
	if err := s.st.Update(func(st *store.State) error {
		a := st.App(id)
		if a == nil {
			return errors.New("app not found")
		}
		a.AutoPaused, a.Updated, name = !*in.On, time.Now(), a.Name
		return nil
	}); err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	state := "off"
	if *in.On {
		state = "on"
	}
	log.Printf("deploy: %s turned auto-deploy %s for app %s", u.Name, state, name)
	snap := s.st.Snapshot()
	writeJSON(w, http.StatusOK, s.appView(&snap, *snap.App(id)))
}

func (s *Server) postAppCheck(w http.ResponseWriter, r *http.Request, _ store.User) {
	head, err := s.apps.Check(r.Context(), r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "head": head})
}

// getAppCommits lists the newest commits of the app's branch, read from the repository.
func (s *Server) getAppCommits(w http.ResponseWriter, r *http.Request, _ store.User) {
	list, err := s.apps.AppCommits(r.Context(), r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"commits": []deploy.Commit{}, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"commits": list})
}

var commitRe = regexp.MustCompile(`^[0-9a-f]{7,64}$`)

func (s *Server) postAppDeploy(w http.ResponseWriter, r *http.Request, u store.User) {
	var in struct {
		Targets []string `json:"targets"` // empty: all of them
		Servers []string `json:"servers"` // before targets: every target on these servers
		Commit  string   `json:"commit"`
	}
	if err := readJSON(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(in.Targets) == 0 && len(in.Servers) > 0 {
		snap := s.st.Snapshot()
		if a := snap.App(r.PathValue("id")); a != nil {
			for _, t := range a.Targets {
				if slices.Contains(in.Servers, t.Server) {
					in.Targets = append(in.Targets, t.ID)
				}
			}
		}
		if len(in.Targets) == 0 {
			writeErr(w, http.StatusBadRequest, "the app does not deploy to these servers")
			return
		}
	}
	in.Commit = strings.ToLower(strings.TrimSpace(in.Commit))
	trigger := "manual"
	if in.Commit != "" {
		if !commitRe.MatchString(in.Commit) {
			writeErr(w, http.StatusBadRequest, "give a commit as its hex hash")
			return
		}
		trigger = "redeploy"
	}
	n, err := s.apps.Deploy(r.PathValue("id"), in.Targets, in.Commit, trigger, u.Name)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"servers": n})
}

func (s *Server) postAppCancel(w http.ResponseWriter, r *http.Request, _ store.User) {
	var in struct {
		Target string `json:"target"`
		Server string `json:"server"` // before targets: the app's only target on this server
	}
	if err := readJSON(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if in.Target == "" && in.Server != "" {
		snap := s.st.Snapshot()
		if a := snap.App(r.PathValue("id")); a != nil {
			for _, t := range a.Targets {
				if t.Server == in.Server && t.Last != nil && !deploy.Finished(t.Last.State) {
					in.Target = t.ID
					break
				}
			}
		}
	}
	if err := s.apps.Cancel(r.Context(), r.PathValue("id"), in.Target); err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// postHook receives push events from GitHub, GitLab, Gitea or Forgejo. It needs no
// sign-in and is open past the IP allowlist: the app's secret signs every delivery.
func (s *Server) postHook(w http.ResponseWriter, r *http.Request) {
	// Anyone may call it, so an address that keeps failing an app's signature is
	// refused for a while before its body is even read. Counted per app: git hosts
	// send everyone's webhooks from shared addresses, and a stranger's misconfigured
	// hook must not block this app's real ones.
	key := s.clientIP(r).String() + "|" + r.PathValue("id")
	if !s.hooks.Allowed(key) {
		writeErr(w, http.StatusTooManyRequests, "too many unsigned or wrongly signed webhooks, try again in 15 minutes")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxHookBody+1))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "cannot read the body")
		return
	}
	if len(body) > maxHookBody {
		writeErr(w, http.StatusRequestEntityTooLarge, "the webhook body is larger than 5 MB")
		return
	}
	status, msg := s.apps.Webhook(r.PathValue("id"), r.Header, body)
	if status == http.StatusUnauthorized {
		s.hooks.Fail(key)
	}
	writeJSON(w, status, map[string]string{"message": msg})
}

// maxHookBody is the largest webhook accepted. Push events list at most 20 commits, so
// real ones are far smaller.
const maxHookBody = 5 << 20
