package node

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"servergate/internal/compose"
	"servergate/internal/config"
	"servergate/internal/docker"
)

// composeHost is a server with a few compose projects: a folder that stands for its /,
// and a Docker that knows their containers.
type composeHost struct {
	node    *Node
	root    string
	mu      sync.Mutex
	created []string // the command of every container made, as JSON
	answer  string   // what a helper container prints
	stuck   bool     // containers made here never end
}

func newComposeHost(t *testing.T) *composeHost {
	t.Helper()
	h := &composeHost{root: t.TempDir()}
	labels := map[string]map[string]string{}
	for name, dir := range map[string]string{"self": "/opt/mg-server-gate", "gate-nginx": "/opt/proxy", "web": "/opt/demo", "site": "/opt/checkout"} {
		if err := os.MkdirAll(filepath.Join(h.root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(h.root, dir, "compose.yml"), []byte("services: {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		labels[name] = map[string]string{"com.docker.compose.project": filepath.Base(dir),
			"com.docker.compose.project.working_dir": dir, "com.docker.compose.project.config_files": dir + "/compose.yml"}
	}
	if err := os.Mkdir(filepath.Join(h.root, "opt/checkout/.git"), 0o755); err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp("", "dk")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	ln, err := net.Listen("unix", filepath.Join(dir, "d.sock"))
	if err != nil {
		t.Skipf("no unix sockets here: %v", err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		defer h.mu.Unlock()
		id, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/containers/"), "/")
		switch {
		case id == "json":
			var f map[string][]string
			_ = json.Unmarshal([]byte(r.URL.Query().Get("filters")), &f)
			k, v, _ := strings.Cut(f["label"][0], "=")
			out := []docker.Container{}
			for name, l := range labels {
				if l[k] == v {
					out = append(out, docker.Container{ID: name, Labels: l})
				}
			}
			_ = json.NewEncoder(w).Encode(out)
		case id == "create":
			var b struct{ Cmd []string }
			_ = json.NewDecoder(r.Body).Decode(&b)
			c, _ := json.Marshal(b.Cmd)
			h.created = append(h.created, string(c))
			fmt.Fprint(w, `{"Id":"job"}`)
		case strings.HasSuffix(r.URL.Path, "/logs"):
			var hdr [8]byte
			binary.BigEndian.PutUint32(hdr[4:], uint32(len(h.answer)))
			_, _ = w.Write(append(hdr[:], h.answer...))
		case labels[id] != nil && strings.HasSuffix(r.URL.Path, "/json"):
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": id, "Image": "sha256:own", "Config": map[string]any{"Labels": labels[id]},
				"Mounts": []map[string]any{{"Source": "/run/docker.sock", "Destination": "/var/run/docker.sock"}}})
		case id == "job" && strings.HasSuffix(r.URL.Path, "/json"):
			status := "exited"
			if h.stuck {
				status = "running"
			}
			fmt.Fprintf(w, `{"Id":"job","State":{"Status":%q,"ExitCode":0}}`, status)
		case id == "job", strings.HasPrefix(r.URL.Path, "/images/"):
			_, _ = w.Write([]byte(`{}`))
		default:
			http.Error(w, `{"message":"no such container"}`, http.StatusNotFound)
		}
	}))
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	h.node = &Node{cfg: &config.Config{HostRoot: h.root, NginxContainer: "gate-nginx", DockerSocket: "/var/run/docker.sock"},
		dc: docker.New(filepath.Join(dir, "d.sock")), bg: ctx, selfID: "self"}
	return h
}

func (h *composeHost) call(t *testing.T, method, path string, body any) (int, map[string]any) {
	t.Helper()
	b, _ := json.Marshal(body)
	w := httptest.NewRecorder()
	h.node.Handler().ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(string(b))))
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
	}
	return w.Code, out
}

func (h *composeHost) made() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string{}, h.created...)
}

func TestComposeProjectsLeftAlone(t *testing.T) {
	h := newComposeHost(t)
	hash := compose.Hash([]byte("services: {}\n"))
	for project, want := range map[string]string{
		"mg-server-gate": "gate itself runs from this project",
		"proxy":          "gate's nginx runs from this project",
		"checkout":       "git checkout",
	} {
		// It can be seen, with the reason it cannot be changed.
		code, v := h.call(t, "GET", "/compose/"+project, nil)
		if locked, _ := v["locked"].(string); code != 200 || !strings.Contains(locked, want) || v["files"].([]any)[0].(map[string]any)["text"] != "services: {}\n" {
			t.Errorf("%s: %d %v", project, code, v)
		}
		for path, body := range map[string]map[string]any{
			"PUT /compose/" + project:          {"text": "services: {a: {}}\n", "hash": hash, "apply": true},
			"PUT  /compose/" + project:         {"restore": true, "hash": hash},
			"POST /compose/" + project + "/up": {"hash": hash},
		} {
			method, p, _ := strings.Cut(path, " ")
			if code, v := h.call(t, method, strings.TrimSpace(p), body); code != 409 || !strings.Contains(fmt.Sprint(v["error"]), want) {
				t.Errorf("%s: %d %v", path, code, v)
			}
		}
	}
	// When the gate cannot find itself it cannot know, so it changes nothing.
	h.node.selfID = "missing"
	if code, v := h.call(t, "POST", "/compose/demo/up", map[string]any{"hash": hash}); code != 409 {
		t.Errorf("without its own container: %d %v", code, v)
	}
	if made := h.made(); len(made) > 0 {
		t.Fatalf("containers were made: %v", made)
	}
}

// Another project whose folder is a link to the gate's own would change the gate's file.
func TestComposeOwnFolderThroughALink(t *testing.T) {
	h := newComposeHost(t)
	dir := filepath.Join(h.root, "opt/demo")
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/opt/mg-server-gate", dir); err != nil {
		t.Fatal(err)
	}
	code, v := h.call(t, "GET", "/compose/demo", nil)
	if locked, _ := v["locked"].(string); code != 200 || !strings.Contains(locked, "gate itself runs from this project") {
		t.Fatalf("%d %v", code, v)
	}
}

func TestComposeSave(t *testing.T) {
	h := newComposeHost(t)
	code, v := h.call(t, "GET", "/compose/demo", nil)
	if code != 200 || v["locked"] != nil || v["dir"] != "/opt/demo" {
		t.Fatalf("%d %v", code, v)
	}
	hash := v["files"].([]any)[0].(map[string]any)["hash"]
	for _, c := range []struct {
		body map[string]any
		code int
	}{
		{map[string]any{"text": " \n", "hash": hash}, 400},
		{map[string]any{"text": "a\x00", "hash": hash}, 400},
		{map[string]any{"text": "services: {}\n", "hash": hash}, 400}, // nothing changed: it would overwrite the backup
		{map[string]any{"text": strings.Repeat("#", compose.MaxFile+1), "hash": hash}, 400},
		{map[string]any{"text": "new", "hash": compose.Hash([]byte("older"))}, 409},
		{map[string]any{"text": "new"}, 409},
	} {
		if code, v := h.call(t, "PUT", "/compose/demo", c.body); code != c.code {
			t.Errorf("%.60v: %d %v", c.body, code, v)
		}
	}
	if made := h.made(); len(made) > 0 {
		t.Fatalf("containers were made: %v", made)
	}
	code, v = h.call(t, "PUT", "/compose/demo", map[string]any{"text": "new", "hash": hash})
	if code != 202 || v["action"] != "save" || v["id"] == "" {
		t.Fatalf("%d %v", code, v)
	}
	if code, v = h.call(t, "GET", "/compose/jobs/"+fmt.Sprint(v["id"]), nil); code != 200 || v["project"] != "demo" {
		t.Fatalf("%d %v", code, v)
	}
}

func TestComposeNotFound(t *testing.T) {
	h := newComposeHost(t)
	// Marked, so the panel can tell it from an agent that has no such route.
	for _, p := range []string{"/compose/nothing", "/compose/jobs/0123456789ab", "/compose/jobs/x"} {
		if code, v := h.call(t, "GET", p, nil); code != 404 || v["gone"] != true {
			t.Errorf("%s: %d %v", p, code, v)
		}
	}
	if code, v := h.call(t, "GET", "/compose/Not%20a%20name", nil); code != 400 {
		t.Errorf("%d %v", code, v)
	}
}

// A folder closed to the gate is read by a helper made from its own image.
func TestComposeClosedFolder(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may read everything")
	}
	h := newComposeHost(t)
	closed := filepath.Join(h.root, "opt/demo")
	if err := os.Chmod(closed, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(closed, 0o755) })
	h.answer = `{"info":{"files":[{"path":"/opt/demo/compose.yml","text":"from the helper","hash":"x"}],"envFile":true}}` + "\n"
	code, v := h.call(t, "GET", "/compose/demo", nil)
	if code != 200 || v["envFile"] != true || v["files"].([]any)[0].(map[string]any)["text"] != "from the helper" {
		t.Fatalf("%d %v", code, v)
	}
	if made := h.made(); len(made) != 1 || !strings.Contains(made[0], compose.HelperCommand) {
		t.Fatalf("%v", made)
	}
	h.answer = `{"error":"no"}`
	if code, v = h.call(t, "GET", "/compose/demo", nil); code != 502 || v["error"] != "no" {
		t.Fatalf("%d %v", code, v)
	}
}

// The old file is only put back over one that was saved here and did not start since: the
// one called .gate-backup after a restore is the file that failed.
func TestComposeRestoreNeedsAFailedFile(t *testing.T) {
	h := newComposeHost(t)
	dir := filepath.Join(h.root, "opt/demo")
	write := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	hash := compose.Hash([]byte("services: {}\n"))
	write("compose.yml.gate-backup", "failed: {}\n")
	body := map[string]any{"restore": true, "hash": hash}
	if code, v := h.call(t, "PUT", "/compose/demo", body); code != 409 || !strings.Contains(fmt.Sprint(v["error"]), "no old file") {
		t.Fatalf("%d %v", code, v)
	}
	if made := h.made(); len(made) > 0 {
		t.Fatalf("containers were made: %v", made)
	}
	write(".compose.yml.gate-pending", hash+"\n")
	if code, v := h.call(t, "PUT", "/compose/demo", body); code != 202 || v["action"] != "restore" {
		t.Fatalf("%d %v", code, v)
	}
}

// A stuck Docker does not keep a request waiting, also when several wait for the one helper
// that may run at a time.
func TestComposeAnswersInTime(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may read everything")
	}
	old := composeTimeout
	composeTimeout = 300 * time.Millisecond
	t.Cleanup(func() { composeTimeout = old })
	h := newComposeHost(t)
	h.stuck = true
	closed := filepath.Join(h.root, "opt/demo")
	if err := os.Chmod(closed, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(closed, 0o755) })
	start := time.Now()
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			w := httptest.NewRecorder()
			h.node.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/compose/demo", nil))
			if w.Code != http.StatusGatewayTimeout || !strings.Contains(w.Body.String(), "too long") {
				t.Errorf("%d %s", w.Code, w.Body)
			}
		})
	}
	wg.Wait()
	if d := time.Since(start); d > 5*composeTimeout {
		t.Errorf("the last answer took %v", d)
	}
}
