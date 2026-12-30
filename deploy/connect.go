package deploy

import "bytes"

// AgentConnectCompose is AgentCompose for an agent that connects to the core: it
// publishes no control port and needs no allowlist.
func AgentConnectCompose() []byte {
	b := bytes.Replace(AgentCompose, []byte("${GATE_AGENT_ALLOW:?set GATE_AGENT_ALLOW in .env}"), []byte("${GATE_AGENT_ALLOW:-}"), 1)
	b = bytes.Replace(b, []byte("${GATE_AGENT_CONNECT:-}"), []byte("${GATE_AGENT_CONNECT:?set GATE_AGENT_CONNECT in .env}"), 1)
	head, rest, _ := bytes.Cut(b, []byte("    ports:\n      # The control port."))
	_, tail, _ := bytes.Cut(rest, []byte("    networks:\n"))
	return append(append(bytes.Clone(head), "    networks:\n"...), tail...)
}
