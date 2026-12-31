package node

import (
	"context"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"servergate/internal/docker"
	"servergate/internal/httpx"
	"servergate/internal/metrics"
)

var idRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)

func validID(w http.ResponseWriter, id string) bool {
	if !idRe.MatchString(id) {
		httpx.WriteErr(w, http.StatusBadRequest, "invalid container id")
		return false
	}
	return true
}

func parseRange(r *http.Request, def, maxD time.Duration) time.Duration {
	d, err := time.ParseDuration(r.URL.Query().Get("range"))
	if err != nil || d <= 0 {
		d = def
	}
	if d > maxD {
		d = maxD
	}
	return d
}

func (s *Node) isSelf(id, name string) bool {
	return s.selfID != "" && (strings.HasPrefix(id, s.selfID) || name == s.selfID)
}

type containerView struct {
	ID       string        `json:"id"`
	Name     string        `json:"name"`
	Image    string        `json:"image"`
	State    string        `json:"state"`
	Status   string        `json:"status"`
	Health   string        `json:"health,omitempty"`
	Created  int64         `json:"created"`
	Project  string        `json:"project,omitempty"`
	Service  string        `json:"service,omitempty"`
	Ports    []docker.Port `json:"ports"`
	Networks []string      `json:"networks"`
	CPU      *float64      `json:"cpu,omitempty"`
	Mem      uint64        `json:"mem,omitempty"`
	MemLimit uint64        `json:"memLimit,omitempty"`
	NetRx    float64       `json:"netRx,omitempty"`
	NetTx    float64       `json:"netTx,omitempty"`
	Self     bool          `json:"self,omitempty"`
	Nginx    bool          `json:"nginx,omitempty"`
	Domains  []string      `json:"domains,omitempty"`
}

func health(status string) string {
	for _, h := range []string{"unhealthy", "healthy", "health: starting"} {
		if strings.Contains(status, "("+h+")") {
			return strings.TrimPrefix(h, "health: ")
		}
	}
	return ""
}

func (s *Node) views(list []docker.Container, stats map[string]metrics.CtrSample) []containerView {
	byTarget := map[string][]string{}
	for _, d := range s.st.Snapshot().Domains {
		if d.TargetKind == "container" {
			byTarget[d.TargetHost] = append(byTarget[d.TargetHost], d.Primary())
		}
	}
	out := make([]containerView, 0, len(list))
	for _, c := range list {
		if c.ShortLived() {
			continue // deploy runners are shown with their app, under Apps
		}
		v := containerView{ID: c.ID, Name: c.Name(), Image: c.Image, State: c.State, Status: c.Status,
			Health: health(c.Status), Created: c.Created, Project: c.Labels["com.docker.compose.project"],
			Service: c.Labels["com.docker.compose.service"], Ports: dedupePorts(c.Ports),
			Self: s.isSelf(c.ID, c.Name()), Nginx: c.Name() == s.cfg.NginxContainer}
		for n := range c.NetworkSettings.Networks {
			v.Networks = append(v.Networks, n)
		}
		sort.Strings(v.Networks)
		if st, ok := stats[v.Name]; ok && c.State == "running" {
			cpu := st.CPU
			v.CPU, v.Mem, v.MemLimit, v.NetRx, v.NetTx = &cpu, st.Mem, st.MemLimit, st.NetRx, st.NetTx
		}
		v.Domains = byTarget[v.Name]
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Project != out[j].Project {
			return out[i].Project < out[j].Project
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// dedupePorts drops the IPv6 duplicate Docker reports for every published port.
func dedupePorts(ps []docker.Port) []docker.Port {
	seen := map[string]bool{}
	out := []docker.Port{}
	for _, p := range ps {
		k := strconv.Itoa(p.PrivatePort) + "/" + p.Type + ":" + strconv.Itoa(p.PublicPort)
		if !seen[k] {
			seen[k] = true
			p.IP = ""
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PrivatePort < out[j].PrivatePort })
	return out
}

func (s *Node) getContainers(w http.ResponseWriter, r *http.Request) {
	list, err := s.dc.Containers(r.Context(), true)
	if err != nil {
		httpx.WriteFail(w, err)
		return
	}
	_, stats, _ := s.col.Containers()
	httpx.WriteJSON(w, http.StatusOK, s.views(list, stats))
}

func (s *Node) getContainer(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validID(w, id) {
		return
	}
	c, err := s.dc.Inspect(r.Context(), id)
	if err != nil {
		httpx.WriteFail(w, err)
		return
	}
	nets := map[string]string{}
	for n, ep := range c.NetworkSettings.Networks {
		nets[n] = ep.IPAddress
	}
	var exposed []string
	for p := range c.Config.ExposedPorts {
		exposed = append(exposed, p)
	}
	sort.Strings(exposed)
	type mount struct {
		Type, Source, Destination string
		RW                        bool
	}
	mounts := []mount{}
	for _, m := range c.Mounts {
		mounts = append(mounts, mount{m.Type, m.Source, m.Destination, m.RW})
	}
	h := ""
	if c.State.Health != nil {
		h = c.State.Health.Status
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"id": c.ID, "name": c.Name, "image": c.Config.Image, "created": c.Created, "state": c.State.Status,
		"running": c.State.Running, "exitCode": c.State.ExitCode, "startedAt": c.State.StartedAt,
		"finishedAt": c.State.FinishedAt, "health": h, "restartCount": c.RestartCount,
		"restartPolicy": c.HostConfig.RestartPolicy.Name, "networkMode": c.HostConfig.NetworkMode,
		"networks": nets, "exposed": exposed, "mounts": mounts, "labels": c.Config.Labels,
		"self": s.isSelf(c.ID, c.Name),
	})
}

func (s *Node) postContainerAction(w http.ResponseWriter, r *http.Request) {
	id, action := r.PathValue("id"), r.PathValue("action")
	if !validID(w, id) {
		return
	}
	c, err := s.dc.Inspect(r.Context(), id)
	if err != nil {
		httpx.WriteFail(w, err)
		return
	}
	if action == "stop" && s.isSelf(c.ID, c.Name) {
		httpx.WriteErr(w, http.StatusBadRequest, "the gate cannot stop itself; use docker compose on the server")
		return
	}
	if action == "stop" || action == "restart" {
		s.al.ExpectStop(c.Name)
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	err = s.dc.Action(ctx, c.ID, action)
	if action != "stop" {
		s.al.ExpectRunning(c.Name) // also after a failure: down is not what was asked for
	} else if err == nil {
		s.al.Stopped(c.Name, c.ID)
	}
	if err != nil {
		httpx.WriteFail(w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Node) deleteContainer(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validID(w, id) {
		return
	}
	c, err := s.dc.Inspect(r.Context(), id)
	if err != nil {
		httpx.WriteFail(w, err)
		return
	}
	if s.isSelf(c.ID, c.Name) || c.Name == s.cfg.NginxContainer {
		httpx.WriteErr(w, http.StatusBadRequest, "the gate and its nginx cannot be removed from here")
		return
	}
	if c.State.Running {
		httpx.WriteErr(w, http.StatusBadRequest, "stop the container before removing it")
		return
	}
	if err := s.dc.Remove(r.Context(), c.ID); err != nil {
		httpx.WriteFail(w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

type flushWriter struct {
	w  io.Writer
	rc *http.ResponseController
}

func (f flushWriter) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	_ = f.rc.Flush()
	return n, err
}

func (s *Node) streamLogs(w http.ResponseWriter, r *http.Request, id string) {
	q := r.URL.Query()
	tail, _ := strconv.Atoi(q.Get("tail"))
	if tail <= 0 {
		tail = 300
	}
	tail = min(tail, 5000)
	follow := q.Get("follow") == "1"
	rc, err := s.dc.Logs(r.Context(), id, tail, follow, q.Get("timestamps") == "1")
	if err != nil {
		httpx.WriteFail(w, err)
		return
	}
	defer rc.Close()
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Accel-Buffering", "no") // let nginx pass the stream through
	var out io.Writer = w
	if follow {
		out = flushWriter{w, http.NewResponseController(w)}
	}
	_, _ = io.Copy(out, rc)
}

func (s *Node) getLogs(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validID(w, id) {
		return
	}
	s.streamLogs(w, r, id)
}

func (s *Node) getDiskUsage(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 50*time.Second)
	defer cancel()
	df, err := s.dc.DiskUsage(ctx)
	if err != nil {
		httpx.WriteFail(w, err)
		return
	}
	var images, unused, vols, cache, cacheFree, rw int64
	for _, im := range df.Images {
		images += im.Size
		if im.Containers == 0 {
			unused += im.Size
		}
	}
	for _, v := range df.Volumes {
		if v.UsageData.Size > 0 {
			vols += v.UsageData.Size
		}
	}
	for _, b := range df.BuildCache {
		cache += b.Size
		if !b.InUse {
			cacheFree += b.Size
		}
	}
	for _, c := range df.Containers {
		rw += c.SizeRw
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"images": images, "imagesUnused": unused, "imageCount": len(df.Images), "layers": df.LayersSize,
		"volumes": vols, "volumeCount": len(df.Volumes), "buildCache": cache, "buildCacheFree": cacheFree,
		"containersRW": rw,
	})
}

func (s *Node) postPrune(w http.ResponseWriter, r *http.Request) {
	var in struct{ What string }
	if err := httpx.ReadJSON(r, &in); err != nil {
		httpx.WriteErr(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	var n uint64
	var err error
	switch in.What {
	case "images":
		n, err = s.dc.PruneImages(ctx)
	case "buildcache":
		n, err = s.dc.PruneBuildCache(ctx)
	default:
		httpx.WriteErr(w, http.StatusBadRequest, "what must be images or buildcache")
		return
	}
	if err != nil {
		httpx.WriteFail(w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"reclaimed": n})
}

// getTargets lists containers and their ports for the domain form.
func (s *Node) getTargets(w http.ResponseWriter, r *http.Request) {
	list, err := s.dc.Containers(r.Context(), true)
	if err != nil {
		httpx.WriteFail(w, err)
		return
	}
	type target struct {
		Name    string `json:"name"`
		State   string `json:"state"`
		Project string `json:"project,omitempty"`
		Ports   []int  `json:"ports"`
	}
	out := []target{}
	for _, c := range list {
		if c.ShortLived() {
			continue // deploy runners are short-lived jobs, not domain targets
		}
		t := target{Name: c.Name(), State: c.State, Project: c.Labels["com.docker.compose.project"], Ports: []int{}}
		seen := map[int]bool{}
		for _, p := range c.Ports {
			if p.Type == "tcp" && !seen[p.PrivatePort] {
				seen[p.PrivatePort] = true
				t.Ports = append(t.Ports, p.PrivatePort)
			}
		}
		sort.Ints(t.Ports)
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	httpx.WriteJSON(w, http.StatusOK, out)
}

func (s *Node) getContainerMetrics(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !validID(w, name) {
		return
	}
	d := parseRange(r, time.Hour, 24*time.Hour)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"fields": metrics.ContainerFields, "points": nonNil(s.col.ContainerHistory(name, d))})
}

// getContainerPeaks lists a container's highest CPU, memory and network moments.
func (s *Node) getContainerPeaks(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !validID(w, name) {
		return
	}
	d := parseRange(r, 24*time.Hour, 7*24*time.Hour)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"range": d.Seconds(), "peaks": s.col.ContainerPeaks(name, d, 3)})
}

func (s *Node) deleteContainerPeaks(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !validID(w, name) {
		return
	}
	s.col.ClearContainerPeaks(name)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Node) deleteAllContainerPeaks(w http.ResponseWriter, r *http.Request) {
	s.col.ClearContainerPeaks("")
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func nonNil(p []metrics.Point) []metrics.Point {
	if p == nil {
		return []metrics.Point{}
	}
	return p
}
