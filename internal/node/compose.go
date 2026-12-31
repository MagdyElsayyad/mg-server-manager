package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"servergate/internal/compose"
	"servergate/internal/docker"
	"servergate/internal/httpx"
)

// The compose files of this server's projects: see them, change one, start it again. The
// work is in package compose; here are the routes and which projects are left alone.
// Docker's own errors are never passed on as a 404: the panel takes that for an agent
// without these routes.

// composeTimeout is for a whole request, with the helper container a closed folder needs and
// the wait for another request's, so that nobody waits long for a Docker that is stuck.
var composeTimeout = 25 * time.Second

type composeState struct {
	once sync.Once
	jobs *compose.Runner
	read chan struct{} // one helper container at a time
}

func (s *Node) composeJobs() *compose.Runner {
	s.comp.once.Do(func() {
		s.comp.jobs = compose.NewRunner(s.bg, s.dc, s.cfg.RunnerImage, s.hostSocket)
		s.comp.read = make(chan struct{}, 1)
	})
	return s.comp.jobs
}

// composeRoute gives a request its time limit.
func (s *Node) composeRoute(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.composeJobs()
		ctx, cancel := context.WithTimeout(r.Context(), composeTimeout)
		defer cancel()
		h(w, r.WithContext(ctx))
	}
}

// composeErr answers for a Docker that failed or did not answer in time.
func composeErr(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(r.Context().Err(), context.DeadlineExceeded) {
		httpx.WriteErr(w, http.StatusGatewayTimeout, "Docker on this server took too long to answer: try again in a moment")
		return
	}
	httpx.WriteErr(w, http.StatusBadGateway, err.Error())
}

type composeView struct {
	Project string `json:"project"`
	Dir     string `json:"dir"`
	*compose.Info
	// Locked says why the file cannot be changed or applied from here, "" when it can.
	Locked string       `json:"locked,omitempty"`
	Job    *compose.Job `json:"job,omitempty"` // the latest one the gate remembers

	src compose.Source
}

// composeProject reads a project's files and decides whether they may be changed. It
// answers the request itself when it cannot.
func (s *Node) composeProject(w http.ResponseWriter, r *http.Request) (*composeView, bool) {
	name := r.PathValue("project")
	if !compose.ValidProject(name) {
		httpx.WriteErr(w, http.StatusBadRequest, "invalid compose project name")
		return nil, false
	}
	ctx := r.Context()
	list, err := s.dc.ContainersWithLabel(ctx, "com.docker.compose.project", name)
	if err != nil {
		composeErr(w, r, err)
		return nil, false
	}
	src, err := compose.Find(list)
	if errors.Is(err, compose.ErrNoProject) {
		// "gone" tells this 404 from the one of an agent that has no such route.
		httpx.WriteJSON(w, http.StatusNotFound, map[string]any{"error": err.Error(), "gone": true})
		return nil, false
	}
	if err != nil {
		httpx.WriteErr(w, http.StatusUnprocessableEntity, err.Error())
		return nil, false
	}
	v := &composeView{Project: name, Dir: src.Dir, src: src}
	select {
	case s.comp.read <- struct{}{}:
		v.Info, err = compose.ReadHost(ctx, s.dc, s.cfg.HostRoot, s.composeOwnImage, src)
		<-s.comp.read
	case <-ctx.Done():
		err = ctx.Err()
	}
	if err != nil {
		composeErr(w, r, err)
		return nil, false
	}
	if v.Locked = s.composeOwn(ctx, name, src.Dir, v.Real); v.Locked == "" {
		v.Locked = compose.Locked(src, v.Info)
	}
	return v, true
}

func (s *Node) composeOwnImage(ctx context.Context) (string, error) {
	self, err := s.dc.Inspect(ctx, s.selfID)
	if err != nil {
		return "", fmt.Errorf("cannot find this container in Docker: %v", err)
	}
	return self.Image, nil
}

// composeOwn refuses the projects the panel itself depends on: this container's and its
// nginx's, also when it goes by another name or its folder is a link to theirs. A mistake
// there would cut the panel off, with no way to undo it from the panel.
func (s *Node) composeOwn(ctx context.Context, project, dir, realDir string) string {
	mine := func(c *docker.ContainerJSON) bool {
		l := c.Config.Labels
		own := path.Clean(l["com.docker.compose.project.working_dir"])
		return l["com.docker.compose.project"] == project || own == dir || own == realDir
	}
	self, err := s.dc.Inspect(ctx, s.selfID)
	if err != nil {
		return "The gate cannot find its own container in Docker, so it cannot tell whether this project is its own."
	}
	if mine(self) {
		return "The gate itself runs from this project. Edit it on the server, so that a mistake cannot lock you out."
	}
	if s.cfg.NginxContainer == "" {
		return ""
	}
	ng, err := s.dc.Inspect(ctx, s.cfg.NginxContainer)
	if err != nil && !docker.IsNotFound(err) {
		return "The gate cannot look up its nginx in Docker, so it cannot tell whether this project runs it."
	}
	if err == nil && mine(ng) {
		return "The gate's nginx runs from this project. Edit it on the server, so that a mistake cannot take your domains and this panel down."
	}
	return ""
}

func (s *Node) getCompose(w http.ResponseWriter, r *http.Request) {
	v, ok := s.composeProject(w, r)
	if !ok {
		return
	}
	v.Job = s.composeJobs().Last(r.Context(), v.Project)
	httpx.WriteJSON(w, http.StatusOK, v)
}

// putCompose saves a new text of the file, or with restore puts back the last one that
// worked. With apply, and always with restore, it also runs docker compose up -d.
func (s *Node) putCompose(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Text       string `json:"text"`
		Hash       string `json:"hash"` // of the content the panel loaded
		Apply      bool   `json:"apply"`
		Restore    bool   `json:"restore"`
		AllowUnset bool   `json:"allowUnset"`
	}
	// Escaped in JSON, a text can be larger than the file it makes.
	if err := json.NewDecoder(io.LimitReader(r.Body, 4*compose.MaxFile)).Decode(&in); err != nil {
		httpx.WriteErr(w, http.StatusBadRequest, "invalid JSON body, or the file is too large")
		return
	}
	q := compose.Request{Action: compose.Save, Hash: in.Hash, AllowUnset: in.AllowUnset}
	switch {
	case in.Restore:
		q.Action = compose.Restore
	case in.Apply:
		q.Action = compose.Apply
	}
	if !in.Restore {
		q.Text = []byte(in.Text)
		switch {
		case strings.TrimSpace(in.Text) == "":
			httpx.WriteErr(w, http.StatusBadRequest, "the file is empty")
			return
		case len(in.Text) > compose.MaxFile:
			httpx.WriteErr(w, http.StatusBadRequest, fmt.Sprintf("the file can be at most %d KB", compose.MaxFile>>10))
			return
		case !utf8.ValidString(in.Text) || strings.ContainsRune(in.Text, 0):
			httpx.WriteErr(w, http.StatusBadRequest, "the file must be plain text")
			return
		case compose.Hash(q.Text) == in.Hash:
			httpx.WriteErr(w, http.StatusBadRequest, "nothing changed in the file")
			return
		}
	}
	s.startCompose(w, r, q)
}

// postComposeUp runs docker compose up -d with the file as it is.
func (s *Node) postComposeUp(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Hash       string `json:"hash"`
		AllowUnset bool   `json:"allowUnset"`
	}
	if err := httpx.ReadJSON(r, &in); err != nil {
		httpx.WriteErr(w, http.StatusBadRequest, err.Error())
		return
	}
	s.startCompose(w, r, compose.Request{Action: compose.Up, Hash: in.Hash, AllowUnset: in.AllowUnset})
}

func (s *Node) startCompose(w http.ResponseWriter, r *http.Request, q compose.Request) {
	v, ok := s.composeProject(w, r)
	if !ok {
		return
	}
	if v.Locked != "" {
		httpx.WriteErr(w, http.StatusConflict, v.Locked)
		return
	}
	if q.Hash != v.Files[0].Hash {
		httpx.WriteJSON(w, http.StatusConflict, map[string]any{"changed": true,
			"error": "the file changed on the server since you opened it: open it again to see the new version"})
		return
	}
	if q.Action == compose.Restore && !v.Undo {
		httpx.WriteErr(w, http.StatusConflict, "there is no old file to put back: the file on the server was not saved here, or it started since")
		return
	}
	q.Project, q.Source, q.User = v.Project, v.src, user(r)
	job, err := s.composeJobs().Start(r.Context(), q)
	var busy *compose.BusyError
	switch {
	case errors.As(err, &busy):
		httpx.WriteJSON(w, http.StatusConflict, map[string]any{"error": err.Error(), "job": busy.Job})
	case errors.Is(err, compose.ErrTooMany):
		httpx.WriteErr(w, http.StatusConflict, err.Error())
	case err != nil:
		composeErr(w, r, err)
	default:
		httpx.WriteJSON(w, http.StatusAccepted, job)
	}
}

func (s *Node) getComposeJob(w http.ResponseWriter, r *http.Request) {
	job, err := s.composeJobs().Get(r.Context(), r.PathValue("id"))
	if errors.Is(err, compose.ErrNoJob) {
		httpx.WriteJSON(w, http.StatusNotFound, map[string]any{"error": err.Error(), "gone": true})
		return
	}
	if err != nil {
		composeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, job)
}
