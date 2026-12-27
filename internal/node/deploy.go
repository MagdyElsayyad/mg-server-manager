package node

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"

	"servergate/internal/deploy"
	"servergate/internal/httpx"
)

// Deploys on this server. Only the core starts them (it holds the apps and their
// credentials); the panel reads their state and logs through the core.

var appIDRe = regexp.MustCompile(`^[a-z0-9]{4,32}$`)

// hostSocket is where this container's Docker socket comes from on the host.
func (s *Node) hostSocket(ctx context.Context) (string, error) {
	self, err := s.dc.Inspect(ctx, s.selfID)
	if err != nil {
		return "", fmt.Errorf("cannot find this container in Docker: %v", err)
	}
	for _, m := range self.Mounts {
		if m.Destination == s.cfg.DockerSocket {
			return m.Source, nil
		}
	}
	return "", fmt.Errorf("cannot find where %s comes from on the host", s.cfg.DockerSocket)
}

func (s *Node) postDeploy(w http.ResponseWriter, r *http.Request) {
	var sp deploy.Spec
	if err := httpx.ReadJSON(r, &sp); err != nil {
		httpx.WriteErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if sp.User == "" {
		sp.User = user(r)
	}
	run, err := s.runs.Start(r.Context(), sp)
	var busy *deploy.BusyError
	switch {
	case errors.As(err, &busy):
		httpx.WriteJSON(w, http.StatusConflict, map[string]any{"error": err.Error(), "run": busy.Run})
	case err != nil:
		log.Printf("deploy: %s: %v", sp.Name, err)
		httpx.WriteFail(w, err)
	default:
		httpx.WriteJSON(w, http.StatusAccepted, run)
	}
}

func (s *Node) getDeploys(w http.ResponseWriter, r *http.Request) {
	app := r.URL.Query().Get("app")
	if !appIDRe.MatchString(app) {
		httpx.WriteErr(w, http.StatusBadRequest, "give ?app=<id>")
		return
	}
	target, ok := targetParam(w, r)
	if !ok {
		return
	}
	list, err := s.runs.List(r.Context(), app, target, r.URL.Query().Get("legacy") == "0")
	if err != nil {
		httpx.WriteFail(w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, list)
}

// targetParam reads the optional ?target=<id>: one folder of the app on this server.
func targetParam(w http.ResponseWriter, r *http.Request) (string, bool) {
	t := r.URL.Query().Get("target")
	if t != "" && !appIDRe.MatchString(t) {
		httpx.WriteErr(w, http.StatusBadRequest, "invalid target id")
		return "", false
	}
	return t, true
}

func (s *Node) deployErr(w http.ResponseWriter, err error) {
	if errors.Is(err, deploy.ErrNotFound) {
		httpx.WriteErr(w, http.StatusNotFound, err.Error())
		return
	}
	httpx.WriteFail(w, err)
}

func (s *Node) getDeploy(w http.ResponseWriter, r *http.Request) {
	run, err := s.runs.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		s.deployErr(w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, run)
}

func (s *Node) getDeployLogs(w http.ResponseWriter, r *http.Request) {
	cid, err := s.runs.ContainerID(r.Context(), r.PathValue("id"))
	if err != nil {
		s.deployErr(w, err)
		return
	}
	s.streamLogs(w, r, cid)
}

func (s *Node) postDeployCancel(w http.ResponseWriter, r *http.Request) {
	if err := s.runs.Cancel(r.Context(), r.PathValue("id")); err != nil {
		if errors.Is(err, deploy.ErrNotFound) {
			s.deployErr(w, err)
			return
		}
		httpx.WriteErr(w, http.StatusConflict, err.Error())
		return
	}
	log.Printf("deploy: %s canceled run %s", user(r), r.PathValue("id"))
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// deleteDeploys forgets an app's runs on this server (one target's with ?target=).
// Its files stay on the host.
func (s *Node) deleteDeploys(w http.ResponseWriter, r *http.Request) {
	app := r.URL.Query().Get("app")
	if !appIDRe.MatchString(app) {
		httpx.WriteErr(w, http.StatusBadRequest, "give ?app=<id>")
		return
	}
	target, ok := targetParam(w, r)
	if !ok {
		return
	}
	if err := s.runs.Remove(r.Context(), app, target); err != nil {
		httpx.WriteFail(w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}
