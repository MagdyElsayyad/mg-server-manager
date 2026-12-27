package node

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"servergate/internal/docker"
	"servergate/internal/httpx"
	"servergate/internal/selfupdate"
)

// Updating this node's own container from the panel: check pulls the image it was
// started from and says whether it is newer; apply also hands over to the update
// helper, which restarts this container on the new image (see package selfupdate).

// Update states.
const (
	updIdle       = ""
	updChecking   = "checking"   // pulling the image to compare
	updUpToDate   = "up-to-date" // the pulled image is the one running
	updAvailable  = "available"  // a newer image is pulled, not running yet
	updRestarting = "restarting" // the helper is replacing this container
	updFailed     = "failed"
)

type updater struct {
	mu      sync.Mutex
	state   string
	message string
	latest  string // version of the pulled image
	checked time.Time
	last    *selfupdate.Result
}

type updateView struct {
	Version string             `json:"version"`
	// Started is when this process started: the panel sees from a new value that the
	// node restarted, even when the restart was too quick for a poll to catch.
	Started time.Time          `json:"started"`
	Image   string             `json:"image,omitempty"`
	State   string             `json:"state"`
	Message string             `json:"message,omitempty"`
	Latest  string             `json:"latest,omitempty"`
	Checked time.Time          `json:"checked,omitzero"`
	Last    *selfupdate.Result `json:"last,omitempty"`
}

func (s *Node) updateView() updateView {
	u := &s.upd
	u.mu.Lock()
	defer u.mu.Unlock()
	v := updateView{Version: s.version, Started: s.started, State: u.state, Message: u.message, Latest: u.latest, Checked: u.checked, Last: u.last}
	if self, err := s.dc.Inspect(context.Background(), s.selfID); err == nil {
		v.Image = self.Config.Image
	}
	return v
}

func (s *Node) getUpdate(w http.ResponseWriter, r *http.Request) {
	httpx.WriteJSON(w, http.StatusOK, s.updateView())
}

func (s *Node) postUpdate(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Action string `json:"action"`
	}
	if err := httpx.ReadJSON(r, &in); err != nil {
		httpx.WriteErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if in.Action != "check" && in.Action != "apply" {
		httpx.WriteErr(w, http.StatusBadRequest, `action must be "check" or "apply"`)
		return
	}
	u := &s.upd
	u.mu.Lock()
	if u.state == updChecking || u.state == updRestarting {
		u.mu.Unlock()
		httpx.WriteErr(w, http.StatusConflict, "an update check or update is already running")
		return
	}
	u.state, u.message = updChecking, "Downloading the newest image"
	u.mu.Unlock()
	log.Printf("update: %s asked to %s", user(r), in.Action)
	go s.runUpdate(in.Action == "apply")
	httpx.WriteJSON(w, http.StatusAccepted, s.updateView())
}

func (s *Node) setUpdate(state, msg, latest string) {
	u := &s.upd
	u.mu.Lock()
	defer u.mu.Unlock()
	u.state, u.message = state, msg
	if latest != "" {
		u.latest = latest
	}
	if state != updRestarting {
		u.checked = time.Now()
	}
}

func (s *Node) runUpdate(apply bool) {
	ctx, cancel := context.WithTimeout(s.bg, 15*time.Minute)
	defer cancel()
	state, msg, latest, helper, err := s.update(ctx, apply)
	if err != nil {
		log.Printf("update: %v", err)
		s.setUpdate(updFailed, err.Error(), "")
		return
	}
	log.Printf("update: %s", msg)
	s.setUpdate(state, msg, latest)
	if helper != "" {
		s.watchHelper(ctx, helper)
	}
}

// watchHelper notices a helper that ends while this process still runs: it never got
// as far as stopping this container, so nothing changed and the update failed.
func (s *Node) watchHelper(ctx context.Context, id string) {
	for range 60 {
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
		c, err := s.dc.Inspect(ctx, id)
		if err != nil || c.State.Running || c.State.Status == "created" {
			continue
		}
		res := selfupdate.ReadResult(ctx, s.dc, id)
		_ = s.dc.ForceRemove(ctx, id)
		log.Printf("update: the helper stopped before it restarted this container: %s", res.Message)
		s.setUpdate(updFailed, "The update helper stopped before it restarted anything: "+res.Message, "")
		s.upd.mu.Lock()
		s.upd.last = res
		s.upd.mu.Unlock()
		return
	}
}

func (s *Node) update(ctx context.Context, apply bool) (state, msg, latest, helper string, err error) {
	self, err := s.dc.Inspect(ctx, s.selfID)
	if err != nil {
		return "", "", "", "", fmt.Errorf("cannot find this container in Docker (%v): update it on the server with docker compose pull && docker compose up -d", err)
	}
	ref := self.Config.Image
	if ref == "" || strings.HasPrefix(ref, "sha256:") {
		return "", "", "", "", errors.New("this container was started from an image ID, not a name: set GATE_IMAGE in .env to update from here")
	}
	sock, err := s.hostSocket(ctx)
	if err != nil {
		return "", "", "", "", err
	}
	// Keep the running image findable once its tag moves to the newer pull.
	prevRef := docker.Repo(ref) + ":" + selfupdate.PreviousTag
	tagged := false
	if err := s.dc.Tag(ctx, self.Image, docker.Repo(ref), selfupdate.PreviousTag); err != nil {
		log.Printf("update: cannot tag the running image: %v", err)
	} else {
		tagged = true
	}
	// Drop it again only while ref still names the running image: with a newer pull
	// already downloaded, it is the running image's only name.
	untagPrev := func() {
		if !tagged {
			return
		}
		uctx := context.WithoutCancel(ctx)
		if cur, err := s.dc.ImageInspect(uctx, ref); err == nil && cur.ID == self.Image {
			_ = s.dc.Untag(uctx, prevRef)
		}
	}
	if err := s.dc.PullImage(ctx, ref); err != nil {
		untagPrev()
		return "", "", "", "", fmt.Errorf("could not download %s: %v. A server whose image is built on the server itself cannot update from here: rebuild it there", ref, err)
	}
	img, err := s.dc.ImageInspect(ctx, ref)
	if err != nil {
		return "", "", "", "", fmt.Errorf("the download of %s worked, but Docker cannot find it: %v", ref, err)
	}
	latest = imageVersion(img)
	if img.ID == self.Image {
		untagPrev()
		return updUpToDate, "Already running the newest image (" + latest + ")", latest, "", nil
	}
	if !apply {
		return updAvailable, latest + " is ready to install", latest, "", nil
	}
	helper, err = selfupdate.Launch(ctx, s.dc, self, img.ID, ref, sock)
	if err != nil {
		return "", "", "", "", err
	}
	return updRestarting, "Restarting on " + latest, latest, helper, nil
}

// imageVersion names an image the way the panel shows versions: its version label
// (sha-<commit> from CI), else its commit, else its short ID.
func imageVersion(img *docker.ImageJSON) string {
	l := img.Config.Labels
	if v := l["org.opencontainers.image.version"]; v != "" && v != "latest" {
		return v
	}
	if v := l["org.opencontainers.image.revision"]; len(v) >= 7 {
		return "sha-" + v[:7]
	}
	id := strings.TrimPrefix(img.ID, "sha256:")
	if len(id) > 12 {
		id = id[:12]
	}
	return id
}

// collectUpdate reads how the last update ended, once the helper has finished.
func (s *Node) collectUpdate() {
	ctx, cancel := context.WithTimeout(s.bg, 6*time.Minute)
	defer cancel()
	self, err := s.dc.Inspect(ctx, s.selfID)
	if err != nil {
		return
	}
	res, err := selfupdate.Collect(ctx, s.dc, strings.TrimPrefix(self.Name, "/"))
	if err != nil {
		log.Printf("update: reading the last update's result: %v", err)
	}
	if res == nil {
		return
	}
	if res.OK {
		log.Printf("update: done, now running %s", s.version)
	} else {
		log.Printf("update: the last update failed: %s", res.Message)
	}
	s.upd.mu.Lock()
	s.upd.last = res
	s.upd.mu.Unlock()
}
