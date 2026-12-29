package nginx

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"servergate/deploy"
	"servergate/internal/docker"
	"servergate/internal/selfupdate"
)

// The bundled nginx reads its nginx.conf from the gate's folder on the host, where
// setup wrote it. An update of the gate replaces only the gate's container, so the gate
// brings that file up to date itself: only when it is exactly as an earlier release
// wrote it. A file someone edited, and an nginx the gate did not bring, stay as they are.

// oldConfs are the sha256 of every nginx.conf released before the current one, with LF
// line endings. When deploy/nginx.conf changes, the released file's hash goes in here.
var oldConfs = []string{
	"0913935d62ad028810eee336f12441608c1093f7dff1def3ae54a68ef79cf943", // until 2026-12-29
}

const (
	// ConfHelperCommand is the subcommand both binaries run the conf helper with.
	ConfHelperCommand = "write-nginx-conf"
	confInNginx       = "/etc/nginx/nginx.conf"
	confInHelper      = "/nginx.conf"
	confEnvOld        = "GATE_CONF_OLD" // hash the file must have
	confEnvNew        = "GATE_CONF_NEW" // content to write
	confHelperWait    = 30 * time.Second
)

// States of the bundled nginx.conf; "" when nginx is not the gate's own.
const (
	confCurrent  = "current"
	confOutdated = "outdated" // an earlier release's, not replaced yet
	confEdited   = "edited"
)

// normalConf drops the CR an image built from a Windows checkout has in the file.
func normalConf(b []byte) []byte { return bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n")) }

func confHash(b []byte) string {
	h := sha256.Sum256(normalConf(b))
	return hex.EncodeToString(h[:])
}

func confState(b []byte) string {
	switch h := confHash(b); {
	case h == confHash(deploy.NginxConf):
		return confCurrent
	case slices.Contains(oldConfs, h):
		return confOutdated
	}
	return confEdited
}

// bundledConf returns the host path of nginx's nginx.conf when it is the one setup
// wrote: the file next to the state folder the gate's vhosts are in. "" otherwise.
func (m *Manager) bundledConf(ng, self *docker.ContainerJSON) string {
	vhosts := ""
	for _, mt := range self.Mounts {
		if filepath.ToSlash(filepath.Clean(mt.Destination)) == filepath.ToSlash(filepath.Clean(m.cfg.VhostDir)) {
			vhosts = path.Clean(mt.Source)
		}
	}
	if !strings.HasSuffix(vhosts, "/state/vhosts") {
		return ""
	}
	want := strings.TrimSuffix(vhosts, "/state/vhosts") + "/nginx.conf"
	for _, mt := range ng.Mounts {
		if mt.Type == "bind" && path.Clean(mt.Destination) == confInNginx && path.Clean(mt.Source) == want {
			return want
		}
	}
	return ""
}

func (m *Manager) readConf(ctx context.Context) ([]byte, error) {
	out, code, err := m.exec(ctx, "cat", confInNginx)
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, fmt.Errorf("cannot read nginx.conf: %s", strings.TrimSpace(out))
	}
	return []byte(out), nil
}

func (m *Manager) setConfError(err error) {
	m.upMu.Lock()
	defer m.upMu.Unlock()
	m.confErr = ""
	if err != nil {
		m.confErr = err.Error()
	}
}

// UpdateConf replaces the bundled nginx's nginx.conf when it is an earlier release's,
// and reloads nginx, which applies it without dropping connections. The new file is
// tested before it is written; if nginx still refuses it, the old one is put back.
func (m *Manager) UpdateConf(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	err := m.updateConf(ctx)
	m.setConfError(err)
	return err
}

func (m *Manager) updateConf(ctx context.Context) error {
	ng, err := m.nginx(ctx)
	if err != nil {
		return err
	}
	host, _ := os.Hostname()
	self, err := m.dc.Inspect(ctx, host)
	if err != nil {
		return nil // the gate does not run in Docker, so it brought no nginx
	}
	file := m.bundledConf(ng, self)
	if file == "" {
		return nil
	}
	old, err := m.readConf(ctx)
	if err != nil {
		return err
	}
	if confState(old) != confOutdated {
		return nil
	}
	next := normalConf(deploy.NginxConf)
	out, code, err := m.exec(ctx, "sh", "-c",
		`f=$(mktemp) && printf %s "$1" >"$f" && nginx -t -c "$f"; r=$?; rm -f "$f"; exit $r`, "sh", string(next))
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("the new nginx.conf was not installed: %w", &TestError{Output: strings.TrimSpace(out)})
	}
	if err := m.writeConf(ctx, self.Image, file, old, next); err != nil {
		return fmt.Errorf("the new nginx.conf was not installed: %w", err)
	}
	// An editor that replaced the file left nginx's mount on the previous one.
	if now, err := m.readConf(ctx); err == nil && confState(now) != confCurrent {
		return errors.New("the new nginx.conf is in place, but nginx still sees the old file: recreate the nginx container")
	}
	err = m.test(ctx)
	if err == nil {
		err = m.reload(ctx)
	}
	if err != nil {
		if rerr := m.writeConf(context.WithoutCancel(ctx), self.Image, file, next, old); rerr != nil {
			return fmt.Errorf("%w (and restoring the previous nginx.conf failed: %v)", err, rerr)
		}
		return fmt.Errorf("the previous nginx.conf was put back: %w", err)
	}
	log.Printf("nginx: updated %s to this version's and reloaded", file)
	return nil
}

// writeConf writes next over the host's file through a short-lived container from the
// gate's own image, since the gate sees the host read-only. It sees that one file only.
func (m *Manager) writeConf(ctx context.Context, image, file string, old, next []byte) error {
	ctx, cancel := context.WithTimeout(ctx, confHelperWait)
	defer cancel()
	id, err := m.dc.Create(ctx, fmt.Sprintf("%s-conf-%d", m.cfg.NginxContainer, time.Now().UnixNano()), map[string]any{
		"Image":       image,
		"Cmd":         []string{ConfHelperCommand},
		"Env":         []string{confEnvOld + "=" + confHash(old), confEnvNew + "=" + string(next)},
		"Healthcheck": map[string]any{"Test": []string{"NONE"}},
		"HostConfig": map[string]any{
			// A mount, unlike a bind, fails when the file is missing instead of making a folder.
			"Mounts":         []map[string]any{{"Type": "bind", "Source": file, "Target": confInHelper}},
			"NetworkMode":    "none",
			"ReadonlyRootfs": true,
			"CapDrop":        []string{"ALL"},
			"CapAdd":         []string{"DAC_OVERRIDE"}, // the file may belong to another user
			"SecurityOpt":    []string{"no-new-privileges:true"},
		},
	})
	if err != nil {
		return fmt.Errorf("creating the helper: %w", err)
	}
	defer func() { _ = m.dc.ForceRemove(context.WithoutCancel(ctx), id) }()
	if err := m.dc.Action(ctx, id, "start"); err != nil {
		return fmt.Errorf("starting the helper: %w", err)
	}
	for {
		c, err := m.dc.Inspect(ctx, id)
		if err != nil {
			return err
		}
		if !c.State.Running && c.State.Status != "created" {
			if r := selfupdate.ReadResult(ctx, m.dc, id); !r.OK {
				return errors.New(r.Message)
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// RunConfHelper is the write-nginx-conf command.
func RunConfHelper() int {
	if err := replaceConf(confInHelper, os.Getenv(confEnvOld), []byte(os.Getenv(confEnvNew))); err != nil {
		log.Print(err)
		return 1
	}
	return 0
}

// replaceConf writes next into the file, if its content still has the hash old. It
// keeps the file itself: nginx's container is mounted on it, not on its name.
func replaceConf(file, old string, next []byte) error {
	if old == "" || len(next) == 0 {
		return errors.New("nothing to write")
	}
	f, err := os.OpenFile(file, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	cur, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		return err
	}
	if confHash(cur) != old {
		return errors.New("nginx.conf on the server was edited: it was left as it is")
	}
	if _, err := f.WriteAt(next, 0); err != nil {
		_, _ = f.WriteAt(cur, 0)
		return err
	}
	if err := f.Truncate(int64(len(next))); err != nil {
		return err
	}
	return f.Sync()
}
