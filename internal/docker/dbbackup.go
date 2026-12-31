package docker

import (
	"context"
	"net/http"
	"net/url"
)

// Calls used by database backups.

// ContainerEnv returns a container's environment as NAME=value. It holds passwords: use
// it on the server only, never in an answer or a log.
func (c *Client) ContainerEnv(ctx context.Context, id string) ([]string, error) {
	var out struct {
		Config struct {
			Env []string `json:"Env"`
		} `json:"Config"`
	}
	err := c.do(ctx, http.MethodGet, "/containers/"+url.PathEscape(id)+"/json", nil, &out)
	return out.Config.Env, err
}

// RemoveWithVolumes deletes a container even when it runs, and its unnamed volumes.
func (c *Client) RemoveWithVolumes(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodDelete, "/containers/"+url.PathEscape(id)+"?force=1&v=1", nil, nil)
}
