package dbbackup

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"servergate/internal/store"
)

// lateAfter is how old the last good backup of a database may get before it is reported.
// A day, the longest a clock change makes it, and an hour for the backup itself.
const lateAfter = 26 * time.Hour

// clock is t's date, days later, at at (HH:MM) in loc. A time that a clock change skips
// or repeats still gives exactly one moment.
func clock(t time.Time, days int, at string, loc *time.Location) time.Time {
	c, err := time.Parse("15:04", at)
	if err != nil {
		c, _ = time.Parse("15:04", DefaultAt)
	}
	n := t.In(loc)
	return time.Date(n.Year(), n.Month(), n.Day()+days, c.Hour(), c.Minute(), 0, 0, loc)
}

// lastSlot is the latest scheduled time that is not in the future.
func lastSlot(now time.Time, at string, loc *time.Location) time.Time {
	if t := clock(now, 0, at, loc); !t.After(now) {
		return t
	}
	return clock(now, -1, at, loc)
}

func nextSlot(now time.Time, at string, loc *time.Location) time.Time {
	if t := clock(now, 0, at, loc); t.After(now) {
		return t
	}
	return clock(now, 1, at, loc)
}

func timeOf(b *store.DBBackup, d store.DBBackupDB) string {
	if d.At != "" {
		return d.At
	}
	return b.At
}

// due lists the databases whose scheduled time has come since it was last tried, the
// longest waiting first. A time that passed while the gate was off counts too.
func due(b *store.DBBackup, tried map[string]time.Time, now time.Time, loc *time.Location) []string {
	if b == nil || b.Kind == "" {
		return nil
	}
	slots := map[string]time.Time{}
	var out []string
	for name, d := range b.DBs {
		slot := lastSlot(now, timeOf(b, d), loc)
		if slot.After(d.From) && slot.After(tried[name]) {
			slots[name] = slot
			out = append(out, name)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if a, b := slots[out[i]], slots[out[j]]; !a.Equal(b) {
			return a.Before(b)
		}
		return out[i] < out[j]
	})
	return out
}

// HostZone is the server's own time zone: the container runs in UTC. hostRoot is where
// the host's / is mounted.
func HostZone(hostRoot string) *time.Location {
	if hostRoot == "" {
		return time.Local
	}
	p := filepath.Join(hostRoot, "etc/localtime")
	// Usually a link to /usr/share/zoneinfo/<name>, which points outside hostRoot from here.
	if to, err := os.Readlink(p); err == nil {
		if _, name, ok := strings.Cut(to, "zoneinfo/"); ok {
			if loc, err := time.LoadLocation(name); err == nil {
				return loc
			}
		}
		return time.Local
	}
	if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && fi.Size() < 1<<20 {
		if b, err := os.ReadFile(p); err == nil {
			name := "server time"
			if n, err := os.ReadFile(filepath.Join(hostRoot, "etc/timezone")); err == nil && len(n) < 100 {
				name = strings.TrimSpace(string(n))
			}
			if loc, err := time.LoadLocationFromTZData(name, b); err == nil {
				return loc
			}
		}
	}
	return time.Local
}
