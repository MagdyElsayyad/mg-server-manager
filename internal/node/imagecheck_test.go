package node

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"servergate/internal/config"
	"servergate/internal/docker"
	"servergate/internal/registry"
	"servergate/internal/selfupdate"
)

func hexID(c string) string { return "sha256:" + strings.Repeat(c, 64) }

// fakeImage is Docker's answer about an image. Identity comes from Docker 29.2 and later
// with the containerd store.
type fakeImage struct {
	docker.ImageJSON
	Identity any `json:",omitempty"`
}

// imgDocker is a fake Docker with just the containers and images a check reads.
type imgDocker struct {
	mu         sync.Mutex
	ctrs       []map[string]any
	config     map[string]string    // container ID -> the image name it was created with
	images     map[string]fakeImage // by ID and by name:tag
	broken     bool
	unreadable string // an image Docker answers with an error for
}

func (d *imgDocker) set(fn func()) {
	d.mu.Lock()
	defer d.mu.Unlock()
	fn()
}

func (d *imgDocker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	p := r.URL.Path
	if r.Method != http.MethodGet {
		http.Error(w, "a check must only read", http.StatusTeapot)
		return
	}
	switch {
	case d.broken, d.unreadable != "" && strings.Contains(p, d.unreadable):
		w.WriteHeader(http.StatusInternalServerError)
	case p == "/containers/json":
		_ = json.NewEncoder(w).Encode(d.ctrs)
	case strings.HasPrefix(p, "/containers/"):
		id := strings.TrimSuffix(strings.TrimPrefix(p, "/containers/"), "/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"Id": id, "Config": map[string]any{"Image": d.config[id]}})
	default:
		img, ok := d.images[strings.TrimSuffix(strings.TrimPrefix(p, "/images/"), "/json")]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(img)
	}
}

// run adds a container; pull adds an image, under a name too unless tag is "".
func (d *imgDocker) run(id, image, imageID string, labels map[string]string) {
	d.ctrs = append(d.ctrs, map[string]any{"Id": id, "Names": []string{"/" + id}, "Image": image, "ImageID": imageID, "Labels": labels})
}

func (d *imgDocker) pull(id, tag string, digests ...string) {
	d.add(fakeImage{ImageJSON: docker.ImageJSON{ID: id, RepoDigests: digests}}, tag)
}

func (d *imgDocker) add(img fakeImage, tag string) {
	d.images[img.ID] = img
	if tag != "" {
		d.images[tag] = img
	}
}

// containerd adds an image the way Docker's containerd store shows it: its ID is its
// digest, and every name has it, also when the image was built here. from holds the
// repositories it was pulled from; nil is a Docker that does not say.
func (d *imgDocker) containerd(id, tag string, from []string) {
	img := fakeImage{ImageJSON: docker.ImageJSON{ID: id}}
	if tag != "" {
		img.RepoDigests = []string{docker.Repo(tag) + "@" + id}
	}
	if from != nil {
		pull := []map[string]string{}
		for _, repo := range from {
			pull = append(pull, map[string]string{"Repository": repo})
		}
		img.Identity = map[string]any{"Pull": pull, "Build": []map[string]string{{"Ref": "x"}}}
	}
	d.add(img, tag)
}

func imageNode(t *testing.T) (*Node, *imgDocker) {
	t.Helper()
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
	d := &imgDocker{config: map[string]string{}, images: map[string]fakeImage{}}
	srv := httptest.NewUnstartedServer(d)
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
	return &Node{dc: docker.New(sock), cfg: &config.Config{DataDir: t.TempDir()}, bg: context.Background()}, d
}

// imgRegistry is a registry on 127.0.0.1, which is asked over plain HTTP.
type imgRegistry struct {
	host string
	mu   sync.Mutex
	tags map[string]string // path:tag -> digest, an HTTP status, or "drop"
	hits []string
	wait chan struct{} // when set, answers wait for it
	hold chan struct{} // when set, "drop" waits for it
}

func newImgRegistry(t *testing.T) *imgRegistry {
	g := &imgRegistry{tags: map[string]string{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.Replace(strings.TrimPrefix(r.URL.Path, "/v2/"), "/manifests/", ":", 1)
		g.mu.Lock()
		g.hits = append(g.hits, name)
		v, wait, hold := g.tags[name], g.wait, g.hold
		g.mu.Unlock()
		if v == "drop" { // like a registry that is down
			if hold != nil {
				<-hold
			}
			panic(http.ErrAbortHandler)
		}
		if wait != nil {
			<-wait
		}
		var code int
		if n, _ := fmt.Sscanf(v, "HTTP %d", &code); n == 1 {
			w.WriteHeader(code)
			return
		}
		w.Header().Set("Docker-Content-Digest", v)
	}))
	t.Cleanup(srv.Close)
	g.host = srv.Listener.Addr().String()
	return g
}

func (g *imgRegistry) set(name, v string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.tags[name] = v
}

func (g *imgRegistry) asked() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := slices.Clone(g.hits)
	slices.Sort(out)
	g.hits = nil
	return out
}

func imageCall(t *testing.T, n *Node, method, path, body string) imagesView {
	t.Helper()
	w := httptest.NewRecorder()
	n.Handler().ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
	if w.Code != http.StatusOK && w.Code != http.StatusAccepted {
		t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
	}
	var v imagesView
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func imageUpdates(t *testing.T, n *Node) imagesView {
	t.Helper()
	return imageCall(t, n, http.MethodGet, "/images/updates", "")
}

// checkNow presses the button and waits for the end of the check.
func checkNow(t *testing.T, n *Node) imagesView {
	t.Helper()
	imageCall(t, n, http.MethodPost, "/images/check", "{}")
	return checkEnd(t, n)
}

func checkEnd(t *testing.T, n *Node) imagesView {
	t.Helper()
	v := imageUpdates(t, n)
	for end := time.Now().Add(10 * time.Second); v.Running; v = imageUpdates(t, n) {
		if time.Now().After(end) {
			t.Fatal("the check does not end")
		}
		time.Sleep(2 * time.Millisecond)
	}
	return v
}

func wantStates(t *testing.T, v imagesView, want map[string]string) {
	t.Helper()
	got := map[string]string{}
	for id, c := range v.Containers {
		got[id] = c.State
	}
	for id, s := range want {
		if g, ok := got[id]; !ok || g != s {
			t.Errorf("%s: state %q (listed %v), want %q", id, g, ok, s)
		}
	}
	if len(got) != len(want) {
		t.Errorf("containers %v, want %v", got, want)
	}
}

func TestImageCheck(t *testing.T) {
	n, d := imageNode(t)
	g := newImgRegistry(t)
	h := g.host

	// Up to date, two containers of one image.
	d.pull(hexID("1"), h+"/web:1", h+"/web@"+hexID("a"))
	d.run("web1", h+"/web:1", hexID("1"), nil)
	d.run("web2", h+"/web:1", hexID("1"), nil)
	g.set("web:1", hexID("a"))
	// The tag moved on in the registry. No tag in the name means latest.
	d.pull(hexID("2"), h+"/api:latest", h+"/api@"+hexID("b"))
	d.run("api", h+"/api", hexID("2"), nil)
	g.set("api:latest", hexID("c"))
	// The newest image is on disk, but the container still runs the one before. Docker
	// then lists the image's ID instead of its name.
	d.pull(hexID("3"), "", h+"/db@"+hexID("d"))
	d.pull(hexID("4"), h+"/db:16", h+"/db@"+hexID("e"))
	d.run("db", hexID("3"), hexID("3"), nil)
	d.config["db"] = h + "/db:16"
	g.set("db:16", hexID("e"))
	// None of these is asked about.
	d.pull(hexID("5"), h+"/built:latest")
	d.run("built", h+"/built:latest", hexID("5"), nil)
	d.pull(hexID("6"), h+"/copied:1", h+"/web@"+hexID("a")) // tagged here, never pushed
	d.run("copied", h+"/copied:1", hexID("6"), nil)
	d.run("pinned", h+"/web@"+hexID("f"), hexID("7"), nil)
	d.run("byid", hexID("8"), hexID("8"), nil)
	d.config["byid"] = hexID("8")
	d.run("runner", h+"/runner:1", hexID("9"), map[string]string{docker.LabelDeploy: "x"})
	d.run("helper", h+"/runner:1", hexID("9"), map[string]string{selfupdate.LabelHelper: "x"})

	v := imageUpdates(t, n)
	if !v.Stale || v.Running || !v.Checked.IsZero() || len(g.asked()) != 0 {
		t.Errorf("reading must not start a check: %+v", v)
	}
	v = checkNow(t, n)
	want := map[string]string{"web1": "", "web2": "", "api": "available", "db": "downloaded", "built": "", "copied": "", "pinned": "", "byid": ""}
	wantStates(t, v, want)
	if v.Stale || len(v.Failed) != 0 || v.Error != "" || v.Done != 3 || v.Total != 3 {
		t.Errorf("view %+v", v)
	}
	if v.Containers["db"].Image != h+"/db:16" {
		t.Errorf("db's image: %q", v.Containers["db"].Image)
	}
	if got, want := g.asked(), []string{"api:latest", "db:16", "web:1"}; !slices.Equal(got, want) {
		t.Errorf("asked %v, want %v", got, want)
	}

	// The answers survive a restart, in a private file.
	fi, err := os.Stat(filepath.Join(n.cfg.DataDir, "images.json"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("images.json: %v %v", fi, err)
	}
	n2 := &Node{dc: n.dc, cfg: n.cfg, bg: n.bg}
	wantStates(t, imageUpdates(t, n2), want)

	// Fresh answers are not asked for again by the page, only by the button.
	if v := imageCall(t, n2, http.MethodPost, "/images/check", `{"auto":true}`); v.Running || len(g.asked()) != 0 {
		t.Error("a fresh check ran again")
	}
	n2.imgs.res.Checked = time.Now().Add(-imgMaxAge - time.Minute)
	if v := imageCall(t, n2, http.MethodPost, "/images/check", `{"auto":true}`); !v.Running && v.Stale {
		t.Error("an old check did not run again")
	}
	checkNow(t, n2)
}

// TestImageStateAfterPull: the cached answers stay right when images change after the check,
// also when the image pulled since is newer than the one the check saw.
func TestImageStateAfterPull(t *testing.T) {
	n, d := imageNode(t)
	g := newImgRegistry(t)
	name := g.host + "/app:1"
	d.pull(hexID("1"), name, g.host+"/app@"+hexID("a"))
	d.run("app", name, hexID("1"), nil)
	g.set("app:1", hexID("b"))
	wantStates(t, checkNow(t, n), map[string]string{"app": "available"})

	d.set(func() {
		d.pull(hexID("3"), name, g.host+"/app@"+hexID("c"))
		d.ctrs[0]["Image"] = hexID("1")
		d.config["app"] = name
	})
	wantStates(t, imageUpdates(t, n), map[string]string{"app": "downloaded"})

	d.set(func() {
		d.ctrs = nil
		d.run("app2", name, hexID("3"), nil)
	})
	wantStates(t, imageUpdates(t, n), map[string]string{"app2": ""})
}

// TestImagePullOfTheSameImage: the tag's index changed for another platform only. A pull
// then adds the new digest to the image that is already here, and there is nothing left to
// do for its containers. An older container still has to be created again.
func TestImagePullOfTheSameImage(t *testing.T) {
	n, d := imageNode(t)
	g := newImgRegistry(t)
	name, repo := g.host+"/app:1", g.host+"/app@"
	d.pull(hexID("1"), name, repo+hexID("a"))
	d.pull(hexID("2"), "", repo+hexID("9"))
	d.run("app", name, hexID("1"), nil)
	d.run("older", hexID("2"), hexID("2"), nil)
	d.config["older"] = name
	g.set("app:1", hexID("b"))
	wantStates(t, checkNow(t, n), map[string]string{"app": "available", "older": "available"})

	g.set("app:1", "HTTP 500") // a check that fails keeps what is needed to tell
	checkNow(t, n)
	d.set(func() { d.pull(hexID("1"), name, repo+hexID("a"), repo+hexID("b")) })
	wantStates(t, imageUpdates(t, n), map[string]string{"app": "", "older": "downloaded"})
}

// TestImageContainerdStore: there every image has a digest, so only the repositories it
// was pulled from tell a local build from a pulled image.
func TestImageContainerdStore(t *testing.T) {
	n, d := imageNode(t)
	g := newImgRegistry(t)
	h := g.host
	run := func(id, tag, imageID string, from ...string) {
		d.containerd(imageID, tag, append([]string{}, from...))
		d.run(id, tag, imageID, nil)
	}
	run("web", h+"/web:1", hexID("1"), h+"/web")
	run("api", h+"/api:1", hexID("2"), h+"/other", h+"/api")
	run("built", h+"/built:1", hexID("3"))
	run("copied", h+"/copied:1", hexID("4"), h+"/web")
	g.set("web:1", hexID("1"))
	g.set("api:1", hexID("a"))
	// Built again, but the container was not created again.
	d.containerd(hexID("5"), "", []string{})
	d.containerd(hexID("6"), h+"/rebuilt:1", []string{})
	d.run("rebuilt", hexID("5"), hexID("5"), nil)
	d.config["rebuilt"] = h + "/rebuilt:1"
	// A pull leaves the old image without a name, and so without a digest. The registry's
	// tag has gone back to that one for the second.
	for id, now := range map[string]string{"db": hexID("8"), "back": hexID("7")} {
		d.containerd(hexID("7"), "", []string{h + "/db", h + "/back"})
		d.containerd(hexID("8"), h+"/"+id+":1", []string{h + "/db", h + "/back"})
		d.run(id, hexID("7"), hexID("7"), nil)
		d.config[id] = h + "/" + id + ":1"
		g.set(id+":1", now)
	}

	v := checkNow(t, n)
	wantStates(t, v, map[string]string{"web": "", "api": "available", "built": "", "copied": "", "rebuilt": "", "db": "downloaded", "back": ""})
	if len(v.Failed) != 0 {
		t.Errorf("failed: %+v", v.Failed)
	}
	if got, want := g.asked(), []string{"api:1", "back:1", "db:1", "web:1"}; !slices.Equal(got, want) {
		t.Errorf("asked %v, want %v", got, want)
	}
}

// TestImageOfUnknownOrigin: before Docker 29.2 the containerd store does not say what was
// built here. Such images are asked about, and the reason names both cases.
func TestImageOfUnknownOrigin(t *testing.T) {
	n, d := imageNode(t)
	g := newImgRegistry(t)
	for i, app := range []string{"web", "gone", "denied"} {
		id := hexID(fmt.Sprint(i + 1))
		d.containerd(id, g.host+"/"+app+":1", nil)
		d.run(app, g.host+"/"+app+":1", id, nil)
	}
	g.set("web:1", hexID("a"))
	g.set("gone:1", "HTTP 404")
	g.set("denied:1", "HTTP 401")
	v := checkNow(t, n)
	wantStates(t, v, map[string]string{"web": "available", "gone": "", "denied": ""})
	if len(v.Failed) != 2 {
		t.Fatalf("failed: %+v", v.Failed)
	}
	for _, f := range v.Failed {
		if !strings.Contains(f.Reason, "built on this server") {
			t.Errorf("%s: %q", f.Image, f.Reason)
		}
	}
}

// TestImageLocalBuildReplaced: a pulled image took the name of an image that was built
// here, and the container still runs the build.
func TestImageLocalBuildReplaced(t *testing.T) {
	n, d := imageNode(t)
	g := newImgRegistry(t)
	name := g.host + "/app:1"
	d.pull(hexID("1"), "")
	d.pull(hexID("2"), name, g.host+"/app@"+hexID("a"))
	d.run("app", hexID("1"), hexID("1"), nil)
	d.config["app"] = name
	g.set("app:1", hexID("b"))
	wantStates(t, checkNow(t, n), map[string]string{"app": "available"})
	g.set("app:1", hexID("a"))
	wantStates(t, checkNow(t, n), map[string]string{"app": "downloaded"})
}

// TestImageTagMovedBack: the registry's tag went back to what the container runs, while a
// later image is on disk. The container is up to date.
func TestImageTagMovedBack(t *testing.T) {
	n, d := imageNode(t)
	g := newImgRegistry(t)
	d.pull(hexID("1"), "", g.host+"/app@"+hexID("a"))
	d.pull(hexID("2"), g.host+"/app:1", g.host+"/app@"+hexID("b"))
	d.run("app", hexID("1"), hexID("1"), nil)
	d.config["app"] = g.host + "/app:1"
	g.set("app:1", hexID("a"))
	wantStates(t, checkNow(t, n), map[string]string{"app": ""})
}

// TestImageCheckFailures: what cannot be checked is named, keeps what was known, and a
// registry that says 429 is left alone, by the next check too.
func TestImageCheckFailures(t *testing.T) {
	n, d := imageNode(t)
	g, busy := newImgRegistry(t), newImgRegistry(t)
	add := func(host, app, id string) {
		d.pull(hexID(id), host+"/"+app+":1", host+"/"+app+"@"+hexID("a"))
		d.run(app, host+"/"+app+":1", hexID(id), nil)
	}
	add(g.host, "private", "1")
	add(g.host, "gone", "2")
	add(busy.host, "one", "3")
	g.set("private:1", "HTTP 403")
	g.set("gone:1", "HTTP 404")
	busy.set("one:1", hexID("b"))
	wantStates(t, checkNow(t, n), map[string]string{"private": "", "gone": "", "one": "available"})
	busy.asked()

	busy.set("one:1", "HTTP 429")
	v := checkNow(t, n)
	wantStates(t, v, map[string]string{"private": "", "gone": "", "one": "available"})
	reasons := map[string]string{}
	for _, f := range v.Failed {
		reasons[f.Image] = f.Reason
		if limited := f.Image == busy.host+"/one:1"; limited != f.Until.After(time.Now()) {
			t.Errorf("%s: until %v", f.Image, f.Until)
		}
	}
	if len(reasons) != 3 || !strings.Contains(reasons[g.host+"/private:1"], "private?") ||
		!strings.Contains(reasons[g.host+"/gone:1"], "does not have") || reasons[busy.host+"/one:1"] != reasonLimit {
		t.Errorf("failed: %v", reasons)
	}
	if len(busy.asked()) != 1 {
		t.Error("the limited registry was not asked once")
	}

	add(busy.host, "two", "4")
	v = checkNow(t, &Node{dc: n.dc, cfg: n.cfg, bg: n.bg}) // after a restart too
	if got := busy.asked(); len(got) != 0 {
		t.Errorf("asked %v while the registry wants to be left alone", got)
	}
	if len(v.Failed) != 4 {
		t.Errorf("failed: %+v", v.Failed)
	}
}

func TestImageCheckRunsOnce(t *testing.T) {
	n, d := imageNode(t)
	g := newImgRegistry(t)
	g.wait = make(chan struct{})
	d.pull(hexID("1"), g.host+"/app:1", g.host+"/app@"+hexID("a"))
	d.run("app", g.host+"/app:1", hexID("1"), nil)
	g.set("app:1", hexID("a"))
	for range 3 {
		if v := imageCall(t, n, http.MethodPost, "/images/check", "{}"); !v.Running {
			t.Error("the request must answer while the check runs")
		}
	}
	close(g.wait)
	checkEnd(t, n)
	if got := g.asked(); len(got) != 1 {
		t.Errorf("asked %v, want one request", got)
	}
}

// TestImageCheckSkipsTheUnreachable: one bad image or registry does not stop the others.
func TestImageCheckSkipsTheUnreachable(t *testing.T) {
	n, d := imageNode(t)
	g := newImgRegistry(t)
	d.pull(hexID("1"), g.host+"/app:1", g.host+"/app@"+hexID("a"))
	d.run("app", g.host+"/app:1", hexID("1"), nil)
	g.set("app:1", hexID("b"))
	d.run("bad", g.host+"/bad:1", hexID("e"), nil)
	d.unreadable = hexID("e")
	dead, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead.Close()
	d.pull(hexID("2"), dead.Addr().String()+"/x:1", dead.Addr().String()+"/x@"+hexID("a"))
	d.run("x", dead.Addr().String()+"/x:1", hexID("2"), nil)

	v := checkNow(t, n)
	wantStates(t, v, map[string]string{"app": "available", "bad": "", "x": ""})
	if len(v.Failed) != 2 {
		t.Fatalf("failed: %+v", v.Failed)
	}
	for _, f := range v.Failed {
		want := "localhost"
		if f.Image == g.host+"/bad:1" {
			want = "Docker could not read"
		}
		if !strings.Contains(f.Reason, want) {
			t.Errorf("%s: %q", f.Image, f.Reason)
		}
	}
}

// manyImages runs count containers, each of its own image: app000, app001...
func manyImages(d *imgDocker, g *imgRegistry, count int, digest string) {
	for i := range count {
		app := fmt.Sprintf("app%03d", i)
		id := fmt.Sprintf("sha256:%064x", i+1)
		d.pull(id, g.host+"/"+app+":1", g.host+"/"+app+"@"+hexID("a"))
		d.run(app, g.host+"/"+app+":1", id, nil)
		g.tags[app+":1"] = digest
	}
}

// TestImageCheckDeadRegistry: a registry that is down is not asked once per image.
func TestImageCheckDeadRegistry(t *testing.T) {
	n, d := imageNode(t)
	g := newImgRegistry(t)
	manyImages(d, g, 40, "drop")
	v := checkNow(t, n)
	// The other workers can each have one more request on the way.
	if got := len(g.asked()); got > 2*imgParallel {
		t.Errorf("asked a dead registry %d times", got)
	}
	if len(v.Failed) != 40 || v.Done != 40 {
		t.Errorf("%d failed, %d done, want 40", len(v.Failed), v.Done)
	}
}

// TestImageCheckTwoBadImages: a registry that only fails for some images is not dead, also
// when those fail before it has answered for any other.
func TestImageCheckTwoBadImages(t *testing.T) {
	n, d := imageNode(t)
	g := newImgRegistry(t)
	manyImages(d, g, 40, hexID("a"))
	g.tags["app000:1"], g.tags["app001:1"] = "drop", "drop"
	g.wait = make(chan struct{}) // for the good ones only
	imageCall(t, n, http.MethodPost, "/images/check", "{}")
	waitDone(t, n, 2)
	close(g.wait)
	v := checkEnd(t, n)
	if len(v.Failed) != 2 {
		t.Errorf("%d failed, want the 2 bad ones", len(v.Failed))
	}
}

func waitDone(t *testing.T, n *Node, count int) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); imageUpdates(t, n).Done < count; {
		if time.Now().After(end) {
			t.Fatalf("%d images are not done", count)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// TestImageCheckManyBadImages: once a registry has answered, any number of images it fails
// for does not keep the others from being asked about.
func TestImageCheckManyBadImages(t *testing.T) {
	n, d := imageNode(t)
	g := newImgRegistry(t)
	const count = 4 * imgParallel
	manyImages(d, g, count, "drop")
	g.tags["app000:1"] = hexID("a")
	g.hold = make(chan struct{})
	imageCall(t, n, http.MethodPost, "/images/check", "{}")
	waitDone(t, n, 1)
	close(g.hold)
	v := checkEnd(t, n)
	// Go may send a request again when a connection it used before is closed.
	if got := len(slices.Compact(g.asked())); got != count || len(v.Failed) != count-1 {
		t.Errorf("asked about %d of %d, %d failed", got, count, len(v.Failed))
	}
}

// TestImageFromDockerHub: Docker writes Docker Hub's names in several ways.
func TestImageFromDockerHub(t *testing.T) {
	n, d := imageNode(t)
	for id, name := range map[string]string{hexID("1"): "nginx:1", hexID("2"): "demo/app:1"} {
		repo := docker.Repo(name)
		if !strings.Contains(repo, "/") {
			repo = "library/" + repo
		}
		d.containerd(id, name, []string{"docker.io/" + repo})
		ref, err := registry.Parse(name)
		if err != nil {
			t.Fatal(err)
		}
		if img, err := n.localImage(context.Background(), name, ref); err != nil || !slices.Equal(img.digests, []string{id}) {
			t.Errorf("%s: %+v, %v", name, img, err)
		}
	}
}

func TestImageCheckLimit(t *testing.T) {
	n, d := imageNode(t)
	g := newImgRegistry(t)
	manyImages(d, g, imgMax+2, hexID("a"))
	v := checkNow(t, n)
	if got := len(g.asked()); got != imgMax || v.Total != imgMax {
		t.Errorf("asked %d of %d, want %d", got, v.Total, imgMax)
	}
	if len(v.Failed) != 2 || !strings.Contains(v.Failed[0].Reason, "too many") {
		t.Errorf("failed: %+v", v.Failed)
	}
}

// TestImagePauseFromAWrongClock: a pause saved while the clock was years ahead does not
// keep the registry from being asked.
func TestImagePauseFromAWrongClock(t *testing.T) {
	n, d := imageNode(t)
	g := newImgRegistry(t)
	manyImages(d, g, 1, hexID("b"))
	b, _ := json.Marshal(imgResult{Paused: map[string]time.Time{g.host: time.Now().AddDate(4, 0, 0)}})
	if err := os.WriteFile(filepath.Join(n.cfg.DataDir, "images.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	v := checkNow(t, n)
	wantStates(t, v, map[string]string{"app000": "available"})
	if len(v.Failed) != 0 || len(n.imgs.res.Paused) != 0 {
		t.Errorf("failed %+v, paused %v", v.Failed, n.imgs.res.Paused)
	}
}

// TestImagePauseOfOneImage: only an image that was not asked about because of the pause
// says when it can be asked again. A private one stays private however long one waits.
func TestImagePauseOfOneImage(t *testing.T) {
	n, d := imageNode(t)
	for app, id := range map[string]string{"limited": "1", "private": "2"} {
		name := "registry.example.com/" + app + ":1"
		d.pull(hexID(id), name, docker.Repo(name)+"@"+hexID("a"))
		d.run(app, name, hexID(id), nil)
	}
	until := time.Now().Add(10 * time.Minute).UTC().Truncate(time.Second)
	b, _ := json.Marshal(imgResult{Checked: time.Now(), Paused: map[string]time.Time{"registry.example.com": until},
		Images: map[string]imgAnswer{"registry.example.com/limited:1": {Failed: reasonLimit}, "registry.example.com/private:1": {Failed: "private?"}}})
	if err := os.WriteFile(filepath.Join(n.cfg.DataDir, "images.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	v := imageUpdates(t, n)
	if len(v.Failed) != 2 || !v.Failed[0].Until.Equal(until) || !v.Failed[1].Until.IsZero() {
		t.Errorf("failed: %+v", v.Failed)
	}
}

// TestImageCheckDockerDown: a check that cannot start keeps the last answers and says so.
func TestImageCheckDockerDown(t *testing.T) {
	n, d := imageNode(t)
	if err := os.WriteFile(filepath.Join(n.cfg.DataDir, "images.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if v := imageUpdates(t, n); !v.Stale {
		t.Error("an unreadable file counts as no check")
	}
	d.set(func() { d.broken = true })
	n.imgs.running = true
	n.runImageCheck(registry.New(), imgResult{})
	d.set(func() { d.broken = false })
	if v := imageUpdates(t, n); v.Running || v.Error == "" || !v.Checked.IsZero() {
		t.Errorf("view %+v", v)
	}
}

// TestImageCheckTooLong: a check cut short by its time limit keeps its answers, says so,
// and counts as old, so the page asks again on the next visit instead of 12 hours later.
func TestImageCheckTooLong(t *testing.T) {
	defer func(d time.Duration) { imgTimeout = d }(imgTimeout)
	imgTimeout = 300 * time.Millisecond
	n, d := imageNode(t)
	g := newImgRegistry(t)
	manyImages(d, g, 3, hexID("a"))
	g.wait = make(chan struct{})
	t.Cleanup(func() { close(g.wait) }) // before the registry closes
	v := checkNow(t, n)
	if !v.Stale || !v.Checked.IsZero() || v.Error == "" {
		t.Errorf("stale %v, checked %v, error %q: want an old check that says why", v.Stale, v.Checked, v.Error)
	}
	if len(v.Failed) != 3 {
		t.Errorf("%d failed, want the 3 not asked about", len(v.Failed))
	}
	// The page's own request when it opens starts a new check.
	if v = imageCall(t, n, http.MethodPost, "/images/check", `{"auto":true}`); !v.Running {
		t.Error("the next visit does not check again")
	}
	checkEnd(t, n)
}
