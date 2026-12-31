package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"time"

	"servergate/internal/auth"
	"servergate/internal/fleet"
	"servergate/internal/node"
	"servergate/internal/store"
)

// agentImage is the agent image named in install commands. main sets it.
var AgentImage = "ghcr.io/magdyelsayyad/mg-server-gate-agent:latest"

// nodeAPI serves /api/s/{sid}/{rest...}: in process for the core's own server,
// through the pinned mutual-TLS link for an agent.
func (s *Server) nodeAPI(w http.ResponseWriter, r *http.Request, u store.User) {
	sid := r.PathValue("sid")
	r2 := r.Clone(r.Context())
	r2.URL.Path, r2.URL.RawPath = "/"+r.PathValue("rest"), ""
	r2.Header.Set(node.UserHeader, u.Name)
	// Deploys start from the app on the core (/api/apps/{id}/deploy), which holds its
	// credentials and records the outcome; the panel only reads them per server.
	if rest := r.PathValue("rest"); rest == "deploys" && (r.Method == http.MethodPost || r.Method == http.MethodDelete) {
		writeErr(w, http.StatusConflict, "start deploys from the app on the Apps page")
		return
	}
	if r.Method == http.MethodPost && r.PathValue("rest") == dbBackupPasswordPath {
		if !s.recheckPassword(w, r, u) {
			return
		}
		// The admin's password stays here: the server needs no body.
		r2.Body, r2.ContentLength = http.NoBody, 0
		r2.Header.Del("Content-Length")
	}
	if sid == fleet.LocalID {
		s.node.ServeHTTP(w, r2)
		return
	}
	// The core pushes its own thresholds to agents and sends their alerts itself.
	if rest := r.PathValue("rest"); (r.Method == http.MethodPut && rest == "alerts/settings") ||
		(r.Method == http.MethodPost && rest == "alerts/test") {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "alerts for every server are set on the core's own Alerts page"})
		return
	}
	s.fleet.Proxy(w, r2, sid, u.Name)
}

type serverView struct {
	ID      string       `json:"id"`
	Name    string       `json:"name"`
	Local   bool         `json:"local,omitempty"`
	Address string       `json:"address,omitempty"`
	Port    int          `json:"port,omitempty"`
	Created time.Time    `json:"created,omitzero"`
	Paired  time.Time    `json:"paired,omitzero"`
	Status  fleet.Status `json:"status"`
	DialIn  bool         `json:"dialIn,omitempty"` // its agent connects to the core; Address is where from
}

func (s *Server) localStatus() fleet.Status {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/overview", nil)
	s.node.ServeHTTP(rec, req)
	st := fleet.Status{Online: true, Paired: true, LastSeen: time.Now(), Checked: time.Now(), Version: s.Version}
	if rec.Code == http.StatusOK {
		st.Overview = json.RawMessage(rec.Body.Bytes())
		var o struct {
			Host struct {
				Hostname string `json:"hostname"`
			} `json:"host"`
		}
		if json.Unmarshal(st.Overview, &o) == nil {
			st.Hostname = o.Host.Hostname
		}
	}
	return st
}

func (s *Server) getServers(w http.ResponseWriter, r *http.Request, _ store.User) {
	local := s.localStatus()
	name := local.Hostname
	if name == "" {
		name = "This server"
	}
	// The core's own address: its first public IP, for the server header.
	addr := ""
	if ip := strings.Split(coreAllow(r, s.cfg.HostProc), ",")[0]; ip != corePlaceholder {
		addr = ip
	}
	out := []serverView{{ID: fleet.LocalID, Name: name, Local: true, Address: addr, Status: local}}
	for _, a := range s.st.Snapshot().Servers {
		out = append(out, serverView{ID: a.ID, Name: a.Name, Address: a.Address, Port: a.Port,
			Created: a.Created, Paired: a.Paired, Status: s.fleet.Status(a.ID)})
		if a.DialIn {
			v := &out[len(out)-1]
			v.DialIn, v.Address, v.Port = true, s.fleet.LinkFrom(a.ID), 0
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"servers": out, "version": s.Version})
}

type serverInput struct {
	Name    string `json:"name"`
	Address string `json:"address"`
	Port    int    `json:"port"`
	DialIn  bool   `json:"dialIn"` // the agent connects to this core: no address or port
}

func (in *serverInput) check() (name, addr string, err error) {
	name = strings.TrimSpace(in.Name)
	if name == "" || len(name) > 64 || strings.ContainsAny(name, "\r\n\t<>") {
		return "", "", errors.New("give the server a name of 1-64 characters")
	}
	if in.DialIn {
		in.Port = fleet.LinkPort
		return name, "", nil // the caller fills in fleet.LinkAddress
	}
	if in.Port == 80 || in.Port == 443 {
		return "", "", errors.New("ports 80 and 443 belong to the agent server's nginx: pick another port, for example 7443")
	}
	addr, err = fleet.CheckAddress(in.Address, in.Port)
	return name, addr, err
}

// corePlaceholder stands in for an address the core cannot find. Agent setup rejects
// it, so a command copied without filling it in fails at once instead of locking out.
const corePlaceholder = "<this-core's-public-ip>"

// coreAllow is the -allow value of an install command: the address the core connects
// from. That is never a domain: the panel's domain may sit behind a proxy such as
// Cloudflare and resolve to the proxy, which the agent would then let in instead of the
// core. It is the public IPs on the host's interfaces, else the IP the panel was opened
// on if that is public (a server behind 1:1 NAT), else a placeholder to fill in.
func coreAllow(r *http.Request, proc string) string {
	if ips := hostPublicIPs(proc); len(ips) > 0 {
		s := make([]string, len(ips))
		for i, a := range ips {
			s[i] = a.String()
		}
		return strings.Join(s, ",")
	}
	h := r.Host
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	if a, err := netip.ParseAddr(strings.Trim(h, "[]")); err == nil && isPublic(a) {
		return a.Unmap().String()
	}
	return corePlaceholder
}

func (s *Server) tokenView(r *http.Request, a store.Agent) map[string]any {
	if a.DialIn {
		return s.dialInTokenView(r, a)
	}
	tok := s.fleet.Token(a)
	allow := coreAllow(r, s.cfg.HostProc)
	cmd := fmt.Sprintf(`sudo mkdir -p /opt/mg-server-gate-agent
sudo docker run --rm -it \
  -v /var/run/docker.sock:/var/run/docker.sock \
  -v /opt/mg-server-gate-agent:/out \
  %s setup \
  -token '%s' \
  -port %d \
  -allow '%s'
cd /opt/mg-server-gate-agent && sudo docker compose up -d`, AgentImage, tok, a.Port, allow)
	return map[string]any{"id": a.ID, "name": a.Name, "token": tok, "command": cmd, "allow": allow, "port": a.Port, "image": AgentImage}
}

func (s *Server) postServer(w http.ResponseWriter, r *http.Request, _ store.User) {
	var in serverInput
	if err := readJSON(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	name, addr, err := in.check()
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	a := store.Agent{ID: strings.ToLower(auth.RandomToken(6)), Name: name, Address: addr, Port: in.Port,
		Secret: fleet.NewSecret(), Created: time.Now()}
	a.ID = strings.NewReplacer("-", "x", "_", "y").Replace(a.ID)
	if in.DialIn {
		if s.linkPort() == "" {
			writeErr(w, http.StatusBadRequest, errNoLinkPort)
			return
		}
		a.DialIn, a.Address = true, fleet.LinkAddress(a.ID)
	}
	if err := s.st.Update(func(st *store.State) error {
		for _, o := range st.Servers {
			if o.Address == a.Address && o.Port == a.Port {
				return fmt.Errorf("%s:%d is already added as %s", a.Address, a.Port, o.Name)
			}
		}
		if len(st.Servers) >= 200 {
			return errors.New("at most 200 servers")
		}
		st.Servers = append(st.Servers, a)
		return nil
	}); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	log.Printf("fleet: added server %s (%s)", a.Name, fleet.Where(a))
	s.fleet.Kick()
	writeJSON(w, http.StatusCreated, s.tokenView(r, a))
}

func (s *Server) putServer(w http.ResponseWriter, r *http.Request, _ store.User) {
	id := r.PathValue("id")
	var in serverInput
	if err := readJSON(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	name, addr, err := in.check()
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if in.DialIn {
		snap := s.st.Snapshot()
		if old := snap.Server(id); s.linkPort() == "" && (old == nil || !old.DialIn) {
			writeErr(w, http.StatusBadRequest, errNoLinkPort)
			return
		}
		addr = fleet.LinkAddress(id)
	}
	if err := s.st.Update(func(st *store.State) error {
		a := st.Server(id)
		if a == nil {
			return errors.New("server not found")
		}
		for _, o := range st.Servers {
			if o.ID != id && o.Address == addr && o.Port == in.Port {
				return fmt.Errorf("%s:%d is already added as %s", addr, in.Port, o.Name)
			}
		}
		a.Name, a.Address, a.Port = name, addr, in.Port
		a.DialIn = in.DialIn
		return nil
	}); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	s.fleet.Changed(id)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) getServerToken(w http.ResponseWriter, r *http.Request, _ store.User) {
	snap := s.st.Snapshot()
	a := snap.Server(r.PathValue("id"))
	if a == nil {
		writeErr(w, http.StatusNotFound, "server not found")
		return
	}
	writeJSON(w, http.StatusOK, s.tokenView(r, *a))
}

// postServerToken replaces the token. The agent must be set up again with the new one.
func (s *Server) postServerToken(w http.ResponseWriter, r *http.Request, _ store.User) {
	id := r.PathValue("id")
	var a store.Agent
	if err := s.st.Update(func(st *store.State) error {
		x := st.Server(id)
		if x == nil {
			return errors.New("server not found")
		}
		x.Secret, x.AgentFP, x.Paired = fleet.NewSecret(), "", time.Time{}
		a = *x
		return nil
	}); err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	log.Printf("fleet: new token for %s; the old one no longer links", a.Name)
	s.fleet.Changed(id)
	writeJSON(w, http.StatusOK, s.tokenView(r, a))
}

func (s *Server) deleteServer(w http.ResponseWriter, r *http.Request, _ store.User) {
	id := r.PathValue("id")
	if err := s.st.Update(func(st *store.State) error {
		n := len(st.Servers)
		st.Servers = slices.DeleteFunc(st.Servers, func(a store.Agent) bool { return a.ID == id })
		if len(st.Servers) == n {
			return errors.New("server not found")
		}
		for i := range st.Apps { // its apps stay on it, but are no longer deployed there
			st.Apps[i].Targets = slices.DeleteFunc(st.Apps[i].Targets, func(t store.AppTarget) bool { return t.Server == id })
		}
		return nil
	}); err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	s.fleet.Changed(id)
	s.apps.DropServer(id)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
