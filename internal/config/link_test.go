package config

import "testing"

func TestLinkSettings(t *testing.T) {
	t.Setenv("GATE_ADMIN_PASSWORD", "test-password-123")
	for v, ok := range map[string]bool{"": true, ":7444": true, "10.0.0.5:7444": true, "[::1]:7444": true,
		"7444": false, ":0": false, ":70000": false, "core.example.com:7444": false, ":7070": false} {
		t.Setenv("GATE_LINK_LISTEN", v)
		if c, err := Load(); (err == nil) != ok || (ok && c.LinkListen != v) {
			t.Errorf("GATE_LINK_LISTEN=%q: %v", v, err)
		}
	}

	t.Setenv("GATE_AGENT_TOKEN", "x")
	t.Setenv("GATE_AGENT_ALLOW", "")
	for v, want := range map[string]string{"203.0.113.10:7444": "203.0.113.10:7444", "Core.Example.com.:7444": "core.example.com:7444",
		"[2001:db8::1]:7444": "[2001:db8::1]:7444", "": "", "core.example.com": "", "https://core.example.com:7444": "",
		"core.example.com:0": "", "a b:7444": "", ":7444": "", "[fe80::1%eth0]:7444": ""} {
		t.Setenv("GATE_AGENT_CONNECT", v)
		c, err := LoadAgent()
		if (err == nil) != (want != "") || (err == nil && c.AgentConnect != want) {
			t.Errorf("GATE_AGENT_CONNECT=%q: %v", v, err)
		}
	}
}
