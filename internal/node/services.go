package node

import (
	"errors"
	"net/http"
	"regexp"
	"slices"

	"servergate/internal/httpx"
	"servergate/internal/metrics"
	"servergate/internal/store"
)

const maxShownServices = 100

// A unit's name, as systemd allows it.
var unitName = regexp.MustCompile(`^[A-Za-z0-9:_.@\\-]{1,200}$`)

// getServices lists the host's system services and which of them were picked to show.
func (s *Node) getServices(w http.ResponseWriter, r *http.Request) {
	shown := s.st.Snapshot().Services
	if shown == nil {
		shown = []string{}
	}
	list, err := s.col.Services(shown)
	if errors.Is(err, metrics.ErrNoCgroups) {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"shown": shown, "services": []metrics.Service{}, "problem": err.Error()})
		return
	}
	if err != nil {
		httpx.WriteFail(w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"shown": shown, "services": list})
}

// putServices saves which services to show. It changes nothing about the services.
func (s *Node) putServices(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Shown []string `json:"shown"`
	}
	if err := httpx.ReadJSON(r, &in); err != nil {
		httpx.WriteErr(w, http.StatusBadRequest, err.Error())
		return
	}
	slices.Sort(in.Shown)
	in.Shown = slices.Compact(in.Shown)
	if len(in.Shown) > maxShownServices {
		httpx.WriteErr(w, http.StatusBadRequest, "show at most 100 services")
		return
	}
	for _, name := range in.Shown {
		if !unitName.MatchString(name) {
			httpx.WriteErr(w, http.StatusBadRequest, "that is not a service's name")
			return
		}
	}
	if len(in.Shown) == 0 {
		in.Shown = nil
	}
	if err := s.st.Update(func(st *store.State) error { st.Services = in.Shown; return nil }); err != nil {
		httpx.WriteFail(w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}
