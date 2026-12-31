package server

import (
	"context"
	"errors"
	"log"
	"net/http"
	"path/filepath"
	"time"

	"servergate/internal/alerts"
	"servergate/internal/deploy"
	"servergate/internal/fleet"
	"servergate/internal/nginx"
	"servergate/internal/store"
	"servergate/internal/uptime"
)

// uptimeChecks is empty until StartUptime.
type uptimeChecks struct{ m *uptime.Manager }

// StartUptime starts the uptime checks. main calls it before the panel is served.
func (s *Server) StartUptime(ctx context.Context) {
	s.uptime.m = uptime.New(s.st, uptimeSource{s}, filepath.Join(s.cfg.DataDir, "uptime.json.gz"), s.notifyUptime)
	go s.uptime.m.Run(ctx)
}

func (s *Server) notifyUptime(ctx context.Context, server string, a store.AlertSettings, e alerts.Event) error {
	if server == fleet.LocalID {
		return alerts.Notify(ctx, a, e)
	}
	return alerts.NotifyAs(ctx, a, nodeCaller{s}.Name(server), e)
}

// uptimeSource reads which names a server serves, through its node API.
type uptimeSource struct{ s *Server }

func (u uptimeSource) call(ctx context.Context, server, path string, out any) error {
	if server != fleet.LocalID && !u.s.fleet.Status(server).Online {
		return errors.New("it is offline or not linked yet")
	}
	return nodeCaller{u.s}.Call(ctx, server, http.MethodGet, path, nil, out)
}

func (u uptimeSource) Domains(ctx context.Context, server string) ([]uptime.Name, error) {
	var in struct {
		Domains []store.Domain `json:"domains"`
	}
	if err := u.call(ctx, server, "/domains", &in); err != nil {
		return nil, err
	}
	var out []uptime.Name
	for _, d := range in.Domains {
		for _, n := range d.Names {
			// nginx serves HTTPS once there is a certificate, also while it is renewed.
			out = append(out, uptime.Name{Name: n, Primary: d.Primary(), Kind: uptime.KindDomain,
				HTTPS: d.HTTPS && !d.Cert.NotAfter.IsZero(), Enabled: d.Enabled})
		}
	}
	return out, nil
}

func (u uptimeSource) Sites(ctx context.Context, server string) ([]uptime.Name, error) {
	var in struct {
		Sites []nginx.Site `json:"sites"`
	}
	if err := u.call(ctx, server, "/nginx/sites", &in); err != nil {
		var ce *deploy.CallError
		if errors.As(err, &ce) && ce.Status == http.StatusNotFound {
			return nil, errors.New("its agent is too old to list them: update it on the Servers page")
		}
		return nil, err
	}
	var out []uptime.Name
	for _, x := range in.Sites {
		for _, n := range x.Names {
			out = append(out, uptime.Name{Name: n, Primary: x.Names[0], Kind: uptime.KindSite, HTTPS: x.HTTPS, Enabled: true})
		}
	}
	return out, nil
}

// ---- the API -------------------------------------------------------------------------

func (s *Server) uptimeOn(w http.ResponseWriter) bool {
	if s.uptime.m == nil {
		writeErr(w, http.StatusServiceUnavailable, "the uptime checks have not started yet: try again in a moment")
	}
	return s.uptime.m != nil
}

// uptimeDone answers a change with the new state, or says what was wrong with it.
func (s *Server) uptimeDone(w http.ResponseWriter, err error) {
	var in *uptime.InputError
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, s.uptime.m.Status())
	case errors.As(err, &in):
		writeErr(w, http.StatusBadRequest, in.Msg)
	case errors.Is(err, uptime.ErrNotFound):
		writeErr(w, http.StatusNotFound, err.Error())
	default:
		writeErr(w, http.StatusInternalServerError, err.Error())
	}
}

func (s *Server) getUptime(w http.ResponseWriter, r *http.Request, _ store.User) {
	if s.uptimeOn(w) {
		s.uptimeDone(w, nil)
	}
}

// getUptimeNames lists what can be watched. It asks every server, so the page calls it
// apart from the checks.
func (s *Server) getUptimeNames(w http.ResponseWriter, r *http.Request, _ store.User) {
	if !s.uptimeOn(w) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	names, unread := s.uptime.m.Candidates(ctx)
	writeJSON(w, http.StatusOK, map[string]any{"names": names, "unread": unread})
}

func (s *Server) postUptimeWatch(w http.ResponseWriter, r *http.Request, u store.User) {
	var in struct {
		Names []uptime.Pick `json:"names"`
	}
	if !s.uptimeOn(w) {
		return
	}
	if err := readJSON(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	err := s.uptime.m.Watch(ctx, in.Names)
	if err == nil {
		log.Printf("uptime: %s started checking %d names", u.Name, len(in.Names))
	}
	s.uptimeDone(w, err)
}

// uptimeInput reads a check from the request.
func (s *Server) uptimeInput(w http.ResponseWriter, r *http.Request) (in uptime.Input, ok bool) {
	if !s.uptimeOn(w) {
		return in, false
	}
	if err := readJSON(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return in, false
	}
	return in, true
}

func (s *Server) postUptimeCheck(w http.ResponseWriter, r *http.Request, u store.User) {
	if in, ok := s.uptimeInput(w, r); ok {
		err := s.uptime.m.Add(in)
		if err == nil {
			log.Printf("uptime: %s added an address", u.Name)
		}
		s.uptimeDone(w, err)
	}
}

func (s *Server) putUptimeCheck(w http.ResponseWriter, r *http.Request, _ store.User) {
	if in, ok := s.uptimeInput(w, r); ok {
		s.uptimeDone(w, s.uptime.m.Edit(r.PathValue("id"), in))
	}
}

func (s *Server) deleteUptimeCheck(w http.ResponseWriter, r *http.Request, u store.User) {
	if !s.uptimeOn(w) {
		return
	}
	err := s.uptime.m.Remove(r.PathValue("id"))
	if err == nil {
		log.Printf("uptime: %s removed a check", u.Name)
	}
	s.uptimeDone(w, err)
}
