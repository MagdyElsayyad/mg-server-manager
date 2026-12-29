package node

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"servergate/internal/docker"
	"servergate/internal/httpx"
	"servergate/internal/pm2"
)

// getMemory shows what the host's memory holds right now, by container and program.
func (s *Node) getMemory(w http.ResponseWriter, r *http.Request) {
	httpx.WriteJSON(w, http.StatusOK, s.col.Memory(s.selfID))
}

// postMemoryLimit changes a running container's memory limit. Docker keeps it until the
// container is created again, by docker compose for example.
func (s *Node) postMemoryLimit(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validID(w, id) {
		return
	}
	var in struct {
		Memory int64 `json:"memory"`
	}
	if err := httpx.ReadJSON(r, &in); err != nil {
		httpx.WriteErr(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	c, err := s.dc.Inspect(ctx, id)
	if err != nil {
		httpx.WriteFail(w, err)
		return
	}
	if !c.State.Running {
		httpx.WriteErr(w, http.StatusBadRequest, "start the container before setting its limit")
		return
	}
	st, err := s.dc.Stats(ctx, c.ID)
	if err != nil {
		httpx.WriteFail(w, err)
		return
	}
	if msg := checkLimit(in.Memory, int64(st.MemUsed()), int64(s.col.Latest().MemTotal)); msg != "" {
		httpx.WriteErr(w, http.StatusBadRequest, msg)
		return
	}
	if err := s.dc.SetMemory(ctx, c.ID, in.Memory, swapLimit(c, in.Memory)); err != nil {
		httpx.WriteFail(w, err)
		return
	}
	s.col.SetMemLimit(strings.TrimPrefix(c.Name, "/"), uint64(in.Memory))
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

const mib = 1 << 20

// checkLimit refuses a limit the container would be killed for at once.
func checkLimit(limit, used, total int64) string {
	switch {
	case limit < 16*mib:
		return "the limit must be at least 16 MB"
	case limit < used+used/10:
		return fmt.Sprintf("the container uses %d MB now: give it at least %d MB, or Docker would kill it", used/mib, (used+used/10)/mib+1)
	case total > 0 && limit > total:
		return "the limit is more than the server has"
	}
	return ""
}

// swapLimit keeps the container's swap rule under a new memory limit: none allowed, no
// limit, or Docker's default of as much swap as memory.
func swapLimit(c *docker.ContainerJSON, limit int64) int64 {
	switch h := c.HostConfig; {
	case h.MemorySwap == -1:
		return -1
	case h.Memory > 0 && h.MemorySwap == h.Memory:
		return limit
	}
	return 2 * limit
}

// ---- PM2 ----------------------------------------------------------------------------

// One helper container at a time, whatever the number of open pages and clicks.
type pm2State struct{ mu sync.Mutex }

func (s *Node) callPM2(ctx context.Context, d pm2.Daemon, rq pm2.Request) ([]pm2.App, error) {
	s.pm2.mu.Lock()
	defer s.pm2.mu.Unlock()
	self, err := s.dc.Inspect(ctx, s.selfID)
	if err != nil {
		return nil, fmt.Errorf("cannot find this container in Docker: %v", err)
	}
	return pm2.Call(ctx, s.dc, self.Image, d, rq)
}

// getPM2 lists the apps of every PM2 daemon on the host. One that does not answer has an
// error instead.
func (s *Node) getPM2(w http.ResponseWriter, r *http.Request) {
	type view struct {
		pm2.Daemon
		Apps  []pm2.App `json:"apps"`
		Error string    `json:"error,omitempty"`
	}
	out := []view{}
	for _, d := range s.col.PM2Daemons() {
		v := view{Daemon: d, Apps: []pm2.App{}}
		if apps, err := s.callPM2(r.Context(), d, pm2.Request{Action: "list"}); err != nil {
			v.Error = err.Error()
		} else if apps != nil {
			v.Apps = apps
		}
		out = append(out, v)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"daemons": out})
}

func (s *Node) postPM2(w http.ResponseWriter, r *http.Request) {
	pid, err1 := strconv.Atoi(r.PathValue("daemon"))
	id, err2 := strconv.Atoi(r.PathValue("id"))
	action := r.PathValue("action")
	var in struct {
		Name string `json:"name"`
	}
	if err := httpx.ReadJSON(r, &in); err != nil || err1 != nil || err2 != nil || in.Name == "" {
		httpx.WriteErr(w, http.StatusBadRequest, "give the app's id and name")
		return
	}
	switch action {
	case "restart", "stop", "start", "delete":
	default:
		httpx.WriteErr(w, http.StatusBadRequest, "action must be restart, stop, start or delete")
		return
	}
	for _, d := range s.col.PM2Daemons() {
		if d.PID != pid {
			continue
		}
		if _, err := s.callPM2(r.Context(), d, pm2.Request{Action: action, ID: id, Name: in.Name}); err != nil {
			httpx.WriteFail(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	httpx.WriteErr(w, http.StatusNotFound, "this PM2 is no longer running: refresh the page")
}
