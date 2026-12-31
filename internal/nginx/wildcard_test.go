package nginx

import (
	"path/filepath"
	"strings"
	"testing"

	"servergate/internal/config"
	"servergate/internal/store"
)

func TestSafeName(t *testing.T) {
	for in, want := range map[string]string{
		"app.example.com":      "app.example.com", // files of existing domains keep their names
		"*.example.com":        "_wildcard.example.com",
		"wildcard.example.com": "wildcard.example.com",
		"*.app.example.com":    "_wildcard.app.example.com",
	} {
		if got := safeName(in); got != want {
			t.Errorf("%s: %s, want %s", in, got, want)
		}
	}
}

func TestWildcardVhost(t *testing.T) {
	m := New(&config.Config{CertDir: "/nginx/certs", NginxCertDir: "/etc/nginx/gate-certs", GateUpstream: "127.0.0.1:7070"}, nil)
	d := store.Domain{Names: []string{"*.example.com", "example.com"}, TargetKind: "address", TargetHost: "10.0.0.5", TargetPort: 8080,
		HTTPS: true, ForceHTTPS: true, RateLimit: 5, DNS: true, Enabled: true}
	v := m.Render(d, "http://10.0.0.5:8080", true)
	for _, want := range []string{
		"server_name *.example.com example.com;",
		"upstream gate__wildcard.example.com {",
		"set $gate_upstream http://gate__wildcard.example.com;",
		"zone=gate_rate__wildcard.example.com:10m",
		"limit_req zone=gate_rate__wildcard.example.com burst",
		"ssl_certificate /etc/nginx/gate-certs/_wildcard.example.com/fullchain.pem;",
		"ssl_certificate_key /etc/nginx/gate-certs/_wildcard.example.com/privkey.pem;",
	} {
		if !strings.Contains(v, want) {
			t.Errorf("%q missing:\n%s", want, v)
		}
	}
	// The star belongs in server_name and in the comment on top, nowhere else.
	for _, l := range strings.Split(v, "\n") {
		if strings.Contains(l, "*") && !strings.Contains(l, "server_name") && !strings.HasPrefix(l, "# Domain") {
			t.Errorf("a star in %q", l)
		}
	}
	// The gate writes the certificate where it tells nginx to read it.
	if fc, _ := m.CertPaths("*.example.com"); fc != filepath.FromSlash("/nginx/certs/_wildcard.example.com/fullchain.pem") {
		t.Errorf("certificate path %s", fc)
	}
	if got := fileName("*.example.com"); got != "gate-_wildcard.example.com.conf" {
		t.Errorf("file %s", got)
	}
	exact := m.Render(store.Domain{Names: []string{"app.example.com"}, TargetKind: "address", TargetHost: "10.0.0.6", TargetPort: 80, HTTPS: true}, "http://10.0.0.6:80", true)
	if !strings.Contains(exact, "upstream gate_app.example.com {") || !strings.Contains(exact, "/gate-certs/app.example.com/fullchain.pem;") {
		t.Errorf("an exact name changed:\n%s", exact)
	}
}

func TestServes(t *testing.T) {
	for _, c := range []struct {
		serverName, want string
		conflict         bool
	}{
		{"example.com", "example.com", true},
		{"*.example.com", "*.example.com", true},
		{"*.example.com", "app.example.com", false}, // nginx prefers the exact name
		{"app.example.com", "*.example.com", false},
		{".example.com", "example.com", true},
		{".example.com", "*.example.com", true},
		{".example.com", "app.example.com", false},
	} {
		if got := serves(c.serverName, map[string]bool{c.want: true}); got != c.conflict {
			t.Errorf("server_name %s and %s: %v", c.serverName, c.want, got)
		}
	}
}
