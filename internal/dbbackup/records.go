package dbbackup

import (
	"encoding/json"
	"errors"
	"log"
	"os"
	"slices"
	"sort"
	"time"

	"servergate/internal/store"
)

const (
	keepRuns     = 30       // per database
	keepLogs     = 10       // the newest runs keep their log
	maxLog       = 4 << 10  // of one run, its end
	maxDatabases = 100      // switched on, and with a record
	maxCounted   = 1000     // databases inside one container whose tables are counted
	maxFile      = 64 << 20 // dbbackups.json is never near this
	maxMessage   = 500      // of one run
	maxJobOutput = 2 << 20  // one line of a job; its log holds at most 1 MB
)

const (
	KindBackup = "backup"
	KindTest   = "restore-test"

	StateRunning = "running"
	StateOK      = "ok"
	StateFailed  = "failed"
)

// Run is one backup or restore test.
type Run struct {
	ID       string    `json:"id"`
	Kind     string    `json:"kind"`
	State    string    `json:"state"`
	Trigger  string    `json:"trigger"` // schedule | manual
	User     string    `json:"user,omitempty"`
	Started  time.Time `json:"started"`
	Finished time.Time `json:"finished,omitzero"`
	Size     int64     `json:"size,omitempty"`  // of the dump
	Added    int64     `json:"added,omitempty"` // what it added at the destination, compressed
	Snapshot string    `json:"snapshot,omitempty"`
	Tables   int       `json:"tables,omitempty"`
	Message  string    `json:"message,omitempty"` // why it failed
	Warning  string    `json:"warning,omitempty"`
	Log      string    `json:"log,omitempty"`
	// Interrupted means a restart of the gate cut it short, so it says nothing about the backups.
	Interrupted bool `json:"interrupted,omitempty"`
}

// Good is the last good backup and what a restore test needs to know about it.
type Good struct {
	Run
	Repo      string         `json:"repo"`
	Engine    string         `json:"engine"`
	Image     string         `json:"image"`   // as the container names it
	ImageID   string         `json:"imageId"` // the very image: a dump goes back into the same version
	Superuser string         `json:"superuser,omitempty"`
	Counts    map[string]int `json:"counts,omitempty"` // tables per database, just before the dump
}

// Record is everything known about one database container's backups.
type Record struct {
	Tried     time.Time `json:"tried,omitzero"` // the last scheduled try
	Good      *Good     `json:"good,omitempty"`
	Tested    *Run      `json:"tested,omitempty"`    // the last good restore test
	Alert     string    `json:"alert,omitempty"`     // what was reported about its backups and still holds
	TestAlert string    `json:"testAlert,omitempty"` // the same for its restore tests
	Runs      []Run     `json:"runs"`                // newest first
}

func (r *Record) last(kind string) *Run {
	for i := range r.Runs {
		if r.Runs[i].Kind == kind {
			c := r.Runs[i]
			c.Log = ""
			return &c
		}
	}
	return nil
}

func (r *Record) add(run Run) {
	r.Runs = append([]Run{run}, r.Runs...)
	if len(r.Runs) > keepRuns {
		// The newest run of each kind stays: a month of backups must not push out the only
		// restore test.
		i := len(r.Runs) - 1
		for i > 0 && !slices.ContainsFunc(r.Runs[:i], func(x Run) bool { return x.Kind == r.Runs[i].Kind }) {
			i--
		}
		r.Runs = slices.Delete(r.Runs, i, i+1)
	}
	for i := keepLogs; i < len(r.Runs); i++ {
		r.Runs[i].Log = ""
	}
}

func (r *Record) newest() time.Time {
	if len(r.Runs) == 0 {
		return r.Tried
	}
	return r.Runs[0].Started
}

func loadRecords(path string) map[string]*Record {
	recs := map[string]*Record{}
	fi, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return recs
	}
	if err == nil && fi.Size() > maxFile {
		err = errors.New("it is too large")
	}
	if err == nil {
		var b []byte
		if b, err = os.ReadFile(path); err == nil {
			err = json.Unmarshal(b, &recs)
		}
	}
	if err != nil {
		// Kept aside, not overwritten: the backups themselves are not affected.
		log.Printf("db-backup: cannot read %s, starting an empty history: %v", path, err)
		_ = os.Rename(path, path+".bad")
		return map[string]*Record{}
	}
	for name, r := range recs {
		if r == nil {
			delete(recs, name)
		}
	}
	return recs
}

// saveRecords drops the oldest records of databases that are not backed up any more once
// there are too many. The caller holds the lock.
func (m *Manager) saveRecords() {
	if over := len(m.recs) - 2*maxDatabases; over > 0 {
		b := m.st.Snapshot().DBBackup
		var old []string
		for name := range m.recs {
			if b == nil {
				old = append(old, name)
			} else if _, on := b.DBs[name]; !on {
				old = append(old, name)
			}
		}
		sort.Slice(old, func(i, j int) bool { return m.recs[old[i]].newest().Before(m.recs[old[j]].newest()) })
		for _, name := range old[:min(over, len(old))] {
			delete(m.recs, name)
		}
	}
	b, err := json.Marshal(m.recs)
	if err == nil {
		err = store.WriteFileAtomic(m.path, b, 0o600)
	}
	if err != nil {
		log.Printf("db-backup: saving the history: %v", err)
	}
}
