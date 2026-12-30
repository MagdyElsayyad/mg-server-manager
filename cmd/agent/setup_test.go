package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"servergate/internal/link"
)

func init() { dockerSocket = "/nonexistent/docker.sock" }

func read(t *testing.T, dir, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// agentService is the part of docker-compose.yml about the agent, without its nginx.
func agentService(compose string) string {
	s, _, _ := strings.Cut(compose, "\n  nginx:\n")
	return s
}

func TestSetupConnect(t *testing.T) {
	tok := link.Token{Secret: link.NewSecret(), CoreFP: strings.Repeat("a", 64)}.String()
	dir := t.TempDir()
	for _, bad := range [][]string{
		{"-connect", "no-port"},
		{"-connect", "<this-core's-public-ip>:7444"},
		{"-connect", "203.0.113.10:7444", "-allow", "203.0.113.10"},
		{"-allow", "203.0.113.10"},
	} {
		if code := setup(append([]string{"-dir", dir, "-token", tok, "-bundled"}, bad...)); code != 2 {
			t.Errorf("%v: exit code %d", bad, code)
		}
	}

	if code := setup([]string{"-dir", dir, "-token", tok, "-bundled", "-connect", "203.0.113.10:7444"}); code != 0 {
		t.Fatalf("exit code %d", code)
	}
	env, compose := read(t, dir, ".env"), read(t, dir, "docker-compose.yml")
	if !strings.Contains(env, "\nGATE_AGENT_CONNECT=203.0.113.10:7444\n") || strings.Contains(env, "\nGATE_AGENT_ALLOW=") ||
		strings.Contains(env, "\nGATE_AGENT_PORT=") || !strings.Contains(env, "\nCOMPOSE_PROFILES=bundled\n") {
		t.Fatalf(".env:\n%s", env)
	}
	svc := agentService(compose)
	if strings.Contains(svc, "ports:") || strings.Contains(svc, "7443") || strings.Contains(svc, "GATE_AGENT_ALLOW:?") ||
		!strings.Contains(svc, "    networks:\n      - agent\n    read_only: true\n") {
		t.Fatalf("docker-compose.yml:\n%s", svc)
	}
	if !strings.Contains(compose, "'${GATE_HTTP_PORT:-80}:80'") {
		t.Fatal("nginx lost its ports")
	}

	// -force later keeps to what .env says.
	if code := setup([]string{"-dir", dir, "-force"}); code != 0 {
		t.Fatalf("exit code %d", code)
	}
	if read(t, dir, "docker-compose.yml") != compose {
		t.Fatal("-force wrote the other docker-compose.yml")
	}
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("# GATE_AGENT_CONNECT=x:1\nGATE_AGENT_ALLOW=203.0.113.10\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := setup([]string{"-dir", dir, "-force"}); code != 0 {
		t.Fatalf("exit code %d", code)
	}
	if s := agentService(read(t, dir, "docker-compose.yml")); !strings.Contains(s, ":7443'") {
		t.Fatalf("no control port for an agent the core connects to:\n%s", s)
	}
}

func TestSetupListen(t *testing.T) {
	tok := link.Token{Secret: link.NewSecret(), CoreFP: strings.Repeat("a", 64)}.String()
	dir := t.TempDir()
	if code := setup([]string{"-dir", dir, "-token", tok, "-bundled", "-port", "7443", "-allow", "203.0.113.10"}); code != 0 {
		t.Fatalf("exit code %d", code)
	}
	env := read(t, dir, ".env")
	if !strings.Contains(env, "\nGATE_AGENT_ALLOW=203.0.113.10\n") || !strings.Contains(env, "\nGATE_AGENT_PORT=7443\n") ||
		strings.Contains(env, "GATE_AGENT_CONNECT") {
		t.Fatalf(".env:\n%s", env)
	}
}
