// Package docker is a small Docker Engine API client over the unix socket. It covers
// only what the gate needs, which keeps the binary far smaller than the official SDK.
package docker

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type Client struct {
	hc     *http.Client // short calls
	stream *http.Client // logs and exec output, no overall timeout
}

const base = "http://docker"

func New(socket string) *Client {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socket)
		},
		MaxIdleConns:    8,
		IdleConnTimeout: 30 * time.Second,
	}
	return &Client{
		hc:     &http.Client{Transport: tr, Timeout: 60 * time.Second},
		stream: &http.Client{Transport: tr},
	}
}

type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string { return fmt.Sprintf("docker: %s (HTTP %d)", e.Message, e.Status) }

func IsNotFound(err error) bool {
	ae, ok := err.(*APIError)
	return ok && ae.Status == http.StatusNotFound
}

func (c *Client) req(ctx context.Context, hc *http.Client, method, path string, body any) (*http.Response, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	r, err := http.NewRequestWithContext(ctx, method, base+path, rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	resp, err := hc.Do(r)
	if err != nil {
		return nil, fmt.Errorf("docker: %w", err)
	}
	if resp.StatusCode >= 300 && resp.StatusCode != http.StatusNotModified {
		defer resp.Body.Close()
		var m struct{ Message string }
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		if json.Unmarshal(b, &m) != nil || m.Message == "" {
			m.Message = strings.TrimSpace(string(b))
		}
		return nil, &APIError{Status: resp.StatusCode, Message: m.Message}
	}
	return resp, nil
}

func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	resp, err := c.req(ctx, c.hc, method, path, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// ---- containers -------------------------------------------------------------

type Port struct {
	IP          string `json:"IP,omitempty"`
	PrivatePort int    `json:"PrivatePort"`
	PublicPort  int    `json:"PublicPort,omitempty"`
	Type        string `json:"Type"`
}

type Container struct {
	ID              string            `json:"Id"`
	Names           []string          `json:"Names"`
	Image           string            `json:"Image"`
	State           string            `json:"State"`
	Status          string            `json:"Status"`
	Created         int64             `json:"Created"`
	Ports           []Port            `json:"Ports"`
	Labels          map[string]string `json:"Labels"`
	NetworkSettings struct {
		Networks map[string]struct {
			IPAddress string `json:"IPAddress"`
		} `json:"Networks"`
	} `json:"NetworkSettings"`
	HostConfig struct {
		NetworkMode string `json:"NetworkMode"`
	} `json:"HostConfig"`
}

func (c Container) Name() string {
	if len(c.Names) == 0 {
		return c.ID[:12]
	}
	return strings.TrimPrefix(c.Names[0], "/")
}

func (c *Client) Containers(ctx context.Context, all bool) ([]Container, error) {
	var out []Container
	q := "/containers/json"
	if all {
		q += "?all=1"
	}
	return out, c.do(ctx, http.MethodGet, q, nil, &out)
}

type Endpoint struct {
	NetworkID string   `json:"NetworkID"`
	IPAddress string   `json:"IPAddress"`
	IPv6      string   `json:"GlobalIPv6Address"`
	Gateway   string   `json:"Gateway"`
	Aliases   []string `json:"Aliases"`
}

type ContainerJSON struct {
	ID           string `json:"Id"`
	Name         string `json:"Name"`
	Image        string `json:"Image"` // the image ID it was created from
	Created      string `json:"Created"`
	RestartCount int    `json:"RestartCount"`
	LogPath      string `json:"LogPath"` // the json-file log on the host; "" for other drivers
	State        struct {
		Status     string `json:"Status"`
		Running    bool   `json:"Running"`
		Restarting bool   `json:"Restarting"`
		ExitCode   int    `json:"ExitCode"`
		StartedAt  string `json:"StartedAt"`
		FinishedAt string `json:"FinishedAt"`
		Health     *struct {
			Status string `json:"Status"`
		} `json:"Health"`
	} `json:"State"`
	Config struct {
		Image        string              `json:"Image"`
		Tty          bool                `json:"Tty"`
		ExposedPorts map[string]struct{} `json:"ExposedPorts"`
		Labels       map[string]string   `json:"Labels"`
	} `json:"Config"`
	HostConfig struct {
		RestartPolicy struct {
			Name string `json:"Name"`
		} `json:"RestartPolicy"`
		NetworkMode string `json:"NetworkMode"`
		Memory      int64  `json:"Memory"`     // limit in bytes, 0 for none
		MemorySwap  int64  `json:"MemorySwap"` // memory and swap together, -1 for no limit
	} `json:"HostConfig"`
	NetworkSettings struct {
		Networks map[string]Endpoint `json:"Networks"`
	} `json:"NetworkSettings"`
	Mounts []struct {
		Type        string `json:"Type"`
		Source      string `json:"Source"`
		Destination string `json:"Destination"`
		RW          bool   `json:"RW"`
	} `json:"Mounts"`
}

func (c *Client) Inspect(ctx context.Context, id string) (*ContainerJSON, error) {
	var out ContainerJSON
	if err := c.do(ctx, http.MethodGet, "/containers/"+url.PathEscape(id)+"/json", nil, &out); err != nil {
		return nil, err
	}
	out.Name = strings.TrimPrefix(out.Name, "/")
	return &out, nil
}

// Action runs start, stop or restart on a container.
func (c *Client) Action(ctx context.Context, id, action string) error {
	switch action {
	case "start", "stop", "restart":
	default:
		return fmt.Errorf("unknown action %q", action)
	}
	p := "/containers/" + url.PathEscape(id) + "/" + action
	if action != "start" {
		p += "?t=15"
	}
	return c.do(ctx, http.MethodPost, p, nil, nil)
}

// SetMemory changes a container's memory limit while it runs. swap is the limit on memory
// and swap together.
func (c *Client) SetMemory(ctx context.Context, id string, memory, swap int64) error {
	return c.do(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/update", map[string]int64{"Memory": memory, "MemorySwap": swap}, nil)
}

// Remove deletes a stopped container. Volumes are kept.
func (c *Client) Remove(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodDelete, "/containers/"+url.PathEscape(id), nil, nil)
}

type Stats struct {
	Read     time.Time `json:"read"`
	CPUStats struct {
		CPUUsage struct {
			TotalUsage uint64 `json:"total_usage"`
		} `json:"cpu_usage"`
		SystemUsage uint64 `json:"system_cpu_usage"`
		OnlineCPUs  int    `json:"online_cpus"`
	} `json:"cpu_stats"`
	MemoryStats struct {
		Usage uint64            `json:"usage"`
		Limit uint64            `json:"limit"`
		Stats map[string]uint64 `json:"stats"`
	} `json:"memory_stats"`
	Networks map[string]struct {
		RxBytes uint64 `json:"rx_bytes"`
		TxBytes uint64 `json:"tx_bytes"`
	} `json:"networks"`
}

// MemUsed matches what `docker stats` shows: usage minus reclaimable page cache.
func (s *Stats) MemUsed() uint64 {
	u := s.MemoryStats.Usage
	for _, k := range []string{"inactive_file", "total_inactive_file"} {
		if v, ok := s.MemoryStats.Stats[k]; ok && v < u {
			return u - v
		}
	}
	return u
}

// Stats takes one sample without the daemon's 1s pre-read; callers diff samples.
func (c *Client) Stats(ctx context.Context, id string) (*Stats, error) {
	var out Stats
	return &out, c.do(ctx, http.MethodGet, "/containers/"+url.PathEscape(id)+"/stats?stream=false&one-shot=true", nil, &out)
}

// Logs returns the container's log stream, already demultiplexed into plain text.
func (c *Client) Logs(ctx context.Context, id string, tail int, follow, timestamps bool) (io.ReadCloser, error) {
	info, err := c.Inspect(ctx, id)
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Set("stdout", "1")
	q.Set("stderr", "1")
	q.Set("tail", fmt.Sprint(tail))
	if follow {
		q.Set("follow", "1")
	}
	if timestamps {
		q.Set("timestamps", "1")
	}
	resp, err := c.req(ctx, c.stream, http.MethodGet, "/containers/"+url.PathEscape(id)+"/logs?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	if info.Config.Tty {
		return resp.Body, nil
	}
	pr, pw := io.Pipe()
	go func() {
		err := Demux(resp.Body, pw)
		resp.Body.Close()
		pw.CloseWithError(err)
	}()
	return pr, nil
}

// Demux strips Docker's 8-byte stream headers (stdout/stderr framing).
func Demux(r io.Reader, w io.Writer) error {
	var hdr [8]byte
	for {
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				return nil
			}
			return err
		}
		n := int64(binary.BigEndian.Uint32(hdr[4:]))
		if _, err := io.CopyN(w, r, n); err != nil {
			return err
		}
	}
}

// Exec runs cmd inside a container and returns combined output and the exit code.
func (c *Client) Exec(ctx context.Context, id string, cmd []string) (string, int, error) {
	var created struct {
		ID string `json:"Id"`
	}
	err := c.do(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/exec", map[string]any{
		"AttachStdout": true, "AttachStderr": true, "Cmd": cmd,
	}, &created)
	if err != nil {
		return "", -1, err
	}
	resp, err := c.req(ctx, c.stream, http.MethodPost, "/exec/"+created.ID+"/start", map[string]any{"Detach": false, "Tty": false})
	if err != nil {
		return "", -1, err
	}
	var buf bytes.Buffer
	err = Demux(io.LimitReader(resp.Body, 16<<20), &buf)
	resp.Body.Close()
	if err != nil {
		return buf.String(), -1, err
	}
	var info struct {
		ExitCode int  `json:"ExitCode"`
		Running  bool `json:"Running"`
	}
	if err := c.do(ctx, http.MethodGet, "/exec/"+created.ID+"/json", nil, &info); err != nil {
		return buf.String(), -1, err
	}
	return buf.String(), info.ExitCode, nil
}

// ---- networks, images, system ----------------------------------------------

func (c *Client) NetworkConnect(ctx context.Context, network, container string) error {
	return c.do(ctx, http.MethodPost, "/networks/"+url.PathEscape(network)+"/connect",
		map[string]any{"Container": container}, nil)
}

type Image struct {
	ID       string   `json:"Id"`
	RepoTags []string `json:"RepoTags"`
	Size     int64    `json:"Size"`
	Created  int64    `json:"Created"`
}

func (c *Client) Images(ctx context.Context) ([]Image, error) {
	var out []Image
	return out, c.do(ctx, http.MethodGet, "/images/json", nil, &out)
}

type PruneResult struct {
	SpaceReclaimed uint64 `json:"SpaceReclaimed"`
}

// PruneImages removes dangling images only (untagged layers left after rebuilds).
func (c *Client) PruneImages(ctx context.Context) (uint64, error) {
	var out PruneResult
	f := url.QueryEscape(`{"dangling":["true"]}`)
	err := c.do(ctx, http.MethodPost, "/images/prune?filters="+f, nil, &out)
	return out.SpaceReclaimed, err
}

func (c *Client) PruneBuildCache(ctx context.Context) (uint64, error) {
	var out PruneResult
	err := c.do(ctx, http.MethodPost, "/build/prune", nil, &out)
	return out.SpaceReclaimed, err
}

// DiskUsage is the daemon's /system/df answer. Sizes Docker could not work out are -1.
type DiskUsage struct {
	LayersSize int64          `json:"LayersSize"`
	Images     []DFImage      `json:"Images"`
	Containers []DFContainer  `json:"Containers"`
	Volumes    []DFVolume     `json:"Volumes"`
	BuildCache []DFBuildCache `json:"BuildCache"`
}

type DFImage struct {
	ID         string   `json:"Id"`
	RepoTags   []string `json:"RepoTags"`
	Size       int64    `json:"Size"`
	SharedSize int64    `json:"SharedSize"`
	Containers int64    `json:"Containers"`
	Created    int64    `json:"Created"`
}

type DFMount struct {
	Type   string `json:"Type"`
	Name   string `json:"Name"`
	Source string `json:"Source"`
}

type DFContainer struct {
	ID         string            `json:"Id"`
	Names      []string          `json:"Names"`
	Image      string            `json:"Image"`
	ImageID    string            `json:"ImageID"`
	State      string            `json:"State"`
	SizeRw     int64             `json:"SizeRw"`
	SizeRootFs int64             `json:"SizeRootFs"`
	Labels     map[string]string `json:"Labels"`
	Mounts     []DFMount         `json:"Mounts"`
}

func (c DFContainer) Name() string {
	if len(c.Names) == 0 {
		return c.ID[:min(12, len(c.ID))]
	}
	return strings.TrimPrefix(c.Names[0], "/")
}

type DFVolume struct {
	Name      string            `json:"Name"`
	Driver    string            `json:"Driver"`
	CreatedAt string            `json:"CreatedAt"`
	Labels    map[string]string `json:"Labels"`
	UsageData struct {
		Size     int64 `json:"Size"`
		RefCount int64 `json:"RefCount"`
	} `json:"UsageData"`
}

type DFBuildCache struct {
	Size  int64 `json:"Size"`
	InUse bool  `json:"InUse"`
}

func (c *Client) DiskUsage(ctx context.Context) (*DiskUsage, error) {
	var out DiskUsage
	return &out, c.do(ctx, http.MethodGet, "/system/df", nil, &out)
}

// PruneUnusedImages removes every image no container (running or stopped) uses,
// tagged ones too, like `docker image prune -a`.
func (c *Client) PruneUnusedImages(ctx context.Context) (uint64, error) {
	var out PruneResult
	f := url.QueryEscape(`{"dangling":["false"]}`)
	err := c.do(ctx, http.MethodPost, "/images/prune?filters="+f, nil, &out)
	return out.SpaceReclaimed, err
}

// RemoveVolume deletes one volume. Docker refuses while any container, stopped ones
// included, still uses it.
func (c *Client) RemoveVolume(ctx context.Context, name string) error {
	return c.do(ctx, http.MethodDelete, "/volumes/"+url.PathEscape(name), nil, nil)
}

// RootDir is where the daemon keeps its data, /var/lib/docker unless set otherwise.
func (c *Client) RootDir(ctx context.Context) (string, error) {
	var out struct {
		DockerRootDir string `json:"DockerRootDir"`
	}
	return out.DockerRootDir, c.do(ctx, http.MethodGet, "/info", nil, &out)
}

type Version struct {
	Version    string `json:"Version"`
	APIVersion string `json:"ApiVersion"`
	Os         string `json:"Os"`
	Arch       string `json:"Arch"`
}

func (c *Client) Version(ctx context.Context) (*Version, error) {
	var out Version
	return &out, c.do(ctx, http.MethodGet, "/version", nil, &out)
}
