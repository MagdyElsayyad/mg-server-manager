package server

import (
	"fmt"
	"net"
	"net/http"
	"strings"

	"servergate/internal/store"
)

const errNoLinkPort = "this core does not let agents connect to it yet: set GATE_LINK_LISTEN=:7444 in its .env and publish that port (README: Agents behind NAT), then try again"

// linkPort is the port agents behind NAT connect to, empty while that is off.
func (s *Server) linkPort() string {
	_, port, _ := net.SplitHostPort(s.cfg.LinkListen)
	return port
}

// dialInTokenView is tokenView for a server whose agent connects to this core. The
// address in the command is the core's public IP for the reason coreAllow gives: a proxy
// in front of the panel's domain does not pass this port on.
func (s *Server) dialInTokenView(r *http.Request, a store.Agent) map[string]any {
	tok := s.fleet.Token(a)
	port := s.linkPort()
	if port == "" { // turned off since; the port is there to be corrected
		port = "7444"
	}
	host := strings.Split(coreAllow(r, s.cfg.HostProc), ",")[0]
	connect := net.JoinHostPort(host, port)
	cmd := fmt.Sprintf(`sudo mkdir -p /opt/mg-server-gate-agent
sudo docker run --rm -it \
  -v /var/run/docker.sock:/var/run/docker.sock \
  -v /opt/mg-server-gate-agent:/out \
  %s setup \
  -token '%s' \
  -connect '%s'
cd /opt/mg-server-gate-agent && sudo docker compose up -d`, AgentImage, tok, connect)
	return map[string]any{"id": a.ID, "name": a.Name, "token": tok, "command": cmd, "dialIn": true, "connect": connect, "image": AgentImage}
}
