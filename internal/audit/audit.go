// Package audit keeps the activity log: who did what in the panel, and when. It is one
// file of JSON lines that is only added to, so an action costs one small write and
// nothing stays in memory.
package audit

import (
	"encoding/json"
	"io"
	"log"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"
)

// DefaultMax is how large the file grows before it becomes the older one of the two
// files that are kept.
const DefaultMax = 2 << 20

// Entry is one line of the log.
type Entry struct {
	// ID rises with every entry: microseconds since 1970, or one more than the entry
	// before it. Pages start from it.
	ID     int64     `json:"id"`
	T      time.Time `json:"t"`
	User   string    `json:"user,omitempty"`
	IP     string    `json:"ip,omitempty"`
	Server string    `json:"server,omitempty"`     // server ID, "local" for the core's own
	Name   string    `json:"serverName,omitempty"` // its name at that time
	Action string    `json:"action"`
	Status int       `json:"status,omitempty"` // HTTP status, 0 when there was no answer
	OK     bool      `json:"ok"`
	// Again is how many more times the same happened since the entry before it. Only
	// what AddRepeat folds has it.
	Again int `json:"again,omitempty"`
}

// Log is the activity log. Its methods may be called from many goroutines.
type Log struct {
	mu   sync.Mutex
	path string // "" keeps nothing
	max  int64
	now  func() time.Time
	last int64 // ID of the newest entry
	err  error // why the last write failed

	folds map[string]*fold
	timer *time.Timer
	hour  time.Time // start of the hour that used counts
	used  int       // lines strangers caused in it
}

// Open opens the log at path, which is made by the first entry. With an empty path
// nothing is kept.
func Open(path string, maxBytes int64) *Log {
	l := &Log{path: path, max: maxBytes, now: time.Now, folds: map[string]*fold{}}
	if newest, _, err := l.Page(Filter{Limit: 1}); err == nil && len(newest) > 0 {
		l.last = newest[0].ID
	}
	return l
}

// Add writes an entry, stamped with the time now. It never fails an action: a log that
// cannot be written is reported once to the container's log, and by Err.
func (l *Log) Add(e Entry) {
	l.mu.Lock()
	defer l.mu.Unlock()
	e.T = l.now()
	l.write(e)
}

// Err is why the newest entry could not be saved, nil when it was.
func (l *Log) Err() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.err
}

func (l *Log) write(e Entry) {
	if l.path == "" {
		return
	}
	e.User, e.IP = clean(e.User, 64), clean(e.IP, 64)
	e.Server, e.Name = clean(e.Server, 64), clean(e.Name, 100)
	e.Action = clean(e.Action, 300)
	e.T = e.T.UTC().Truncate(time.Millisecond)
	e.ID = max(e.T.UnixMicro(), l.last+1)
	b, err := json.Marshal(e)
	if err == nil {
		err = l.append(append(b, '\n'))
	}
	if err != nil {
		if l.err == nil {
			log.Printf("activity: cannot save the activity log, actions still work: %v", err)
		}
		l.err = err
		return
	}
	l.err, l.last = nil, e.ID
}

func (l *Log) append(line []byte) error {
	if st, err := os.Stat(l.path); err == nil && st.Size() > 0 && st.Size()+int64(len(line)) > l.max {
		if err := os.Rename(l.path, l.path+".1"); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(l.path, os.O_RDWR|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	if size > 0 {
		// A crash can cut the last line off. End it, so this one stays readable.
		var c [1]byte
		if _, err := f.ReadAt(c[:], size-1); err != nil {
			return err
		}
		if c[0] != '\n' {
			line = append([]byte{'\n'}, line...)
		}
	}
	if _, err := f.Write(line); err != nil {
		_ = f.Truncate(size) // a full disk: leave no half line
		return err
	}
	return f.Close()
}

// clean keeps text on one line and short: names come from Docker, agents and forms.
func clean(s string, n int) string {
	s = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return ' '
	}, s))
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}
