package dbbackup

import (
	"context"
	"strings"

	"servergate/internal/docker"
)

const (
	Postgres = "postgres"
	MySQL    = "mysql" // and MariaDB: the script finds out which tools are there
)

// Images by the last part of their name, so a registry or an owner in front does not matter.
var engines = map[string]string{
	"postgres": Postgres, "postgis": Postgres, "timescaledb": Postgres, "timescaledb-ha": Postgres, "pgvector": Postgres,
	"mysql": MySQL, "mariadb": MySQL,
}

func engineOfImage(ref string) string {
	repo := docker.Repo(ref)
	return engines[strings.ToLower(repo[strings.LastIndex(repo, "/")+1:])]
}

// engineOfEnv knows an image built from an official one by what that image sets itself.
// Settings such as POSTGRES_USER say nothing: applications that use a database have them too.
func engineOfEnv(env []string) string {
	has := map[string]bool{}
	for _, e := range env {
		k, _, _ := strings.Cut(e, "=")
		has[k] = true
	}
	switch {
	case has["PG_MAJOR"] && has["PGDATA"]:
		return Postgres
	case has["MYSQL_MAJOR"], has["MARIADB_VERSION"]:
		return MySQL
	}
	return ""
}

// Found is a database container on this server.
type Found struct {
	ID      string
	Name    string
	Engine  string
	Image   string
	Running bool
}

// Detect lists the database containers, stopped ones too. A container's environment never
// changes, so what it says is remembered.
func (m *Manager) Detect(ctx context.Context) ([]Found, error) {
	list, err := m.dc.Containers(ctx, true)
	if err != nil {
		return nil, err
	}
	var out []Found
	known := map[string]string{}
	for _, c := range list {
		if c.ShortLived() || len(c.Names) == 0 || !ValidName(c.Name()) {
			continue
		}
		e := engineOfImage(c.Image)
		if e == "" {
			m.mu.Lock()
			seen, ok := m.engines[c.ID]
			m.mu.Unlock()
			if e = seen; !ok {
				env, err := m.dc.ContainerEnv(ctx, c.ID)
				if err != nil {
					continue // gone since the list was made, or asked again next time
				}
				e = engineOfEnv(env)
			}
			known[c.ID] = e
		}
		if e != "" {
			out = append(out, Found{ID: c.ID, Name: c.Name(), Engine: e, Image: c.Image, Running: c.State == "running"})
		}
	}
	m.mu.Lock()
	m.engines = known
	m.mu.Unlock()
	return out, nil
}
