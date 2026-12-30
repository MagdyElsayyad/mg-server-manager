package compose

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"time"

	"servergate/internal/docker"
)

const (
	// HelperCommand is the subcommand both binaries read files with, in a helper container.
	HelperCommand = "compose-helper"
	helperRoot    = "/host"
	jobKind       = "compose" // the value of docker.LabelJob
)

type helperAnswer struct {
	Info  *Info  `json:"info,omitempty"`
	Error string `json:"error,omitempty"`
}

// ReadHost reads the project's files below hostRoot. The gate runs without capabilities,
// so it cannot look into folders closed to others, such as most home folders: those are
// read by a helper made from image (this container's own), which may read any file, has
// the host read-only and no network.
func ReadHost(ctx context.Context, dc *docker.Client, hostRoot string, image func(context.Context) (string, error), s Source) (*Info, error) {
	in, err := Read(hostRoot, s)
	if !errors.Is(err, fs.ErrPermission) && !errors.Is(err, errNoRoot) {
		return in, err
	}
	img, err := image(ctx)
	if err != nil {
		return nil, err
	}
	return readInHelper(ctx, dc, img, s)
}

func helperBody(image string, s Source) map[string]any {
	src, _ := json.Marshal(s)
	return map[string]any{
		"Image":  image,
		"Labels": map[string]string{docker.LabelJob: jobKind},
		"Cmd":    []string{HelperCommand, string(src)},
		// The image's health check asks the gate's port, which the helper has not got.
		"Healthcheck": map[string]any{"Test": []string{"NONE"}},
		"HostConfig": map[string]any{
			"Mounts":         []map[string]any{{"Type": "bind", "Source": "/", "Target": helperRoot, "ReadOnly": true}},
			"NetworkMode":    "none",
			"ReadonlyRootfs": true,
			"CapDrop":        []string{"ALL"},
			"CapAdd":         []string{"DAC_READ_SEARCH"},
			"SecurityOpt":    []string{"no-new-privileges:true"},
			"Memory":         128 << 20,
			"LogConfig":      map[string]any{"Type": "json-file", "Config": map[string]string{"max-size": "50m"}},
		},
	}
}

func readInHelper(ctx context.Context, dc *docker.Client, image string, s Source) (*Info, error) {
	id, err := dc.Create(ctx, fmt.Sprintf("mg-compose-read-%d", time.Now().UnixNano()), helperBody(image, s))
	if err != nil {
		return nil, fmt.Errorf("creating the helper that reads the file: %w", err)
	}
	defer func() {
		// Not for long: the request may be out of time already. adopt removes what stays.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		_ = dc.ForceRemove(ctx, id)
	}()
	if err := dc.Action(ctx, id, "start"); err != nil {
		return nil, fmt.Errorf("starting the helper that reads the file: %w", err)
	}
	for {
		c, err := dc.Inspect(ctx, id)
		if err != nil {
			return nil, err
		}
		if !active(c.State.Status) {
			break
		}
		select {
		case <-ctx.Done():
			return nil, errors.New("reading the file took too long")
		case <-time.After(100 * time.Millisecond):
		}
	}
	rc, err := dc.Logs(ctx, id, 100000, false, false)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	// JSON can take several bytes for one of the file's.
	var a helperAnswer
	if err := json.NewDecoder(io.LimitReader(rc, 6*maxFiles*MaxFile)).Decode(&a); err != nil {
		return nil, errors.New("the helper that reads the file gave no answer")
	}
	if a.Error != "" {
		return nil, errors.New(a.Error)
	}
	if a.Info == nil || len(a.Info.Files) != len(s.Files) {
		return nil, errors.New("the helper that reads the file gave no answer")
	}
	return a.Info, nil
}

// RunHelper is the compose-helper command. It answers with one line of JSON.
func RunHelper(args []string) int {
	var s Source
	if len(args) != 1 || json.NewDecoder(strings.NewReader(args[0])).Decode(&s) != nil {
		return 2
	}
	return helperRead(os.Stdout, helperRoot, s)
}

func helperRead(w io.Writer, hostRoot string, s Source) int {
	var a helperAnswer
	var err error
	if a.Info, err = Read(hostRoot, s); err != nil {
		a.Error = "The gate may not read " + s.Dir + " on this server: " + reason(err)
	}
	_ = json.NewEncoder(w).Encode(a)
	return 0
}
