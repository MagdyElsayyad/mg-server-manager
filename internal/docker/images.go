package docker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// Calls used to update the gate itself: pull an image, then recreate a container.

// Do sends one Engine API request and decodes a JSON answer into out (when out is not nil).
func (c *Client) Do(ctx context.Context, method, path string, body, out any) error {
	return c.do(ctx, method, path, body, out)
}

// refPath escapes an image reference for a URL path, keeping its slashes.
func refPath(ref string) string { return strings.ReplaceAll(url.PathEscape(ref), "%2F", "/") }

// Repo is an image reference without its tag or digest.
func Repo(ref string) string {
	if i := strings.Index(ref, "@"); i >= 0 {
		return ref[:i]
	}
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		return ref[:i]
	}
	return ref
}

// Tag gives image (an ID or reference) the name repo:tag.
func (c *Client) Tag(ctx context.Context, image, repo, tag string) error {
	q := url.Values{}
	q.Set("repo", repo)
	q.Set("tag", tag)
	return c.do(ctx, http.MethodPost, "/images/"+refPath(image)+"/tag?"+q.Encode(), nil, nil)
}

// Untag removes one name of an image. The image itself goes when it was the last.
func (c *Client) Untag(ctx context.Context, ref string) error {
	return c.do(ctx, http.MethodDelete, "/images/"+refPath(ref), nil, nil)
}

// HasTag reports whether an image reference names a tag or a digest.
func HasTag(ref string) bool {
	if strings.Contains(ref, "@") {
		return true
	}
	return strings.Contains(ref[strings.LastIndex(ref, "/")+1:], ":")
}

type ImageJSON struct {
	ID          string   `json:"Id"`
	RepoTags    []string `json:"RepoTags"`
	RepoDigests []string `json:"RepoDigests"`
	Created     string   `json:"Created"`
	Config      struct {
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
}

func (c *Client) ImageInspect(ctx context.Context, ref string) (*ImageJSON, error) {
	var out ImageJSON
	return &out, c.do(ctx, http.MethodGet, "/images/"+refPath(ref)+"/json", nil, &out)
}

// PullImage pulls ref (name[:tag] or name@digest) and reads the progress stream to the
// end: the daemon reports a failed pull inside the stream, after an HTTP 200.
func (c *Client) PullImage(ctx context.Context, ref string) error {
	q := url.Values{}
	q.Set("fromImage", ref)
	if !HasTag(ref) {
		q.Set("tag", "latest")
	}
	resp, err := c.req(ctx, c.stream, http.MethodPost, "/images/create?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	dec := json.NewDecoder(resp.Body)
	for {
		var m struct {
			Error       string `json:"error"`
			ErrorDetail struct {
				Message string `json:"message"`
			} `json:"errorDetail"`
		}
		if err := dec.Decode(&m); err == io.EOF {
			return nil
		} else if err != nil {
			return fmt.Errorf("docker: reading pull progress: %w", err)
		}
		if m.Error != "" || m.ErrorDetail.Message != "" {
			msg := m.ErrorDetail.Message
			if msg == "" {
				msg = m.Error
			}
			return &APIError{Status: http.StatusBadGateway, Message: msg}
		}
	}
}

// ContainersWithLabel lists containers, stopped ones too, that carry label=value, or
// the label with any value when value is "".
func (c *Client) ContainersWithLabel(ctx context.Context, label, value string) ([]Container, error) {
	if value != "" {
		label += "=" + value
	}
	f, _ := json.Marshal(map[string][]string{"label": {label}})
	var out []Container
	return out, c.do(ctx, http.MethodGet, "/containers/json?all=1&filters="+url.QueryEscape(string(f)), nil, &out)
}

// Create makes a container from an Engine API create body and returns its ID.
func (c *Client) Create(ctx context.Context, name string, body any) (string, error) {
	var out struct {
		ID string `json:"Id"`
	}
	p := "/containers/create"
	if name != "" {
		p += "?name=" + url.QueryEscape(name)
	}
	return out.ID, c.do(ctx, http.MethodPost, p, body, &out)
}

func (c *Client) Rename(ctx context.Context, id, name string) error {
	return c.do(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/rename?name="+url.QueryEscape(name), nil, nil)
}

// LabelDeploy marks a deploy runner container; its value is the run's ID. Runners are
// short-lived jobs, not services: the container list and the alerts leave them out (see
// ShortLived).
const LabelDeploy = "mg-server-gate.deploy"

// LabelPM2 marks a container that asks the host's PM2 one thing and is removed.
const LabelPM2 = "mg-server-gate.pm2"

// LabelJob marks any other short-lived job of the gate; its value says what kind.
const LabelJob = "mg-server-gate.job"

// ShortLived reports whether c is one of the gate's own jobs rather than a service.
func (c Container) ShortLived() bool {
	return c.Labels[LabelDeploy] != "" || c.Labels[LabelPM2] != "" || c.Labels[LabelJob] != ""
}

// Kill sends SIGKILL to a running container.
func (c *Client) Kill(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/kill", nil, nil)
}

// PutArchive extracts a tar stream into a container (created or running) at path.
func (c *Client) PutArchive(ctx context.Context, id, path string, tar io.Reader) error {
	r, err := http.NewRequestWithContext(ctx, http.MethodPut,
		base+"/containers/"+url.PathEscape(id)+"/archive?path="+url.QueryEscape(path), tar)
	if err != nil {
		return err
	}
	r.Header.Set("Content-Type", "application/x-tar")
	resp, err := c.hc.Do(r)
	if err != nil {
		return fmt.Errorf("docker: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		var m struct{ Message string }
		if json.Unmarshal(b, &m) != nil || m.Message == "" {
			m.Message = strings.TrimSpace(string(b))
		}
		return &APIError{Status: resp.StatusCode, Message: m.Message}
	}
	return nil
}

// ForceRemove deletes a container even when it runs. Volumes are kept.
func (c *Client) ForceRemove(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodDelete, "/containers/"+url.PathEscape(id)+"?force=1", nil, nil)
}
