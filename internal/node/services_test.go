package node

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"servergate/internal/metrics"
	"servergate/internal/store"
)

func TestPickedServices(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	col := metrics.NewCollector(metrics.NewHostReader(t.TempDir(), t.TempDir()), nil, time.Second, "")
	h := (&Node{st: st, col: col}).Handler()
	call := func(method, body string) (int, string) {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(method, "/services", strings.NewReader(body)))
		return w.Code, w.Body.String()
	}

	if code, body := call(http.MethodPut, `{"shown":["ssh","jobs","ssh"]}`); code != http.StatusOK {
		t.Fatal(code, body)
	}
	if got := st.Snapshot().Services; !slices.Equal(got, []string{"jobs", "ssh"}) {
		t.Fatalf("saved %q", got)
	}
	for _, bad := range []string{`{"shown":["../../etc/passwd"]}`, `{"shown":["a b"]}`, `{"shown":[""]}`,
		`{"shown":["` + strings.Repeat("a", 300) + `"]}`, `not json`} {
		if code, body := call(http.MethodPut, bad); code != http.StatusBadRequest {
			t.Errorf("%.60s: %d %s", bad, code, body)
		}
	}

	// Where the cgroup files cannot be read, the page says so and still knows the choice.
	code, body := call(http.MethodGet, "")
	var out struct {
		Shown    []string          `json:"shown"`
		Services []metrics.Service `json:"services"`
		Problem  string            `json:"problem"`
	}
	if code != http.StatusOK || json.Unmarshal([]byte(body), &out) != nil || len(out.Shown) != 2 || out.Problem == "" || out.Services == nil {
		t.Fatal(code, body)
	}

	if code, body := call(http.MethodPut, `{"shown":[]}`); code != http.StatusOK || st.Snapshot().Services != nil {
		t.Fatal(code, body, st.Snapshot().Services)
	}
}
