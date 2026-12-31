package audit

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func testLog(t *testing.T, max int64) (*Log, *time.Time) {
	t.Helper()
	l := Open(filepath.Join(t.TempDir(), "activity.jsonl"), max)
	now := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	l.now = func() time.Time { return now }
	return l, &now
}

func page(t *testing.T, l *Log, f Filter) ([]Entry, bool) {
	t.Helper()
	if f.Limit == 0 {
		f.Limit = 1000
	}
	list, more, err := l.Page(f)
	if err != nil {
		t.Fatal(err)
	}
	return list, more
}

func actions(list []Entry) string {
	var out []string
	for _, e := range list {
		s := e.Action
		if e.Again > 0 {
			s += fmt.Sprintf(" +%d", e.Again)
		}
		out = append(out, s)
	}
	return strings.Join(out, ",")
}

func TestPaging(t *testing.T) {
	l, _ := testLog(t, DefaultMax)
	for i := range 7 { // all at the same moment: the ids still order them
		l.Add(Entry{Action: fmt.Sprintf("a%d", i), User: "admin"})
	}
	list, more := page(t, l, Filter{Limit: 3})
	if actions(list) != "a6,a5,a4" || !more {
		t.Fatalf("first page: %s more=%v", actions(list), more)
	}
	list, more = page(t, l, Filter{Limit: 3, Before: list[2].ID})
	if actions(list) != "a3,a2,a1" || !more {
		t.Fatalf("second page: %s more=%v", actions(list), more)
	}
	list, more = page(t, l, Filter{Limit: 3, Before: list[2].ID})
	if actions(list) != "a0" || more {
		t.Fatalf("last page: %s more=%v", actions(list), more)
	}
	// After a restart with the clock set back, new entries are still the newest.
	l2 := Open(l.path, DefaultMax)
	l2.now = func() time.Time { return time.Date(2029, 1, 1, 0, 0, 0, 0, time.UTC) }
	l2.Add(Entry{Action: "b"})
	if list, _ := page(t, l2, Filter{Limit: 2}); actions(list) != "b,a6" {
		t.Fatalf("after reopening: %s", actions(list))
	}
	if st, _ := os.Stat(l.path); st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode())
	}
}

func TestFilters(t *testing.T) {
	l, _ := testLog(t, DefaultMax)
	l.Add(Entry{Action: "Stopped container demo-web", User: "admin", Server: "local", Name: "core", IP: "203.0.113.7"})
	l.Add(Entry{Action: "Stopped container demo-db", User: "admin", Server: "abc", Name: "Web-2"})
	l.Add(Entry{Action: "Failed to sign in", User: "unknown"})
	for _, c := range []struct {
		f    Filter
		want string
	}{
		{Filter{Server: "abc"}, "Stopped container demo-db"},
		{Filter{User: "unknown"}, "Failed to sign in"},
		{Filter{Text: "DEMO-WEB"}, "Stopped container demo-web"},
		{Filter{Text: "web-2"}, "Stopped container demo-db"},
		{Filter{Text: "203.0.113"}, "Stopped container demo-web"},
		{Filter{Text: "web", Server: "local"}, "Stopped container demo-web"},
		{Filter{Text: "nothing"}, ""},
	} {
		if list, _ := page(t, l, c.f); actions(list) != c.want {
			t.Errorf("%+v: %s", c.f, actions(list))
		}
	}
}

func TestRotation(t *testing.T) {
	const max = 4 << 10
	l, _ := testLog(t, max)
	for i := range 200 {
		l.Add(Entry{Action: fmt.Sprintf("action-%03d", i), User: "admin"})
	}
	files, _ := os.ReadDir(filepath.Dir(l.path))
	if len(files) != 2 {
		t.Fatalf("%d files, want the current and one older", len(files))
	}
	for _, f := range files {
		if st, _ := f.Info(); st.Size() > max {
			t.Fatalf("%s holds %d bytes, over %d", f.Name(), st.Size(), max)
		}
	}
	list, _ := page(t, l, Filter{})
	if len(list) < 20 || list[0].Action != "action-199" {
		t.Fatalf("%d entries, newest %q", len(list), list[0].Action)
	}
	for i, e := range list { // across both files, without a gap
		if want := fmt.Sprintf("action-%03d", 199-i); e.Action != want {
			t.Fatalf("entry %d is %s, want %s", i, e.Action, want)
		}
	}
}

func TestDamagedLines(t *testing.T) {
	l, _ := testLog(t, DefaultMax)
	l.Add(Entry{Action: "one"})
	f, err := os.OpenFile(l.path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	// A line far too long, a line edited by hand, and one cut off by a crash.
	fmt.Fprintf(f, "%s\nnot json\n{\"id\":99,\"act", strings.Repeat("x", 100<<10))
	f.Close()
	if list, _ := page(t, l, Filter{}); actions(list) != "one" {
		t.Fatalf("with a cut-off end: %s", actions(list))
	}
	l = Open(l.path, DefaultMax)
	l.Add(Entry{Action: "two"}) // must not be glued to the cut-off line
	if list, _ := page(t, l, Filter{}); actions(list) != "two,one" {
		t.Fatalf("after a new entry: %s", actions(list))
	}
}

func TestRepeats(t *testing.T) {
	l, now := testLog(t, DefaultMax)
	bad := Entry{Action: "Failed to sign in", User: "unknown", IP: "203.0.113.7"}
	for range 5 {
		l.AddRepeat(bad)
	}
	l.AddRepeat(Entry{Action: "Failed to sign in", User: "unknown", IP: "203.0.113.8"})
	if list, _ := page(t, l, Filter{}); actions(list) != "Failed to sign in,Failed to sign in" {
		t.Fatalf("at first: %s", actions(list))
	}
	*now = now.Add(61 * time.Second)
	l.mu.Lock()
	l.flush(*now, false) // what the timer does
	l.mu.Unlock()
	if list, _ := page(t, l, Filter{Limit: 1}); actions(list) != "Failed to sign in +4" || list[0].IP != "203.0.113.7" {
		t.Fatalf("after a minute: %s", actions(list))
	}
	l.AddRepeat(bad)
	l.Flush() // the gate stops
	if list, _ := page(t, l, Filter{Limit: 1}); actions(list) != "Failed to sign in +1" {
		t.Fatalf("at the end: %s", actions(list))
	}
}

// Someone with many addresses must not push the real actions out of the log.
func TestFloodIsBounded(t *testing.T) {
	l, now := testLog(t, DefaultMax)
	l.Add(Entry{Action: "real", User: "admin"})
	const tries = 5000
	for i := range tries {
		*now = now.Add(500 * time.Millisecond) // about 42 minutes in all
		l.AddRepeat(Entry{Action: "Failed to sign in", User: "unknown", IP: fmt.Sprintf("2001:db8::%x", i)})
	}
	if len(l.folds) > hourLines+1 {
		t.Fatalf("%d folds in memory", len(l.folds))
	}
	l.Flush()
	list, _ := page(t, l, Filter{})
	if len(list) > hourLines+7 {
		t.Fatalf("%d lines from strangers in under an hour", len(list)-1)
	}
	n := 0
	for _, e := range list[:len(list)-1] {
		if n += e.Again; e.IP != "" { // the entry itself; the shared one only counts
			n++
		}
	}
	if n != tries || list[len(list)-1].Action != "real" {
		t.Fatalf("counted %d of %d tries, oldest entry %q", n, tries, list[len(list)-1].Action)
	}

	// What succeeds has no hourly limit, but memory has one.
	for i := range 2 * maxFolds {
		l.AddRepeat(Entry{Action: "Received a webhook", IP: fmt.Sprintf("2001:db8:1::%x", i), OK: true})
	}
	if len(l.folds) > maxFolds+1 {
		t.Fatalf("%d folds in memory", len(l.folds))
	}
}

func TestCannotWrite(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "gone")
	l := Open(filepath.Join(dir, "activity.jsonl"), DefaultMax)
	l.Add(Entry{Action: "lost"})
	if l.Err() == nil {
		t.Fatal("the failed write is not reported")
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	l.Add(Entry{Action: "kept"})
	if list, _ := page(t, l, Filter{}); l.Err() != nil || actions(list) != "kept" {
		t.Fatalf("after the disk is back: %s, %v", actions(list), l.Err())
	}
	off := Open("", DefaultMax) // no data folder
	off.Add(Entry{Action: "x"})
	off.AddRepeat(Entry{Action: "x"})
	if list, more, err := off.Page(Filter{Limit: 5}); len(list) != 0 || more || err != nil || off.Err() != nil {
		t.Fatal("a log without a file must stay silent")
	}
}

func TestTextIsCleaned(t *testing.T) {
	l, _ := testLog(t, DefaultMax)
	l.Add(Entry{Action: "a\nb\x1b[31m\u202e" + strings.Repeat("é", 1000), User: "\tadmin"})
	list, _ := page(t, l, Filter{})
	if len(list) != 1 || !strings.HasPrefix(list[0].Action, "a b [31m") || len([]rune(list[0].Action)) != 300 || list[0].User != "admin" {
		t.Fatalf("%+v", list)
	}
}

func TestConcurrent(t *testing.T) {
	l, _ := testLog(t, 8<<10)
	l.now = time.Now
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for range 50 {
				l.Add(Entry{Action: "x", User: fmt.Sprint(i)})
				l.AddRepeat(Entry{Action: "y", IP: fmt.Sprint(i)})
				if _, _, err := l.Page(Filter{Limit: 5}); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	list, _ := page(t, l, Filter{})
	for i := 1; i < len(list); i++ {
		if list[i].ID >= list[i-1].ID {
			t.Fatal("ids do not rise")
		}
	}
}

// What only someone with the password can cause is not hidden by strangers' lines.
func TestUnlimitedAfterFlood(t *testing.T) {
	l, now := testLog(t, DefaultMax)
	for i := range 2 * hourLines {
		*now = now.Add(time.Second)
		l.AddRepeat(Entry{Action: "Failed to sign in", User: "unknown", IP: fmt.Sprintf("2001:db8::%x", i)})
	}
	l.AddLimited(Entry{Action: "limited", IP: "203.0.113.9", OK: true})
	l.AddUnlimited(Entry{Action: "code refused", User: "admin", IP: "203.0.113.9"})
	l.AddUnlimited(Entry{Action: "code refused", User: "admin", IP: "203.0.113.9"})
	list, _ := page(t, l, Filter{Text: "203.0.113.9"})
	if actions(list) != "code refused" {
		t.Fatalf("got %q", actions(list))
	}
	l.Flush()
	if list, _ := page(t, l, Filter{Text: "203.0.113.9"}); actions(list) != "code refused +1,code refused" {
		t.Fatalf("after flush: %q", actions(list))
	}
}
