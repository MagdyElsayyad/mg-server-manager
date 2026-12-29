package pm2

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"servergate/internal/docker"
)

const (
	// HelperCommand is the subcommand both binaries run the helper with.
	HelperCommand = "pm2-helper"
	helperHome    = "/pm2"
)

// Daemon is a PM2 daemon found on the host.
type Daemon struct {
	PID  int    `json:"pid"`
	UID  int    `json:"uid"`
	GID  int    `json:"gid"`
	Home string `json:"home"` // PM2_HOME, as the daemon states it in its process title
}

// Request is one thing to ask the daemon: "list", or an action on one app.
type Request struct {
	Action string
	ID     int
	Name   string
}

type answer struct {
	Apps  []App  `json:"apps,omitempty"`
	Error string `json:"error,omitempty"`
}

// Call runs the request in a helper container made from image and returns PM2's apps
// (for "list"). The process title Home comes from can be set by any user of the host;
// the helper has only that user's own rights, so a false one gains nothing.
func Call(ctx context.Context, dc *docker.Client, image string, d Daemon, rq Request) ([]App, error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	// A gate stopped in the middle of a request leaves its helper behind.
	if old, err := dc.ContainersWithLabel(ctx, docker.LabelPM2, ""); err == nil {
		for _, c := range old {
			if time.Since(time.Unix(c.Created, 0)) > 5*time.Minute {
				_ = dc.ForceRemove(ctx, c.ID)
			}
		}
	}
	id, err := dc.Create(ctx, fmt.Sprintf("mg-gate-pm2-%d", time.Now().UnixNano()), createBody(image, d, rq))
	if err != nil {
		return nil, fmt.Errorf("creating the PM2 helper: %w", err)
	}
	defer func() { _ = dc.ForceRemove(context.WithoutCancel(ctx), id) }()
	if err := dc.Action(ctx, id, "start"); err != nil {
		return nil, fmt.Errorf("starting the PM2 helper: %w", err)
	}
	for {
		c, err := dc.Inspect(ctx, id)
		if err != nil {
			return nil, err
		}
		if !c.State.Running && c.State.Status != "created" {
			break
		}
		select {
		case <-ctx.Done():
			return nil, errors.New("PM2 took too long to answer")
		case <-time.After(100 * time.Millisecond):
		}
	}
	rc, err := dc.Logs(ctx, id, 100, false, false)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	out, err := io.ReadAll(io.LimitReader(rc, 4<<20))
	if err != nil {
		return nil, err
	}
	var a answer
	if err := json.Unmarshal(out, &a); err != nil {
		return nil, fmt.Errorf("the PM2 helper failed: %s", strings.TrimSpace(string(out[:min(len(out), 300)])))
	}
	if a.Error != "" {
		return nil, errors.New(a.Error)
	}
	return a.Apps, nil
}

func createBody(image string, d Daemon, rq Request) map[string]any {
	return map[string]any{
		"Image":  image,
		"Labels": map[string]string{docker.LabelPM2: rq.Action},
		"Cmd":    []string{HelperCommand, "-action", rq.Action, "-id", strconv.Itoa(rq.ID), "-name", rq.Name},
		"User":   fmt.Sprintf("%d:%d", d.UID, d.GID), // without a group Docker picks root's
		// The image's health check asks the gate's port, which the helper has not got.
		"Healthcheck": map[string]any{"Test": []string{"NONE"}},
		"HostConfig": map[string]any{
			// A mount, not a bind string: Docker would create a missing folder for the latter.
			"Mounts":         []map[string]any{{"Type": "bind", "Source": d.Home, "Target": helperHome, "ReadOnly": true}},
			"NetworkMode":    "none",
			"ReadonlyRootfs": true,
			"CapDrop":        []string{"ALL"},
			"SecurityOpt":    []string{"no-new-privileges:true"},
			"Memory":         128 << 20,
			"LogConfig":      map[string]any{"Type": "json-file", "Config": map[string]string{"max-size": "5m"}},
		},
	}
}

// Run is the pm2-helper command. It answers with one line of JSON.
func Run(args []string) int {
	fs := flag.NewFlagSet(HelperCommand, flag.ContinueOnError)
	action := fs.String("action", "list", "list, restart, stop, start or delete")
	id := fs.Int("id", -1, "the app's PM2 id")
	name := fs.String("name", "", "the app's name")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	var a answer
	var err error
	if socket := helperHome + "/rpc.sock"; *action == "list" {
		a.Apps, err = list(socket)
	} else {
		err = act(socket, *action, *id, *name)
	}
	if err != nil {
		a.Error = err.Error()
	}
	_ = json.NewEncoder(os.Stdout).Encode(a)
	return 0
}
