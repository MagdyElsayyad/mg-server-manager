package node

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"servergate/internal/docker"
	"servergate/internal/httpx"
	"servergate/internal/registry"
	"servergate/internal/selfupdate"
	"servergate/internal/store"
)

// Says which containers run an image their tag has moved on from. It only looks: nothing
// is pulled or restarted. The registries are asked when someone opens the Containers page
// and the last answers are old, or presses the button; never in the background.

const (
	imgMaxAge   = 12 * time.Hour // older answers are asked for again when the page opens
	imgParallel = 4
	imgMax      = 300            // images in one check
	imgMaxPause = 24 * time.Hour // the longest wait a registry can ask for
)

// imgTimeout bounds one check. A variable for the tests.
var imgTimeout = 5 * time.Minute

type imgCheck struct {
	mu      sync.Mutex
	loaded  bool
	running bool
	done    int
	total   int
	err     string           // why the last check could not start
	res     imgResult        // replaced as a whole, never changed in place
	reg     *registry.Client // nil until the first check
}

// imgResult is what images.json holds.
type imgResult struct {
	Checked time.Time            `json:"checked"`
	Images  map[string]imgAnswer `json:"images,omitempty"` // by name:tag
	Paused  map[string]time.Time `json:"paused,omitempty"` // registries that asked to wait
}

type imgAnswer struct {
	// Old has the IDs of local images the tag no longer pointed to when it was checked.
	Old []string `json:"old,omitempty"`
	// Digest is what the tag pointed to then. It can only clear an image, never call one
	// old: an image pulled after the check may be newer than this.
	Digest string `json:"digest,omitempty"`
	Failed string `json:"failed,omitempty"` // why the registry could not be asked
}

func (r imgResult) stale() bool {
	age := time.Since(r.Checked)
	return age > imgMaxAge || age < 0 // the clock was set back
}

// ctrImage is a container with the image it runs and the name it asked for.
type ctrImage struct {
	id      string
	imageID string // what it runs, which can be older than what the tag names now
	ref     registry.Ref
	named   bool // false for an image given by ID or digest: that never changes
}

func (s *Node) containerImages(ctx context.Context) ([]ctrImage, error) {
	var list []struct {
		docker.Container
		ImageID string `json:"ImageID"`
	}
	if err := s.dc.Do(ctx, http.MethodGet, "/containers/json?all=1", nil, &list); err != nil {
		return nil, err
	}
	out := make([]ctrImage, 0, len(list))
	for _, c := range list {
		if c.ShortLived() || c.Labels[selfupdate.LabelHelper] != "" {
			continue
		}
		ci := ctrImage{id: c.ID, imageID: c.ImageID}
		name := c.Image
		// Docker lists the ID instead of the name once the tag names another image. The
		// container's own settings still have the name.
		if strings.HasPrefix(name, "sha256:") {
			if info, err := s.dc.Inspect(ctx, c.ID); err == nil {
				name = info.Config.Image
			}
		}
		if ref, err := registry.Parse(name); err == nil && ref.Digest == "" {
			ci.ref, ci.named = ref, true
		}
		out = append(out, ci)
	}
	return out, nil
}

// localImg is an image on this server.
type localImg struct {
	id      string
	digests []string // in the repository asked for; none for an image built here
	unsure  bool     // it may be built here: this Docker does not say
}

// localImage looks up an image by name or ID, with its digests in ref's repository.
func (s *Node) localImage(ctx context.Context, name string, ref registry.Ref) (localImg, error) {
	var img struct {
		docker.ImageJSON
		Identity *struct {
			Pull []struct{ Repository string } // where it was pulled from or pushed to
		}
	}
	path := "/images/" + strings.ReplaceAll(url.PathEscape(name), "%2F", "/") + "/json"
	if err := s.dc.Do(ctx, http.MethodGet, path, nil, &img); docker.IsNotFound(err) {
		return localImg{}, nil
	} else if err != nil {
		return localImg{}, err
	}
	out := localImg{id: img.ID}
	for _, d := range img.RepoDigests {
		if r, err := registry.Parse(d); err == nil && r.Digest != "" && r.Repo() == ref.Repo() {
			out.digests = append(out.digests, r.Digest)
		}
	}
	// Docker's containerd store, where the ID is the digest, gives every name a digest,
	// also one that was only built or tagged here. Since Docker 29.2 it says as well
	// which repositories really have the image.
	if !slices.Contains(out.digests, img.ID) {
		return out, nil
	}
	if img.Identity == nil {
		out.unsure = true
		return out, nil
	}
	for _, p := range img.Identity.Pull {
		if r, err := registry.Parse(p.Repository); err == nil && r.Repo() == ref.Repo() {
			return out, nil
		}
	}
	out.digests = nil
	return out, nil
}

// ---- API ------------------------------------------------------------------------

type imgFailure struct {
	Image  string    `json:"image"`
	Reason string    `json:"reason"`
	Until  time.Time `json:"until,omitzero"` // when the registry may be asked again
}

type ctrUpdate struct {
	Image string `json:"image,omitempty"`
	// State is "available" when the tag points to a newer image, "downloaded" when that
	// image is on the server and the container only has to be created again.
	State string `json:"state,omitempty"`
}

type imagesView struct {
	Running    bool                 `json:"running"`
	Done       int                  `json:"done"`
	Total      int                  `json:"total"`
	Checked    time.Time            `json:"checked,omitzero"`
	Stale      bool                 `json:"stale"`
	Error      string               `json:"error,omitempty"`
	Containers map[string]ctrUpdate `json:"containers"` // every container, by ID
	Failed     []imgFailure         `json:"failed"`
}

func (s *Node) imagesView(ctx context.Context) (*imagesView, error) {
	u := &s.imgs
	u.mu.Lock()
	s.loadImages()
	res := u.res
	v := &imagesView{Running: u.running, Done: u.done, Total: u.total, Checked: res.Checked,
		Stale: res.stale(), Error: u.err, Containers: map[string]ctrUpdate{}, Failed: []imgFailure{}}
	u.mu.Unlock()

	ctrs, err := s.containerImages(ctx)
	if err != nil {
		return nil, err
	}
	tags := map[string]localImg{}
	for _, c := range ctrs {
		if !c.named {
			v.Containers[c.id] = ctrUpdate{}
			continue
		}
		name := c.ref.String()
		ans := res.Images[name]
		tag, seen := tags[name]
		if !seen {
			// An image Docker cannot read right now gets no badge; the others still do.
			tag, _ = s.localImage(ctx, name, c.ref)
			tags[name] = tag
			if ans.Failed != "" {
				f := imgFailure{Image: name, Reason: ans.Failed}
				if t := res.Paused[c.ref.Host]; ans.Failed == reasonLimit && t.After(time.Now()) {
					f.Until = t
				}
				v.Failed = append(v.Failed, f)
			}
		}
		// A pull can add the new digest to the image that is already here: only its index
		// changed, for another platform. The container then has nothing to update to.
		old := func(id string) bool {
			return slices.Contains(ans.Old, id) && !(id == tag.id && slices.Contains(tag.digests, ans.Digest))
		}
		cu := ctrUpdate{Image: name}
		switch {
		case c.imageID != "" && len(tag.digests) > 0 && tag.id != c.imageID && !old(tag.id):
			cu.State = "downloaded"
		case old(c.imageID):
			cu.State = "available"
		}
		v.Containers[c.id] = cu
	}
	sort.Slice(v.Failed, func(i, j int) bool { return v.Failed[i].Image < v.Failed[j].Image })
	return v, nil
}

func (s *Node) getImageUpdates(w http.ResponseWriter, r *http.Request) {
	v, err := s.imagesView(r.Context())
	if err != nil {
		httpx.WriteFail(w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, v)
}

// postImageCheck starts a check and answers at once. While one runs it starts no other;
// with "auto", the page's own request when it opens, only when the last one is old.
func (s *Node) postImageCheck(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Auto bool `json:"auto"`
	}
	if err := httpx.ReadJSON(r, &in); err != nil {
		httpx.WriteErr(w, http.StatusBadRequest, err.Error())
		return
	}
	u := &s.imgs
	u.mu.Lock()
	s.loadImages()
	if !u.running && (!in.Auto || u.res.stale()) {
		u.running, u.done, u.total, u.err = true, 0, 0, ""
		if u.reg == nil {
			u.reg = registry.New()
		}
		go s.runImageCheck(u.reg, u.res)
	}
	u.mu.Unlock()
	v, err := s.imagesView(r.Context())
	if err != nil {
		httpx.WriteFail(w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusAccepted, v)
}

// ---- the check -------------------------------------------------------------------

func (s *Node) imagesFile() string { return filepath.Join(s.cfg.DataDir, "images.json") }

// loadImages reads the last answers once. The caller holds the lock.
func (s *Node) loadImages() {
	u := &s.imgs
	if u.loaded {
		return
	}
	u.loaded = true
	b, err := os.ReadFile(s.imagesFile())
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	var res imgResult
	if err == nil {
		err = json.Unmarshal(b, &res)
	}
	if err != nil {
		log.Printf("images: cannot read the last check, it will run again: %v", err)
		return
	}
	u.res = res
}

func (s *Node) runImageCheck(reg *registry.Client, prev imgResult) {
	ctx, cancel := context.WithTimeout(s.bg, imgTimeout)
	defer cancel()
	res, err := s.checkImages(ctx, reg, prev)
	reg.Close()
	// Cut short by the time limit: keep what was learnt, but not as a full check, so the
	// next visit asks again instead of 12 hours later.
	tooLong := err == nil && ctx.Err() != nil && s.bg.Err() == nil
	if tooLong {
		res.Checked = time.Time{}
	}
	if err == nil && s.bg.Err() == nil { // not cut short by a shutdown
		b, _ := json.Marshal(res)
		if werr := store.WriteFileAtomic(s.imagesFile(), b, 0o600); werr != nil {
			log.Printf("images: cannot save the check: %v", werr)
		}
	}
	u := &s.imgs
	u.mu.Lock()
	defer u.mu.Unlock()
	u.running = false
	if err != nil {
		log.Printf("images: %v", err)
		u.err = "Docker did not list the containers"
		return
	}
	u.res = res
	if tooLong {
		u.err = "it took longer than 5 minutes; the images it did not get to are listed below"
	}
}

type imgJob struct {
	name    string
	ref     registry.Ref
	tagID   string              // the image the tag names on this server
	digests map[string][]string // by image ID: the tag's image and those containers run
	unread  bool                // Docker could not say what an image is
	unsure  bool                // it may be built here
}

// old returns the local images a tag that points to digest has left behind.
func (j *imgJob) old(digest string) []string {
	var out []string
	for id, ds := range j.digests {
		// With Docker's containerd store the ID is the digest itself.
		if id == digest || slices.Contains(ds, digest) {
			continue
		}
		// Without a digest it was built here and there is nothing to compare, unless a
		// pulled image has taken its name since.
		if len(ds) > 0 || id != j.tagID && len(j.digests[j.tagID]) > 0 {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

func (j *imgJob) pulled() bool {
	for _, ds := range j.digests {
		if len(ds) > 0 {
			return true
		}
	}
	return false
}

// imageJobs lists every image to ask about, each once. Images built on this server are
// left out: no registry knows them.
func (s *Node) imageJobs(ctx context.Context) ([]*imgJob, error) {
	ctrs, err := s.containerImages(ctx)
	if err != nil {
		return nil, err
	}
	byName := map[string]*imgJob{}
	for _, c := range ctrs {
		if !c.named {
			continue
		}
		name := c.ref.String()
		j := byName[name]
		if j == nil {
			j = &imgJob{name: name, ref: c.ref, digests: map[string][]string{}}
			byName[name] = j
			img, err := s.localImage(ctx, name, c.ref)
			if err != nil {
				j.unread = true
			} else if img.id != "" {
				j.tagID, j.digests[img.id], j.unsure = img.id, img.digests, img.unsure
			}
		}
		if _, ok := j.digests[c.imageID]; !ok && c.imageID != "" {
			img, err := s.localImage(ctx, c.imageID, c.ref)
			if err != nil {
				j.unread = true
			}
			j.digests[c.imageID] = img.digests
			j.unsure = j.unsure || img.unsure
		}
	}
	jobs := []*imgJob{}
	for _, j := range byName {
		if j.unread || j.pulled() {
			jobs = append(jobs, j)
		}
	}
	sort.Slice(jobs, func(a, b int) bool { return jobs[a].name < jobs[b].name })
	return jobs, nil
}

func (s *Node) checkImages(ctx context.Context, reg *registry.Client, prev imgResult) (imgResult, error) {
	res := imgResult{Images: map[string]imgAnswer{}, Paused: map[string]time.Time{}}
	jobs, err := s.imageJobs(ctx)
	if err != nil {
		return res, err
	}
	for h, t := range prev.Paused {
		// One further ahead was saved while the clock was wrong.
		if d := time.Until(t); d > 0 && d <= imgMaxPause {
			res.Paused[h] = t
		}
	}
	// What was outdated stays so when the registry cannot be asked this time.
	failed := func(j *imgJob, why string) {
		ans := prev.Images[j.name]
		ans.Failed = why
		res.Images[j.name] = ans
	}
	jobs = slices.DeleteFunc(jobs, func(j *imgJob) bool {
		if j.unread {
			failed(j, "Docker could not read the local image")
		}
		return j.unread
	})
	if len(jobs) > imgMax {
		for _, j := range jobs[imgMax:] {
			failed(j, "too many images for one check")
		}
		jobs = jobs[:imgMax]
	}
	u := &s.imgs
	u.mu.Lock()
	u.total = len(jobs)
	u.mu.Unlock()

	var mu sync.Mutex // guards res, silent and alive
	silent, alive := map[string]int{}, map[string]bool{}
	ask := func(j *imgJob) {
		host := j.ref.Host
		mu.Lock()
		_, paused := res.Paused[host]
		// Do not wait for a dead registry once per image. One that answered anything is not
		// dead: only some of its images fail.
		skip := paused || !alive[host] && silent[host] >= imgParallel
		if paused {
			failed(j, reasonLimit)
		} else if skip {
			failed(j, reason(registry.ErrUnreachable, j))
		}
		mu.Unlock()
		if skip {
			return
		}
		digest, err := reg.Digest(ctx, j.ref)
		mu.Lock()
		defer mu.Unlock()
		if errors.Is(err, registry.ErrUnreachable) {
			silent[host]++
		} else {
			alive[host] = true
		}
		if err == nil {
			res.Images[j.name] = imgAnswer{Old: j.old(digest), Digest: digest}
			return
		}
		var limit *registry.LimitError
		if errors.As(err, &limit) {
			res.Paused[host] = time.Now().Add(limit.Wait)
		}
		failed(j, reason(err, j))
	}

	queue := make(chan *imgJob)
	var wg sync.WaitGroup
	for range min(imgParallel, len(jobs)) {
		wg.Go(func() {
			for j := range queue {
				ask(j)
				u.mu.Lock()
				u.done++
				u.mu.Unlock()
			}
		})
	}
	for _, j := range jobs {
		queue <- j
	}
	close(queue)
	wg.Wait()
	res.Checked = time.Now()
	return res, nil
}

const reasonLimit = "the registry asked to wait before asking again"

// reason says in plain words why a registry could not be asked about an image.
func reason(err error, j *imgJob) string {
	var limit *registry.LimitError
	switch {
	case errors.As(err, &limit):
		return reasonLimit
	case j.unsure && (errors.Is(err, registry.ErrPrivate) || errors.Is(err, registry.ErrNotFound)):
		return "the registry does not show it: private, or built on this server"
	case errors.Is(err, registry.ErrPrivate):
		return "private? The gate asks without signing in"
	case errors.Is(err, registry.ErrNotFound):
		return "the registry does not have this tag, or it is private"
	case errors.Is(err, registry.ErrUnreachable) && j.ref.Local():
		return "the gate cannot reach a registry on localhost from inside its container"
	case errors.Is(err, registry.ErrUnreachable):
		return "the registry did not answer"
	case errors.Is(err, registry.ErrInsecure):
		return "the registry has no HTTPS certificate the gate trusts"
	}
	return "the registry's answer could not be used"
}
