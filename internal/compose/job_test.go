package compose

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"servergate/internal/docker"
)

// fakeEngine is a Docker Engine with one job container at most per ID.
type fakeEngine struct {
	mu      sync.Mutex
	image   bool // the runner image is here
	pulls   int
	bodies  []map[string]any
	files   map[string]string // what the last archive held
	ctrs    map[string]*fakeCtr
	removed []string
	output  string
	refuse  int // so many removals fail first
}

type fakeCtr struct {
	Labels map[string]string
	State  string
	Exit   int
	Born   int64
}

func (e *fakeEngine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	defer e.mu.Unlock()
	p := r.URL.Path
	id := ""
	if rest, ok := strings.CutPrefix(p, "/containers/"); ok {
		id, _, _ = strings.Cut(rest, "/")
	}
	c := e.ctrs[id]
	switch {
	case p == "/containers/json":
		var f map[string][]string
		_ = json.Unmarshal([]byte(r.URL.Query().Get("filters")), &f)
		k, v, _ := strings.Cut(f["label"][0], "=")
		out := []docker.Container{}
		for id, c := range e.ctrs {
			if c.Labels[k] == v {
				out = append(out, docker.Container{ID: id, Labels: c.Labels, State: c.State, Created: c.Born})
			}
		}
		_ = json.NewEncoder(w).Encode(out)
	case strings.HasPrefix(p, "/images/create"):
		e.image = true
		e.pulls++
	case strings.HasPrefix(p, "/images/"):
		if !e.image {
			http.Error(w, `{"message":"no such image"}`, http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{}`))
	case p == "/containers/create":
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		e.bodies = append(e.bodies, b)
		id := fmt.Sprintf("ctr%d", len(e.bodies))
		c := &fakeCtr{State: "created", Labels: map[string]string{}, Born: time.Now().Unix()}
		for k, v := range b["Labels"].(map[string]any) {
			c.Labels[k] = v.(string)
		}
		e.ctrs[id] = c
		fmt.Fprintf(w, `{"Id":%q}`, id)
	case c == nil:
		http.Error(w, `{"message":"no such container"}`, http.StatusNotFound)
	case strings.HasSuffix(p, "/archive"):
		e.files = map[string]string{}
		for tr := tar.NewReader(r.Body); ; {
			h, err := tr.Next()
			if err != nil {
				break
			}
			b, _ := io.ReadAll(tr)
			e.files[h.Name] = string(b)
		}
	case strings.HasSuffix(p, "/start"):
		c.State = "running"
	case strings.HasSuffix(p, "/logs"):
		var h [8]byte
		binary.BigEndian.PutUint32(h[4:], uint32(len(e.output)))
		_, _ = w.Write(append(h[:], e.output...))
	case strings.HasSuffix(p, "/json"):
		fmt.Fprintf(w, `{"Id":%q,"State":{"Status":%q,"Running":%v,"ExitCode":%d}}`, id, c.State, c.State == "running", c.Exit)
	case r.Method == http.MethodDelete && e.refuse > 0:
		e.refuse--
		http.Error(w, `{"message":"busy"}`, http.StatusInternalServerError)
	case r.Method == http.MethodDelete:
		delete(e.ctrs, id)
		e.removed = append(e.removed, id)
	}
}

func (e *fakeEngine) end(code int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, c := range e.ctrs {
		c.State, c.Exit = "exited", code
	}
}

func (e *fakeEngine) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.ctrs)
}

func newEngine(t *testing.T) (*fakeEngine, *docker.Client) {
	t.Helper()
	dir, err := os.MkdirTemp("", "dk") // short: a socket's path has a small limit
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	ln, err := net.Listen("unix", filepath.Join(dir, "d.sock"))
	if err != nil {
		t.Skipf("no unix sockets here: %v", err)
	}
	e := &fakeEngine{image: true, ctrs: map[string]*fakeCtr{}, output: "==> Checking the file\n"}
	srv := httptest.NewUnstartedServer(e)
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
	return e, docker.New(filepath.Join(dir, "d.sock"))
}

func newJobs(t *testing.T, dc *docker.Client) (*Runner, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	r := NewRunner(ctx, dc, "runner:test", func(context.Context) (string, error) { return "/run/docker.sock", nil })
	r.every = 5 * time.Millisecond
	return r, cancel
}

func request(project, dir string) Request {
	return Request{Project: project, Source: src(dir, dir+"/compose.yml"), Action: Apply, Text: []byte("new"), Hash: "abc", User: "demo"}
}

func waitJob(t *testing.T, r *Runner, id string, ok func(*Job) bool) *Job {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(2 * time.Millisecond) {
		if j, err := r.Get(context.Background(), id); err == nil && ok(j) {
			return j
		}
	}
	j, err := r.Get(context.Background(), id)
	t.Fatalf("the job never got there: %+v %v", j, err)
	return nil
}

func done(j *Job) bool    { return j.State != StateRunning }
func started(j *Job) bool { return j.cid != "" }

func TestJob(t *testing.T) {
	e, dc := newEngine(t)
	e.image = false // so it is downloaded first
	r, _ := newJobs(t, dc)
	q := request("demo", "/opt/my: demo")
	q.Source.Env = []string{"/opt/my: demo/prod.env"}
	j, err := r.Start(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	if got := waitJob(t, r, j.ID, started); got.Log != "==> Checking the file\n" {
		t.Fatalf("log while running: %q", got.Log)
	}
	// One job per project, and per folder whatever the project is called.
	var busy *BusyError
	for _, q := range []Request{request("demo", "/opt/other"), request("other", q.Source.Dir)} {
		if _, err := r.Start(context.Background(), q); !errors.As(err, &busy) || busy.Job.ID != j.ID {
			t.Fatalf("second job: %v", err)
		}
	}
	e.mu.Lock()
	b, files, pulls := e.bodies[0], e.files, e.pulls
	e.mu.Unlock()
	if pulls != 1 {
		t.Errorf("%d pulls", pulls)
	}
	if want := []any{"/mg-compose/run.sh", "apply", "demo", "/opt/my: demo", "/opt/my: demo/compose.yml", "abc", "0", "--env-file", "/opt/my: demo/prod.env"}; !reflect.DeepEqual(b["Cmd"], want) {
		t.Errorf("command %q", b["Cmd"])
	}
	hc := b["HostConfig"].(map[string]any)
	if m := hc["Mounts"].([]any); len(m) != 2 || hc["Binds"] != nil || m[1].(map[string]any)["Source"] != "/opt/my: demo" || m[1].(map[string]any)["Target"] != "/opt/my: demo" {
		t.Errorf("mounts %v", hc)
	}
	if files["mg-compose/new"] != "new" || files["mg-compose/run.sh"] != runScript {
		t.Errorf("files %v", files)
	}
	if s, _ := json.Marshal(b); strings.Contains(string(s), `"new"`) {
		t.Error("the text shows in docker inspect")
	}
	if (docker.Container{Labels: map[string]string{docker.LabelJob: b["Labels"].(map[string]any)[docker.LabelJob].(string)}}).ShortLived() != true {
		t.Error("the job shows up as a service")
	}

	e.end(15)
	got := waitJob(t, r, j.ID, done)
	if got.State != StateFailed || got.Reason != ReasonUp || got.Message == "" || got.Log == "" || got.Finished.IsZero() {
		t.Fatalf("%+v", got)
	}
	if e.count() != 0 {
		t.Error("the job's container was left behind")
	}
	if l := r.Last(context.Background(), "demo"); l == nil || l.ID != j.ID || l.Log != "" {
		t.Errorf("last: %+v", l)
	}
	// Done: the next one may start.
	j, err = r.Start(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	waitJob(t, r, j.ID, started)
	e.end(0)
	if got = waitJob(t, r, j.ID, done); got.State != StateSucceeded || got.Reason != "" {
		t.Fatalf("%+v", got)
	}
}

func TestJobOutlivesTheGate(t *testing.T) {
	e, dc := newEngine(t)
	r, stop := newJobs(t, dc)
	j, err := r.Start(context.Background(), request("demo", "/opt/demo"))
	if err != nil {
		t.Fatal(err)
	}
	waitJob(t, r, j.ID, started)
	stop()
	time.Sleep(20 * time.Millisecond)
	if e.count() != 1 {
		t.Fatal("stopping the gate ended the job")
	}
	// The next process finds it: still one job per project, and it sees the end.
	r, _ = newJobs(t, dc)
	var busy *BusyError
	if _, err := r.Start(context.Background(), request("demo", "/opt/demo")); !errors.As(err, &busy) {
		t.Fatalf("a second job started: %v", err)
	}
	e.end(0)
	if got := waitJob(t, r, j.ID, done); got.State != StateSucceeded || got.User != "demo" || got.Action != Apply {
		t.Fatalf("%+v", got)
	}
	if e.count() != 0 {
		t.Error("its container was left behind")
	}
}

func TestJobTimeLimitAndLeftovers(t *testing.T) {
	e, dc := newEngine(t)
	past := fmt.Sprint(time.Now().Add(-time.Minute).Unix())
	e.ctrs["late"] = &fakeCtr{State: "running", Labels: map[string]string{docker.LabelJob: jobKind, labelJobID: "0123456789ab",
		labelJobProject: "demo", labelJobDir: "/opt/demo", labelJobDeadline: past}}
	e.ctrs["reader"] = &fakeCtr{State: "exited", Born: time.Now().Add(-time.Hour).Unix(), Labels: map[string]string{docker.LabelJob: jobKind}}
	e.ctrs["backup"] = &fakeCtr{State: "running", Labels: map[string]string{docker.LabelJob: "something-else"}}
	r, _ := newJobs(t, dc)
	got := waitJob(t, r, "0123456789ab", done)
	if got.State != StateFailed || !strings.Contains(got.Message, "longer than 20 minutes") {
		t.Fatalf("%+v", got)
	}
	if e.count() != 1 || e.ctrs["backup"] == nil {
		t.Errorf("removed %v", e.removed)
	}
}

func (e *fakeEngine) refuseNext(n int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.refuse = n
}

// Docker can fail to remove a container, most likely when it is slow, which is also when a
// job reaches its limit.
func TestJobContainerThatStays(t *testing.T) {
	const up = "==> Checking the file\n==> Running docker compose up -d\n"
	ctx := context.Background()
	late := func(e *fakeEngine) {
		e.output = up
		e.ctrs["late"] = &fakeCtr{State: "running", Labels: map[string]string{docker.LabelJob: jobKind, labelJobID: "0123456789ab",
			labelJobProject: "demo", labelJobDir: "/opt/demo", labelJobDeadline: "1"}}
	}

	// Past its limit and still there, it can go on changing the project: it is not over.
	e, dc := newEngine(t)
	late(e)
	e.refuse = 1 << 30
	r, _ := newJobs(t, dc)
	tried := func() bool { e.mu.Lock(); defer e.mu.Unlock(); return e.refuse < 1<<30-2 }
	waitJob(t, r, "0123456789ab", func(*Job) bool { return tried() })
	var busy *BusyError
	if _, err := r.Start(ctx, request("demo", "/opt/demo")); !errors.As(err, &busy) {
		t.Fatalf("a second job started next to one still running: %v", err)
	}
	e.refuseNext(0)
	if got := waitJob(t, r, "0123456789ab", done); got.Reason != ReasonUp || !strings.Contains(got.Message, "20 minutes") || e.count() != 0 {
		t.Fatalf("%q %q, %d containers left", got.Reason, got.Message, e.count())
	}

	// The removal failed for the gate, and Docker did it all the same: how far it came is kept.
	e, dc = newEngine(t)
	late(e)
	e.refuse = 1 << 30
	r, _ = newJobs(t, dc)
	waitJob(t, r, "0123456789ab", func(*Job) bool { return tried() })
	e.mu.Lock()
	delete(e.ctrs, "late")
	e.mu.Unlock()
	if got := waitJob(t, r, "0123456789ab", done); got.Reason != ReasonUp || got.Log != up {
		t.Fatalf("%+v", got)
	}

	// One that ended by itself is over at once, and its container goes later.
	e, dc = newEngine(t)
	r, _ = newJobs(t, dc)
	j, err := r.Start(ctx, request("demo", "/opt/demo"))
	if err != nil {
		t.Fatal(err)
	}
	waitJob(t, r, j.ID, started)
	e.refuseNext(1)
	e.end(0)
	if got := waitJob(t, r, j.ID, done); got.State != StateSucceeded || e.count() != 1 {
		t.Fatalf("%+v, %d containers", got, e.count())
	}
	r.Last(ctx, "demo")
	if e.count() != 0 {
		t.Error("the job's container was left behind")
	}
}

// Cut off during up, the new file is in place: the panel must know, to offer the way back.
func TestJobCutOff(t *testing.T) {
	const check, up = "==> Checking the file\n", "==> Saved it\n==> Running docker compose up -d\n Container demo-web-1 Recreate\n"
	for _, c := range []struct{ name, log, reason string }{
		{"during the check", check, ReasonOther},
		{"during up", check + up, ReasonUp},
		{"during up, the start of the log gone", strings.Repeat(" 0123456789ab Downloading\n", 5000), ReasonUp},
		{"no log", "", ReasonOther},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, dc := newEngine(t)
			e.output = c.log
			r, _ := newJobs(t, dc)
			j, err := r.Start(context.Background(), request("demo", "/opt/demo"))
			if err != nil {
				t.Fatal(err)
			}
			waitJob(t, r, j.ID, started)
			e.end(137)
			if got := waitJob(t, r, j.ID, done); got.State != StateFailed || got.Reason != c.reason || !strings.Contains(got.Message, "137") {
				t.Errorf("killed: %q %q", got.Reason, got.Message)
			}
			e.mu.Lock()
			e.ctrs["late"] = &fakeCtr{State: "running", Labels: map[string]string{docker.LabelJob: jobKind, labelJobID: "0123456789ab",
				labelJobProject: "demo", labelJobDir: "/opt/demo", labelJobDeadline: "1"}}
			e.mu.Unlock()
			if got := waitJob(t, r, "0123456789ab", done); got.State != StateFailed || got.Reason != c.reason || !strings.Contains(got.Message, "20 minutes") {
				t.Errorf("too late: %q %q", got.Reason, got.Message)
			}
		})
	}
}

// Nothing else refreshes the runner image on a server without apps.
func TestRunnerImageIsRefreshed(t *testing.T) {
	e, dc := newEngine(t)
	r, _ := newJobs(t, dc)
	pulls := func(want int) {
		t.Helper()
		idle := func() bool { r.mu.Lock(); defer r.mu.Unlock(); return !r.pulling }
		for end := time.Now().Add(5 * time.Second); !idle() && time.Now().Before(end); time.Sleep(time.Millisecond) {
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		if e.pulls != want {
			t.Fatalf("%d pulls, want %d", e.pulls, want)
		}
	}
	for _, step := range []struct {
		age  time.Duration
		want int
	}{{13 * time.Hour, 1}, {0, 1}, {11 * time.Hour, 1}, {13 * time.Hour, 2}} {
		if step.age > 0 {
			r.mu.Lock()
			r.pulled = time.Now().Add(-step.age)
			r.mu.Unlock()
		}
		if err := r.ensureImage(context.Background()); err != nil {
			t.Fatal(err)
		}
		pulls(step.want)
	}
}

func TestJobLimits(t *testing.T) {
	e, dc := newEngine(t)
	r, _ := newJobs(t, dc)
	ctx := context.Background()
	for i := range maxRunning {
		if _, err := r.Start(ctx, request(fmt.Sprint("demo", i), fmt.Sprint("/opt/demo", i))); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.Start(ctx, request("more", "/opt/more")); !errors.Is(err, ErrTooMany) {
		t.Fatal(err)
	}
	for _, bad := range []Request{request("Bad", "/opt/demo"), request("demo", "/usr/demo"), request("demo", "/")} {
		if _, err := r.Start(ctx, bad); err == nil || errors.Is(err, ErrTooMany) {
			t.Errorf("%s %s: %v", bad.Project, bad.Source.Dir, err)
		}
	}
	r.mu.Lock()
	for i := range 2 * maxKept {
		r.jobs = append(r.jobs, &Job{ID: fmt.Sprint(i), State: StateSucceeded})
	}
	r.trim()
	n, first := len(r.jobs), r.jobs[0].Project
	r.mu.Unlock()
	if n != maxKept || first != "demo0" {
		t.Errorf("%d jobs kept, the first is %q", n, first)
	}
	_ = e

	var l tail
	for range 5000 {
		fmt.Fprintf(&l, "%s\n", strings.Repeat("x", 99))
	}
	if s := l.String(); len(s) > maxLog || len(s) < maxLog/2 || !strings.HasPrefix(s, strings.Repeat("x", 99)+"\n") {
		t.Errorf("log of %d bytes", len(s))
	}
}

// The helper that reads closed folders can read, and nothing else.
func TestReadHelperIsConfined(t *testing.T) {
	b := helperBody("gate:test", src("/home/demo/app", "/home/demo/app/compose.yml"))
	hc := b["HostConfig"].(map[string]any)
	m := hc["Mounts"].([]map[string]any)
	if len(m) != 1 || m[0]["ReadOnly"] != true || hc["NetworkMode"] != "none" || hc["ReadonlyRootfs"] != true ||
		!reflect.DeepEqual(hc["CapDrop"], []string{"ALL"}) || !reflect.DeepEqual(hc["CapAdd"], []string{"DAC_READ_SEARCH"}) {
		t.Fatalf("%v", hc)
	}
}

// Without its end marker, a tar archive reads as one that was cut off.
func TestJobFilesIsAWholeArchive(t *testing.T) {
	b, err := jobFiles(Request{Action: Save, Text: []byte("services: {}\n")})
	if err != nil {
		t.Fatal(err)
	}
	if len(b)%512 != 0 || !bytes.HasSuffix(b, make([]byte, 1024)) {
		t.Fatalf("%d bytes without the end of a tar archive", len(b))
	}
}
