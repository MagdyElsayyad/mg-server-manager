package docker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// CrashInfo is the part of a container's details that tells whether it crashed.
type CrashInfo struct {
	// RestartCount is how often the restart policy brought it back. Starting or restarting
	// it by hand sets it to 0.
	RestartCount int `json:"RestartCount"`
	// State has the last exit only until the container runs again. While Docker waits to
	// restart it, both Running and Restarting are true.
	State struct {
		Running    bool   `json:"Running"`
		Restarting bool   `json:"Restarting"`
		ExitCode   int    `json:"ExitCode"`
		OOMKilled  bool   `json:"OOMKilled"`
		Error      string `json:"Error"` // why it could not be started
	} `json:"State"`
	HostConfig struct {
		Memory        int64 `json:"Memory"` // limit in bytes, 0 for none
		RestartPolicy struct {
			Name              string `json:"Name"`
			MaximumRetryCount int    `json:"MaximumRetryCount"` // 0 for no limit
		} `json:"RestartPolicy"`
	} `json:"HostConfig"`
}

// StoppedOnPurpose reports whether a container that ended with an error is down because
// someone stopped it: its restart policy would have brought it back otherwise.
func (c *CrashInfo) StoppedOnPurpose() bool {
	if c.State.Running || c.State.Error != "" {
		return false
	}
	switch p := c.HostConfig.RestartPolicy; p.Name {
	case "always", "unless-stopped":
		return true
	case "on-failure":
		return p.MaximumRetryCount == 0 || c.RestartCount < p.MaximumRetryCount
	}
	return false
}

func (c *Client) CrashInfo(ctx context.Context, id string) (*CrashInfo, error) {
	var out CrashInfo
	return &out, c.do(ctx, http.MethodGet, "/containers/"+url.PathEscape(id)+"/json", nil, &out)
}

// Exit is how a container last ended.
type Exit struct {
	Code string // "" if unknown
	OOM  bool   // a process in it was killed for lack of memory
}

// Exits returns how containers ended between since and until, by container ID. The daemon
// remembers only its last 256 events of any kind, so an exit may be missing.
func (c *Client) Exits(ctx context.Context, since, until time.Time) (map[string]Exit, error) {
	f, _ := json.Marshal(map[string][]string{"type": {"container"}, "event": {"die", "oom"}})
	q := url.Values{}
	q.Set("since", unixNano(since))
	q.Set("until", unixNano(until)) // in the past: the answer ends after the remembered events
	q.Set("filters", string(f))
	resp, err := c.req(ctx, c.hc, http.MethodGet, "/events?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	out := map[string]Exit{}
	dec := json.NewDecoder(io.LimitReader(resp.Body, 4<<20))
	for {
		var e struct {
			Action string `json:"Action"`
			Actor  struct {
				ID         string            `json:"ID"`
				Attributes map[string]string `json:"Attributes"`
			} `json:"Actor"`
		}
		if err := dec.Decode(&e); err == io.EOF {
			return out, nil
		} else if err != nil {
			return out, err
		}
		x := out[e.Actor.ID]
		switch e.Action {
		case "die":
			x.Code = e.Actor.Attributes["exitCode"]
		case "oom":
			x.OOM = true
		}
		out[e.Actor.ID] = x
	}
}

func unixNano(t time.Time) string {
	return fmt.Sprintf("%d.%09d", t.Unix(), t.Nanosecond())
}
