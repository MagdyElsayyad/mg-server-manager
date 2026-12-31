package registry

import (
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	dig := "sha256:" + strings.Repeat("a", 64)
	for in, want := range map[string]Ref{
		"nginx":                               {"docker.io", "library/nginx", "latest", ""},
		"nginx:1.27-alpine":                   {"docker.io", "library/nginx", "1.27-alpine", ""},
		"grafana/grafana":                     {"docker.io", "grafana/grafana", "latest", ""},
		"docker.io/nginx":                     {"docker.io", "library/nginx", "latest", ""},
		"index.docker.io/library/nginx:1":     {"docker.io", "library/nginx", "1", ""},
		"ghcr.io/example/team/app:v1.2":       {"ghcr.io", "example/team/app", "v1.2", ""},
		"localhost/app":                       {"localhost", "app", "latest", ""},
		"localhost:5000/app":                  {"localhost:5000", "app", "latest", ""},
		"registry.example.com:5000/a/b:c":     {"registry.example.com:5000", "a/b", "c", ""},
		"[::1]:5000/app:1":                    {"[::1]:5000", "app", "1", ""},
		"a__b/c-d.e_f:x_Y":                    {"docker.io", "a__b/c-d.e_f", "x_Y", ""},
		"nginx@" + dig:                        {"docker.io", "library/nginx", "", dig},
		"registry.example.com:443/a:b@" + dig: {"registry.example.com:443", "a", "b", dig},
	} {
		got, err := Parse(in)
		if err != nil || got != want {
			t.Errorf("Parse(%q) = %+v, %v; want %+v", in, got, err, want)
		}
	}
	for _, in := range []string{
		"", ":", "/", "nginx:", ":latest", "a//b", "/nginx", "nginx/", "MyApp", "example/App", "docker.io/Example/app",
		dig, strings.Repeat("a", 64), "nginx@sha256:abc", "nginx@", "nginx:a b", "nginx:" + strings.Repeat("a", 129),
		"registry.example.com:0/a", "registry.example.com:99999/a", "registry.example.com:x/a", "user@registry.example.com/a",
		"-bad.example.com/a", "ghcr.io/../../v2/x", "ghcr.io/a?b=c", "ghcr.io/a%2fb", "ghcr.io/a#b", "https://ghcr.io/a",
		"ghcr.io/" + strings.Repeat("a", 255), "nginx\nx",
	} {
		if got, err := Parse(in); err == nil {
			t.Errorf("Parse(%q) = %+v, want an error", in, got)
		}
	}
}

func TestRefString(t *testing.T) {
	for in, want := range map[string]string{
		"nginx":                    "nginx:latest",
		"docker.io/library/nginx":  "nginx:latest",
		"docker.io/grafana/loki:3": "grafana/loki:3",
		"ghcr.io/example/app":      "ghcr.io/example/app:latest",
	} {
		r, err := Parse(in)
		if err != nil || r.String() != want {
			t.Errorf("%q: %q, %v; want %q", in, r.String(), err, want)
		}
	}
}

func TestLocal(t *testing.T) {
	for in, want := range map[string]bool{
		"localhost/a": true, "localhost:5000/a": true, "127.0.0.1:5000/a": true, "[::1]:5000/a": true, "[::1]/a": true,
		"nginx": false, "10.0.0.5:5000/a": false, "localhost.example.com/a": false,
	} {
		r, err := Parse(in)
		if err != nil || r.Local() != want {
			t.Errorf("%q: Local() = %v, %v; want %v", in, r.Local(), err, want)
		}
	}
}
