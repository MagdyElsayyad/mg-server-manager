package dbbackup

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"servergate/internal/store"
)

// Database is one row of the page.
type Database struct {
	Name     string    `json:"name"`
	Engine   string    `json:"engine"`
	Image    string    `json:"image"`
	Found    bool      `json:"found"` // a container with this name exists
	Running  bool      `json:"running"`
	On       bool      `json:"on"`
	At       string    `json:"at"` // its own time, "" for the server's
	Next     time.Time `json:"next,omitzero"`
	Last     *Run      `json:"last,omitempty"`     // the last backup, good or not
	Good     *Run      `json:"good,omitempty"`     // the last good one
	LastTest *Run      `json:"lastTest,omitempty"` // the last restore test, good or not
	Tested   *Run      `json:"tested,omitempty"`   // the last good one
	Here     bool      `json:"here"`               // Good is at the current destination
	Alert    string    `json:"alert,omitempty"`
}

// Overview is the page's data.
type Overview struct {
	Settings  Settings   `json:"settings"`
	SameDisk  bool       `json:"sameDisk"`
	Zone      string     `json:"zone"`
	Job       *Job       `json:"job,omitempty"`
	Databases []Database `json:"databases"`
}

func (m *Manager) Overview(ctx context.Context) (*Overview, error) {
	found, err := m.Detect(ctx)
	if err != nil {
		return nil, err
	}
	b := m.st.Snapshot().DBBackup
	loc := m.zone()
	job, _ := m.Current()
	o := &Overview{Settings: View(b), Zone: loc.String(), Job: job, Databases: []Database{}}
	if loc == time.Local {
		o.Zone = "UTC"
		if z, off := m.now().Zone(); off != 0 {
			o.Zone = z
		}
	}
	if b != nil && b.Kind == KindFolder {
		o.SameDisk, _ = m.SameDisk(ctx, b.Dir)
	}
	seen := map[string]bool{}
	for _, f := range found {
		seen[f.Name] = true
		o.Databases = append(o.Databases, Database{Name: f.Name, Engine: f.Engine, Image: f.Image, Found: true, Running: f.Running})
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	// Databases that are gone still show while they are switched on or have a backup.
	if b != nil {
		for name := range b.DBs {
			if !seen[name] {
				seen[name] = true
				o.Databases = append(o.Databases, Database{Name: name})
			}
		}
	}
	for name, r := range m.recs {
		if !seen[name] && r.Good != nil {
			o.Databases = append(o.Databases, Database{Name: name})
		}
	}
	for i := range o.Databases {
		d := &o.Databases[i]
		if b != nil {
			if on, ok := b.DBs[d.Name]; ok {
				d.On, d.At, d.Next = true, on.At, nextSlot(m.now(), timeOf(b, on), loc)
			}
		}
		r := m.recs[d.Name]
		if r == nil {
			continue
		}
		d.Last, d.LastTest, d.Tested, d.Alert = r.last(KindBackup), r.last(KindTest), r.Tested, r.Alert
		if g := r.Good; g != nil {
			c := g.Run
			d.Good, d.Here = &c, b != nil && g.Repo == Repo(b)
			if !d.Found {
				d.Engine, d.Image = g.Engine, g.Image
			}
		}
	}
	sort.Slice(o.Databases, func(i, j int) bool { return o.Databases[i].Name < o.Databases[j].Name })
	return o, nil
}

// Step is one command of a restore by hand.
type Step struct {
	Text    string `json:"text"`
	Command string `json:"command"`
}

// History is one database's runs and how to restore it.
type History struct {
	Runs    []Run  `json:"runs"`
	Restore []Step `json:"restore"`
}

func (m *Manager) History(name string) History {
	h := History{Runs: []Run{}, Restore: []Step{}}
	b := m.st.Snapshot().DBBackup
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.recs[name]
	if r == nil {
		return h
	}
	h.Runs = append(h.Runs, r.Runs...)
	if b != nil && r.Good != nil && r.Good.Repo == Repo(b) {
		h.Restore = restoreSteps(b, name, r.Good, m.image)
	}
	return h
}

// restoreSteps are the commands to restore a backup by hand. Everything in them passed the
// strict patterns of settings.go; the password and the S3 secret are asked for, not shown.
func restoreSteps(b *store.DBBackup, name string, g *Good, image string) []Step {
	run := "docker run --rm -e RESTIC_PASSWORD"
	ask := "read -rsp 'Backup password: ' RESTIC_PASSWORD; export RESTIC_PASSWORD"
	repo := "/repo"
	if b.Kind == KindS3 {
		ask += "\nexport AWS_ACCESS_KEY_ID='" + strings.ReplaceAll(b.S3.KeyID, "'", `'\''`) + "'" +
			"\nread -rsp 'S3 secret key: ' AWS_SECRET_ACCESS_KEY; export AWS_SECRET_ACCESS_KEY"
		run += " -e AWS_ACCESS_KEY_ID -e AWS_SECRET_ACCESS_KEY"
		if b.S3.Region != "" {
			run += " -e AWS_DEFAULT_REGION=" + b.S3.Region
		}
		repo = Repo(b)
	} else {
		run += " -v " + b.Dir + ":/repo"
	}
	restic := run + " --entrypoint restic " + image + " -r " + repo
	steps := []Step{
		{"In a bash shell on the server, enter the backup password.", ask},
		{"See which backups there are. The commands below use the newest; put another one's ID in place of latest to go further back.",
			restic + " snapshots --tag " + name},
		{"Write the backup to a file. It holds everything in the database, so delete it afterwards.",
			fmt.Sprintf("(umask 077; %s dump latest --host %s --tag %s /%s.sql > %s.sql)", restic, hostOf(b), name, name, name)},
	}
	if g.Engine == Postgres {
		opts := ""
		if strings.Contains(g.Image, "timescale") {
			opts = `PGOPTIONS="-c timescaledb.restoring=on" `
		}
		return append(steps, Step{
			"Load it into a new, empty PostgreSQL container with the same POSTGRES_USER and the same or a newer version; change new-database to its name. Errors that say this first role, or a database the new container made itself, already exists are expected. The passwords in the backup apply afterwards.",
			fmt.Sprintf(`docker exec -i new-database sh -c '%sexec psql -U "${POSTGRES_USER:-postgres}" -d postgres' < %s.sql`, opts, name)})
	}
	return append(steps, Step{
		"Load it into a new, empty container of the same version; change new-database to its name. It asks for that container's root password. Restart the container afterwards: the backup's own users and passwords, root's too, apply from then on.",
		fmt.Sprintf(`docker cp %s.sql new-database:/tmp/restore.sql
docker exec -it new-database sh -c '$(command -v mariadb || command -v mysql) -uroot -p < /tmp/restore.sql; rm /tmp/restore.sql'`, name)})
}
