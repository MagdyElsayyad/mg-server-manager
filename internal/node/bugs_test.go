package node

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"servergate/internal/alerts"
	"servergate/internal/config"
	"servergate/internal/docker"
	"servergate/internal/metrics"
	"servergate/internal/selfupdate"
	"servergate/internal/store"
)

// TestDeployRunnersExcludedFromOverviewAndTargets ensures finished deploy runners do
// not inflate container counts on Overview or appear as domain targets.
func TestDeployRunnersExcludedFromOverviewAndTargets(t *testing.T) {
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
	ctrs := []docker.Container{
		{ID: "c111111111111", Names: []string{"/web"}, State: "running", Status: "Up 2 hours"},
		{ID: "c222222222222", Names: []string{"/mg-deploy-app1-abc"}, State: "exited", Status: "Exited (0)",
			Labels: map[string]string{docker.LabelDeploy: "abc"}},
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/containers/json"):
			_ = json.NewEncoder(w).Encode(ctrs)
		case strings.HasSuffix(r.URL.Path, "/stats"):
			_, _ = w.Write([]byte(`{}`))
		default:
			http.NotFound(w, r)
		}
	}))
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)

	dc := docker.New(sock)
	st, _ := store.Open(filepath.Join(t.TempDir(), "state.json"))
	col := metrics.NewCollector(metrics.NewHostReader("", ""), dc, 15*time.Second, filepath.Join(t.TempDir(), "m.gz"))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); col.Run(ctx) }()
	// Run saves its file on the way out: wait for it, or it races the TempDir cleanup.
	defer func() { cancel(); <-done }()

	// Wait until collector has fetched container list.
	for range 50 {
		list, _, _ := col.Containers()
		if len(list) == 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	n := &Node{cfg: &config.Config{}, st: st, dc: dc, col: col, al: alerts.New(st, col), started: time.Now()}
	w := httptest.NewRecorder()
	n.getOverview(w, httptest.NewRequest(http.MethodGet, "/overview", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("overview: %d %s", w.Code, w.Body)
	}
	var ov struct {
		Containers struct {
			Total   int `json:"total"`
			Running int `json:"running"`
			Stopped int `json:"stopped"`
		} `json:"containers"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &ov)
	if ov.Containers.Total != 1 || ov.Containers.Running != 1 || ov.Containers.Stopped != 0 {
		t.Fatalf("overview counted deploy runners: %+v", ov.Containers)
	}

	w = httptest.NewRecorder()
	n.getTargets(w, httptest.NewRequest(http.MethodGet, "/targets", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("targets: %d %s", w.Code, w.Body)
	}
	if strings.Contains(w.Body.String(), "mg-deploy") {
		t.Fatalf("targets included deploy runner: %s", w.Body)
	}
}

// TestUpdateUntagsPreviousWhenUpToDate ensures checking for updates does not leave a
// stray :mg-previous tag behind when the node is already on the latest image.
func TestUpdateUntagsPreviousWhenUpToDate(t *testing.T) {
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
	var mu sync.Mutex
	untagged := false
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/containers/self1/json":
			_, _ = w.Write([]byte(`{"Id":"self1","Name":"/mg-server-gate","Image":"sha256:same","Config":{"Image":"ghcr.io/o/mg-server-gate:latest"},"Mounts":[{"Destination":"/var/run/docker.sock","Source":"/var/run/docker.sock"}]}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/tag"):
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPost && r.URL.Path == "/images/create":
			_, _ = w.Write([]byte(`{"status":"Image is up to date"}` + "\n"))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/json") && strings.HasPrefix(r.URL.Path, "/images/"):
			_, _ = w.Write([]byte(`{"Id":"sha256:same","Config":{"Labels":{"org.opencontainers.image.version":"v1.0.0"}}}`))
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, ":"+selfupdate.PreviousTag):
			mu.Lock()
			untagged = true
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)

	n := &Node{cfg: &config.Config{DockerSocket: "/var/run/docker.sock"}, dc: docker.New(sock), selfID: "self1"}
	state, _, _, _, err := n.update(context.Background(), false)
	if err != nil || state != updUpToDate {
		t.Fatalf("update: state=%q err=%v", state, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !untagged {
		t.Fatal(":mg-previous tag was not cleaned up when already up to date")
	}
}

// TestUpdatePullFailureKeepsPendingPrevious ensures a failed download removes
// :mg-previous only when the image's own tag still names the running image. With an
// update already downloaded, :mg-previous is the running image's only name.
func TestUpdatePullFailureKeepsPendingPrevious(t *testing.T) {
	for _, tc := range []struct {
		name, tagged string
		untag        bool
	}{
		{"nothing pending", "sha256:running", true},
		{"update pending", "sha256:newer", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
			var mu sync.Mutex
			untagged := false
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/containers/self1/json":
					_, _ = w.Write([]byte(`{"Id":"self1","Name":"/mg-server-gate","Image":"sha256:running","Config":{"Image":"ghcr.io/o/mg-server-gate:latest"},"Mounts":[{"Destination":"/var/run/docker.sock","Source":"/var/run/docker.sock"}]}`))
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/tag"):
					w.WriteHeader(http.StatusCreated)
				case r.Method == http.MethodPost && r.URL.Path == "/images/create":
					_, _ = w.Write([]byte(`{"error":"registry unreachable"}` + "\n"))
				case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/images/"):
					_, _ = w.Write([]byte(`{"Id":"` + tc.tagged + `"}`))
				case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, ":"+selfupdate.PreviousTag):
					mu.Lock()
					untagged = true
					mu.Unlock()
					w.WriteHeader(http.StatusOK)
				default:
					http.NotFound(w, r)
				}
			}))
			srv.Listener = ln
			srv.Start()
			t.Cleanup(srv.Close)

			n := &Node{cfg: &config.Config{DockerSocket: "/var/run/docker.sock"}, dc: docker.New(sock), selfID: "self1"}
			if _, _, _, _, err := n.update(context.Background(), false); err == nil {
				t.Fatal("update: want the download error")
			}
			mu.Lock()
			defer mu.Unlock()
			if untagged != tc.untag {
				t.Fatalf("untagged = %v, want %v", untagged, tc.untag)
			}
		})
	}
}
