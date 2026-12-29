package nginx

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"servergate/deploy"
	"servergate/internal/config"
	"servergate/internal/docker"
)

// TestReleasedConfsAreKnown fails when deploy/nginx.conf changes: put the hash below in
// oldConfs, so servers that have that file get the new one, and the new hash here.
func TestReleasedConfsAreKnown(t *testing.T) {
	const current = "56b58f051f7674282f31f13ea3f48f4f85d57b9b9555da9eac9d438aa753e199"
	if got := confHash(deploy.NginxConf); got != current {
		t.Fatalf("deploy/nginx.conf changed (now %s): move %s to oldConfs", got, current)
	}
	if slices.Contains(oldConfs, current) {
		t.Fatal("the current nginx.conf is listed as an old one")
	}
}

func TestReplaceConf(t *testing.T) {
	f := filepath.Join(t.TempDir(), "nginx.conf")
	old := []byte("a much longer old file\r\n")
	if err := os.WriteFile(f, old, 0o644); err != nil {
		t.Fatal(err)
	}
	before, _ := os.Stat(f)
	if err := replaceConf(f, confHash([]byte("something else")), []byte("new\n")); err == nil {
		t.Fatal("replaced an edited file")
	}
	if b, _ := os.ReadFile(f); string(b) != string(old) {
		t.Fatalf("a refused file was changed: %q", b)
	}
	if err := replaceConf(f, confHash([]byte("a much longer old file\n")), []byte("new\n")); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(f); string(b) != "new\n" {
		t.Fatalf("got %q", b)
	}
	if after, _ := os.Stat(f); !os.SameFile(before, after) {
		t.Fatal("the file was replaced by another one: nginx's mount would keep the old one")
	}
}

// confHost is a fake Docker host with a bundled nginx; its helper writes file.
type confHost struct {
	file     string
	source   string // where nginx's nginx.conf is mounted from
	failTest int    // which nginx -t fails, counting from 1
	tests    int
	reloads  int
	helpers  int
}

func (h *confHost) manager(t *testing.T) *Manager {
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
	host, _ := os.Hostname()
	type mount = map[string]any
	inspect := func(id string, mounts ...mount) map[string]any {
		return map[string]any{"Id": id, "Name": "/" + id, "Image": "sha256:gate", "State": map[string]any{"Running": true}, "Mounts": mounts}
	}
	var out string
	var exit int
	mux := http.NewServeMux()
	reply := func(w http.ResponseWriter, v any) { _ = json.NewEncoder(w).Encode(v) }
	mux.HandleFunc("GET /containers/ng/json", func(w http.ResponseWriter, r *http.Request) {
		reply(w, inspect("ng", mount{"Type": "bind", "Source": h.source, "Destination": "/etc/nginx/nginx.conf"}))
	})
	mux.HandleFunc("GET /containers/"+host+"/json", func(w http.ResponseWriter, r *http.Request) {
		reply(w, inspect("gate", mount{"Type": "bind", "Source": "/opt/gate/state/vhosts", "Destination": "/nginx/gate.d"}))
	})
	mux.HandleFunc("POST /containers/ng/exec", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Cmd []string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		out, exit = "", 0
		switch cmd := strings.Join(in.Cmd, " "); {
		case in.Cmd[0] == "cat":
			b, _ := os.ReadFile(h.file)
			out = string(b)
		case strings.Contains(cmd, "nginx -t"):
			if h.tests++; h.tests == h.failTest {
				out, exit = "emerg", 1
			}
		case strings.Contains(cmd, "reload"):
			h.reloads++
		}
		reply(w, map[string]string{"Id": "ex"})
	})
	mux.HandleFunc("POST /exec/ex/start", func(w http.ResponseWriter, r *http.Request) {
		n := len(out)
		_, _ = w.Write(append([]byte{1, 0, 0, 0, byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)}, out...))
	})
	mux.HandleFunc("GET /exec/ex/json", func(w http.ResponseWriter, r *http.Request) { reply(w, map[string]any{"ExitCode": exit}) })
	helperExit := 0
	mux.HandleFunc("POST /containers/create", func(w http.ResponseWriter, r *http.Request) {
		h.helpers++
		var in struct{ Env []string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		env := map[string]string{}
		for _, e := range in.Env {
			k, v, _ := strings.Cut(e, "=")
			env[k] = v
		}
		if err := replaceConf(h.file, env[confEnvOld], []byte(env[confEnvNew])); err != nil {
			helperExit = 1
		}
		w.WriteHeader(http.StatusCreated)
		reply(w, map[string]string{"Id": "helper"})
	})
	mux.HandleFunc("POST /containers/helper/start", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux.HandleFunc("GET /containers/helper/json", func(w http.ResponseWriter, r *http.Request) {
		reply(w, map[string]any{"Id": "helper", "State": map[string]any{"Status": "exited", "ExitCode": helperExit}})
	})
	mux.HandleFunc("GET /containers/helper/logs", func(w http.ResponseWriter, r *http.Request) {})
	mux.HandleFunc("DELETE /containers/helper", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	srv := httptest.NewUnstartedServer(mux)
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
	return New(&config.Config{NginxContainer: "ng", VhostDir: "/nginx/gate.d"}, docker.New(sock))
}

func TestUpdateConf(t *testing.T) {
	stock := "stock from an earlier release\n"
	saved := oldConfs
	oldConfs = append(slices.Clone(oldConfs), confHash([]byte(stock)))
	defer func() { oldConfs = saved }()
	current := string(normalConf(deploy.NginxConf))
	const bundled = "/opt/gate/nginx.conf"

	for _, c := range []struct {
		name, content, source string
		failTest              int
		want                  string
		reloads, helpers      int
		wantErr               bool
	}{
		{name: "earlier release", content: stock, source: bundled, want: current, reloads: 1, helpers: 1},
		{name: "already current", content: current, source: bundled, want: current},
		{name: "edited", content: stock + "# mine\n", source: bundled, want: stock + "# mine\n"},
		{name: "the user's own nginx", content: stock, source: "/srv/web/nginx.conf", want: stock},
		{name: "refused before writing", content: stock, source: bundled, failTest: 1, want: stock, wantErr: true},
		{name: "refused after writing", content: stock, source: bundled, failTest: 2, want: stock, helpers: 2, wantErr: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := &confHost{file: filepath.Join(t.TempDir(), "nginx.conf"), source: c.source, failTest: c.failTest}
			if err := os.WriteFile(h.file, []byte(c.content), 0o644); err != nil {
				t.Fatal(err)
			}
			err := h.manager(t).UpdateConf(context.Background())
			if (err != nil) != c.wantErr {
				t.Fatalf("error %v, want one: %v", err, c.wantErr)
			}
			if b, _ := os.ReadFile(h.file); string(b) != c.want {
				t.Errorf("the file is now:\n%s", b)
			}
			if h.reloads != c.reloads || h.helpers != c.helpers {
				t.Errorf("%d reloads and %d helpers, want %d and %d", h.reloads, h.helpers, c.reloads, c.helpers)
			}
		})
	}
}
