package nginx

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"servergate/internal/config"
	"servergate/internal/docker"
	"servergate/internal/store"
)

func container(mode string, eps map[string]docker.Endpoint) *docker.ContainerJSON {
	c := &docker.ContainerJSON{}
	c.HostConfig.NetworkMode = mode
	c.NetworkSettings.Networks = eps
	return c
}

func TestProxyAddrs(t *testing.T) {
	ng := container("mg-server-gate", map[string]docker.Endpoint{
		"mg-server-gate": {IPAddress: "172.18.0.3", Gateway: "172.18.0.1", IPv6: "fd00::3"},
		"app_default":    {IPAddress: "172.20.0.4", Gateway: "172.20.0.1"},
		"weird":          {IPAddress: "fe80::1%eth0"},
	})
	got := fmt.Sprint(proxyAddrs(ng, nil))
	for _, want := range []string{"172.18.0.3", "172.20.0.4", "fd00::3"} {
		if !strings.Contains(got, want) {
			t.Errorf("%s missing from %s", want, got)
		}
	}
	for _, not := range []string{"172.18.0.1", "172.20.0.1", "fe80"} {
		if strings.Contains(got, not) {
			t.Errorf("%s trusted: %s", not, got)
		}
	}

	// nginx with host networking reaches the gate from its network's gateway.
	host := container("host", map[string]docker.Endpoint{"host": {}})
	self := container("mg-server-gate", map[string]docker.Endpoint{"mg-server-gate": {IPAddress: "172.18.0.2", Gateway: "172.18.0.1"}})
	if got := fmt.Sprint(proxyAddrs(host, self)); got != "[172.18.0.1]" {
		t.Fatalf("host networking: %s", got)
	}
}

// TestReachPrefersUserNetworkOverBridge repeats reach() many times to verify map
// iteration order cannot cause bridge IP pinning when a user-defined network is shared.
func TestReachPrefersUserNetworkOverBridge(t *testing.T) {
	m := New(&config.Config{}, nil)
	ng := container("mg-server-gate", map[string]docker.Endpoint{
		"bridge":  {IPAddress: "172.17.0.2"},
		"app_net": {IPAddress: "172.20.0.2"},
	})
	target := container("app_net", map[string]docker.Endpoint{
		"bridge":  {IPAddress: "172.17.0.9"},
		"app_net": {IPAddress: "172.20.0.9"},
	})
	target.Name = "my-app"
	for range 50 {
		got, err := m.reach(context.Background(), ng, target)
		if err != nil {
			t.Fatal(err)
		}
		if got != "my-app" {
			t.Fatalf("reach picked %q instead of container DNS name my-app", got)
		}
	}
}

func TestParseResolvConfAndHostNetwork(t *testing.T) {
	got := parseResolvConf([]byte("# comment\nnameserver 127.0.0.11\nnameserver 1.1.1.1\nnameserver 8.8.8.8\n"))
	if got != "    resolver 1.1.1.1 8.8.8.8 valid=30s ipv6=off;\n" {
		t.Fatalf("v4 resolv.conf: %q", got)
	}
	gotV6 := parseResolvConf([]byte("nameserver 2606:4700:4700::1111\n"))
	if gotV6 != "    resolver [2606:4700:4700::1111] valid=30s;\n" {
		t.Fatalf("v6 resolv.conf: %q", gotV6)
	}
	if empty := parseResolvConf([]byte("nameserver 127.0.0.11\n")); empty != "" {
		t.Fatalf("only docker dns: %q", empty)
	}

	m := New(&config.Config{NginxCertDir: "/etc/nginx/gate-certs", GateUpstream: "127.0.0.1:7070"}, nil)
	d := store.Domain{Names: []string{"app.example.com"}, TargetKind: "host", TargetPort: 8080, Enabled: true}
	vhost := m.render(d, "http://127.0.0.1:8080", false, "", "nginx/1.27.5")
	if strings.Contains(vhost, "127.0.0.11") {
		t.Fatalf("host-network vhost still contains 127.0.0.11:\n%s", vhost)
	}
}

// TestHTTP2DirectiveNeedsNewNginx: an nginx before 1.25.1 rejects its whole
// configuration over `http2 on;`, which would block every domain with a certificate.
func TestHTTP2DirectiveNeedsNewNginx(t *testing.T) {
	m := New(&config.Config{NginxCertDir: "/etc/nginx/gate-certs", GateUpstream: "127.0.0.1:7070"}, nil)
	d := store.Domain{Names: []string{"app.example.com"}, TargetKind: "host", TargetPort: 8080, HTTPS: true, Enabled: true}
	for version, want := range map[string]bool{
		"nginx/1.18.0 (Ubuntu)": false,
		"nginx/1.25.0":          false,
		"nginx/1.25.1":          true,
		"nginx/1.27.5":          true,
		"nginx/2.0.0":           true,
		"openresty/1.21.4.1":    false,
		"openresty/1.27.1.2":    true,
		"":                      false,
	} {
		vhost := m.render(d, "http://127.0.0.1:8080", true, "", version)
		if got := strings.Contains(vhost, "http2"); got != want {
			t.Errorf("%q: http2 in the vhost is %v, want %v", version, got, want)
		}
		if !strings.Contains(vhost, "listen 443 ssl;") {
			t.Errorf("%q: no TLS server:\n%s", version, vhost)
		}
	}
}

func TestApplyContinuesWhenOtherContainerMissing(t *testing.T) {
	dir, err := os.MkdirTemp("", "dk")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Skipf("no unix sockets here: %v", err)
	}
	ng := container("mg-server-gate", map[string]docker.Endpoint{"mg-server-gate": {IPAddress: "172.18.0.3", Gateway: "172.18.0.1"}})
	ng.ID, ng.Name, ng.State.Running = "ng1", "/mg-gate-nginx", true
	live := container("mg-server-gate", map[string]docker.Endpoint{"mg-server-gate": {IPAddress: "172.18.0.4"}})
	live.ID, live.Name, live.State.Running = "app1", "/live-app", true

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/containers/mg-gate-nginx/json":
			_ = json.NewEncoder(w).Encode(ng)
		case r.URL.Path == "/containers/live-app/json":
			_ = json.NewEncoder(w).Encode(live)
		case r.URL.Path == "/containers/gone-app/json":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"No such container: gone-app"}`))
		case r.URL.Path == "/containers/mg-gate-nginx/exec":
			_, _ = w.Write([]byte(`{"Id":"ex1"}`))
		case r.URL.Path == "/exec/ex1/start":
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/exec/ex1/json":
			_, _ = w.Write([]byte(`{"ExitCode":0,"Running":false}`))
		default:
			http.NotFound(w, r)
		}
	}))
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)

	vhostDir := t.TempDir()
	cfg := &config.Config{NginxContainer: "mg-gate-nginx", VhostDir: vhostDir, CertDir: t.TempDir(),
		NginxCertDir: "/etc/nginx/gate-certs", GateUpstream: "mg-server-gate:7070"}
	m := New(cfg, docker.New(sock))
	gone := store.Domain{ID: "d1", Names: []string{"gone.example.com"}, TargetKind: "container", TargetHost: "gone-app", TargetPort: 80, Enabled: true}
	okDom := store.Domain{ID: "d2", Names: []string{"live.example.com"}, TargetKind: "container", TargetHost: "live-app", TargetPort: 8080, Enabled: true}

	// Adding/editing a domain with a missing container is still refused by CheckTarget.
	if err := m.CheckTarget(context.Background(), gone); err == nil {
		t.Fatal("CheckTarget accepted missing container")
	}
	// Apply still succeeds for live domains even when another domain's container was removed.
	if err := m.Apply(context.Background(), []store.Domain{gone, okDom}); err != nil {
		t.Fatalf("Apply failed due to removed container: %v", err)
	}
	if _, err := os.Stat(filepath.Join(vhostDir, "gate-live.example.com.conf")); err != nil {
		t.Fatalf("live domain vhost not written: %v", err)
	}
}

func trafficDomain() store.Domain {
	return store.Domain{Names: []string{"app.example.com"}, TargetKind: "container", TargetHost: "my-app", TargetPort: 8080, HTTPS: true, Enabled: true}
}

// TestUpstreamKeepalive: connections to the target are reused where nginx can do it, and
// an nginx that does not know the directives never gets them.
func TestUpstreamKeepalive(t *testing.T) {
	m := New(&config.Config{NginxCertDir: "/etc/nginx/gate-certs", GateUpstream: "127.0.0.1:7070"}, nil)
	d := trafficDomain()
	for _, c := range []struct {
		target, resolver, version string
		block, resolve            bool
	}{
		{"http://my-app:8080", dockerResolver, "nginx/1.27.3", true, true},
		{"http://my-app:8080", dockerResolver, "nginx/1.27.2", false, false},
		{"http://my-app:8080", dockerResolver, "", false, false},
		{"http://my-app:8080", "", "nginx/1.27.5", false, false},
		{"http://172.18.0.1:8080", "", "nginx/1.18.0", true, false},
		{"http://[fd00::1]:8080", "", "nginx/1.27.5", true, false},
		{"http://172.18.0.1:8080", "", "nginx/1.14.2", false, false},
	} {
		v := m.render(d, c.target, true, c.resolver, c.version)
		if got := strings.Contains(v, "upstream gate_app.example.com {") && strings.Contains(v, "keepalive 32;"); got != c.block {
			t.Errorf("%+v: upstream block is %v:\n%s", c, got, v)
		}
		if got := strings.Contains(v, " resolve;"); got != c.resolve {
			t.Errorf("%+v: resolve is %v", c, got)
		}
		want := c.target
		if c.block {
			want = "http://gate_app.example.com"
		}
		if !strings.Contains(v, "set $gate_upstream "+want+";") {
			t.Errorf("%+v: does not go to %s:\n%s", c, want, v)
		}
	}
	// The app must still be asked for by its own name over TLS.
	d.TargetTLS = true
	if v := m.render(d, "https://my-app:8443", true, dockerResolver, "nginx/1.27.5"); !strings.Contains(v, "proxy_ssl_name my-app;") {
		t.Errorf("no proxy_ssl_name:\n%s", v)
	}
}

func TestRateLimit(t *testing.T) {
	m := New(&config.Config{NginxCertDir: "/etc/nginx/gate-certs", GateUpstream: "127.0.0.1:7070"}, nil)
	d := trafficDomain()
	if v := m.Render(d, "http://my-app:8080", true); strings.Contains(v, "limit_req") {
		t.Errorf("limited without a rate:\n%s", v)
	}
	d.RateLimit = 50
	v := m.Render(d, "http://my-app:8080", true)
	for _, want := range []string{
		"limit_req_zone $gate_client zone=gate_rate_app.example.com:10m rate=50r/s;",
		"limit_req zone=gate_rate_app.example.com burst=100 nodelay;",
		"limit_req_status 429;",
	} {
		if !strings.Contains(v, want) {
			t.Errorf("%q missing:\n%s", want, v)
		}
	}
	if rateBurst(1) != 20 {
		t.Errorf("a low rate leaves no room to open a page: %d", rateBurst(1))
	}
}
