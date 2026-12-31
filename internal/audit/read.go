package audit

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"
)

// Filter picks entries. Empty fields match everything.
type Filter struct {
	Before int64 // only entries older than this ID
	Limit  int
	Server string // server ID
	User   string
	Text   string // part of the action, user, IP or server name, in any case
}

// match expects Text in lower case.
func (f *Filter) match(e *Entry) bool {
	if (f.Before > 0 && e.ID >= f.Before) || (f.Server != "" && e.Server != f.Server) || (f.User != "" && e.User != f.User) {
		return false
	}
	if f.Text == "" {
		return true
	}
	return slices.ContainsFunc([]string{e.Action, e.User, e.IP, e.Name}, func(s string) bool {
		return strings.Contains(strings.ToLower(s), f.Text)
	})
}

// Page returns up to Limit entries, newest first, and whether older ones match too. It
// reads the files line by line and holds no more than one page, so it costs little
// memory however large they are.
func (l *Log) Page(f Filter) (list []Entry, more bool, err error) {
	if l.path == "" {
		return nil, false, nil
	}
	f.Text = strings.ToLower(f.Text)
	want := max(f.Limit, 1) + 1 // one more tells whether there is a next page
	// Both files are opened before anything can rename them, and read without the
	// lock: a long read holds up no action.
	files, err := l.open()
	defer func() {
		for _, x := range files {
			x.f.Close()
		}
	}()
	if err != nil {
		return nil, false, err
	}
	for _, x := range files {
		if len(list) >= want {
			break
		}
		part, err := newest(io.NewSectionReader(x.f, 0, x.size), &f, want-len(list))
		if err != nil {
			return nil, false, err
		}
		slices.Reverse(part)
		list = append(list, part...)
	}
	if len(list) == want {
		return list[:want-1], true, nil
	}
	return list, false, nil
}

type openFile struct {
	f    *os.File
	size int64
}

func (l *Log) open() (out []openFile, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, p := range []string{l.path, l.path + ".1"} {
		f, err := os.Open(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return out, err
		}
		st, err := f.Stat()
		if err != nil {
			f.Close()
			return out, err
		}
		out = append(out, openFile{f, st.Size()})
	}
	return out, nil
}

// newest returns the last n entries of r that match, oldest first. A line that is not
// an entry (cut off by a crash, or edited by hand) is skipped.
func newest(r io.Reader, f *Filter, n int) ([]Entry, error) {
	br := bufio.NewReaderSize(r, 16<<10)
	var keep []Entry
	for {
		line, err := br.ReadSlice('\n')
		tooLong := errors.Is(err, bufio.ErrBufferFull) // far longer than any entry
		for errors.Is(err, bufio.ErrBufferFull) {
			_, err = br.ReadSlice('\n')
		}
		if err != nil && err != io.EOF {
			return nil, err
		}
		var e Entry
		if !tooLong && json.Unmarshal(line, &e) == nil && e.ID > 0 && f.match(&e) {
			if len(keep) >= 2*n {
				keep = keep[:copy(keep, keep[len(keep)-n+1:])]
			}
			keep = append(keep, e)
		}
		if err == io.EOF {
			return keep[max(0, len(keep)-n):], nil
		}
	}
}
