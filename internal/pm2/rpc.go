// Package pm2 controls the apps of a PM2 daemon running on the host.
//
// PM2 answers on a Unix socket in its home folder, usually ~/.pm2/rpc.sock, which the
// gate cannot reach: it runs without capabilities, and home folders are closed to other
// users. So each request goes through a short-lived container (Call) that has only that
// folder mounted, runs as the user PM2 runs as, and holds no capability or network.
package pm2

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"time"
)

// App is one app in PM2's list. PM2 also holds each app's environment, secrets
// included; none of it leaves the helper.
type App struct {
	ID       int    `json:"id"`
	Name     string `json:"name"`
	PID      int    `json:"pid"`
	Status   string `json:"status"` // online, stopped, errored, launching, ...
	Restarts int    `json:"restarts"`
	Module   bool   `json:"module,omitempty"` // a PM2 add-on, such as pm2-logrotate

	Started int64 `json:"started,omitempty"` // when PM2 last started it, in Unix milliseconds
}

const maxReply = 64 << 20

// rpc makes one call on the daemon's socket. Messages are AMP frames: a byte with the
// version (1) and the number of parts, then each part as a 32-bit length and its bytes.
// Parts start with "j:" (JSON) or "s:" (string); the last one is the request's id.
func rpc(socket, method string, args []any, out any) error {
	conn, err := net.DialTimeout("unix", socket, 5*time.Second)
	if err != nil {
		return fmt.Errorf("PM2 does not answer: %w", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	call, err := json.Marshal(map[string]any{"type": "call", "method": method, "args": args})
	if err != nil {
		return err
	}
	if _, err := conn.Write(frame(append([]byte("j:"), call...), []byte("s:gate:0"))); err != nil {
		return fmt.Errorf("PM2 does not answer: %w", err)
	}
	parts, err := readFrame(bufio.NewReader(conn))
	if err != nil {
		return fmt.Errorf("reading PM2's answer: %w", err)
	}
	var reply struct {
		Error json.RawMessage   `json:"error"`
		Args  []json.RawMessage `json:"args"`
	}
	if len(parts[0]) < 2 || string(parts[0][:2]) != "j:" || json.Unmarshal(parts[0][2:], &reply) != nil {
		return errors.New("PM2 sent an answer the gate does not understand")
	}
	if len(reply.Error) > 0 && string(reply.Error) != "null" {
		var msg string
		if json.Unmarshal(reply.Error, &msg) != nil {
			msg = string(reply.Error)
		}
		return fmt.Errorf("PM2: %s", msg)
	}
	if out == nil {
		return nil
	}
	if len(reply.Args) == 0 {
		return errors.New("PM2 sent an empty answer")
	}
	return json.Unmarshal(reply.Args[0], out)
}

func frame(parts ...[]byte) []byte {
	b := []byte{1<<4 | byte(len(parts))}
	for _, p := range parts {
		b = binary.BigEndian.AppendUint32(b, uint32(len(p)))
		b = append(b, p...)
	}
	return b
}

func readFrame(r io.Reader) ([][]byte, error) {
	var meta [1]byte
	if _, err := io.ReadFull(r, meta[:]); err != nil {
		return nil, err
	}
	n := int(meta[0] & 0xf)
	if meta[0]>>4 != 1 || n == 0 {
		return nil, errors.New("not a PM2 message")
	}
	left := maxReply
	parts := make([][]byte, n)
	for i := range parts {
		var l [4]byte
		if _, err := io.ReadFull(r, l[:]); err != nil {
			return nil, err
		}
		size := binary.BigEndian.Uint32(l[:])
		if uint64(size) > uint64(left) {
			return nil, errors.New("the message is too large")
		}
		left -= int(size)
		parts[i] = make([]byte, size)
		if _, err := io.ReadFull(r, parts[i]); err != nil {
			return nil, err
		}
	}
	return parts, nil
}

func list(socket string) ([]App, error) {
	var raw []struct {
		ID   int    `json:"pm_id"`
		Name string `json:"name"`
		PID  int    `json:"pid"`
		Env  struct {
			Status   string `json:"status"`
			Restarts int    `json:"restart_time"`
			Module   bool   `json:"pmx_module"`
			Started  int64  `json:"pm_uptime"`
		} `json:"pm2_env"`
	}
	if err := rpc(socket, "getMonitorData", []any{map[string]any{}}, &raw); err != nil {
		return nil, err
	}
	apps := make([]App, 0, len(raw))
	for _, a := range raw {
		apps = append(apps, App{ID: a.ID, Name: a.Name, PID: a.PID, Status: a.Env.Status, Restarts: a.Env.Restarts, Module: a.Env.Module})
		apps[len(apps)-1].Started = a.Env.Started
	}
	return apps, nil
}

// act runs an action on app id, and only if it still has the name the user saw: PM2
// gives a deleted app's id to a new one.
func act(socket, action string, id int, name string) error {
	apps, err := list(socket)
	if err != nil {
		return err
	}
	found := false
	for _, a := range apps {
		if a.ID == id && a.Name == name {
			found = true
			if a.Module && action == "delete" {
				return errors.New("this is a PM2 module: remove it with pm2 uninstall")
			}
		}
	}
	if !found {
		return fmt.Errorf("PM2 has no app %q with id %d any more: refresh the page", name, id)
	}
	switch action {
	case "restart":
		return rpc(socket, "restartProcessId", []any{map[string]any{"id": id}}, nil)
	case "stop":
		return rpc(socket, "stopProcessId", []any{id}, nil)
	case "start":
		return rpc(socket, "startProcessId", []any{id}, nil)
	case "delete":
		return rpc(socket, "deleteProcessId", []any{id}, nil)
	}
	return fmt.Errorf("unknown action %q", action)
}
