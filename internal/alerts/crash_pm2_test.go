package alerts

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"servergate/internal/docker"
	"servergate/internal/metrics"
	"servergate/internal/pm2"
)

// pm2Sim is a host whose PM2 daemon runs apps, seen through a fake /proc.
type pm2Sim struct {
	t     *testing.T
	dir   string
	now   time.Time
	next  int // the next PID
	god   int
	apps  []pm2.App // what PM2 answers
	err   error
	asked int
	w     *crashWatch
}

func newPM2Sim(t *testing.T) *pm2Sim {
	p := &pm2Sim{t: t, dir: t.TempDir(), next: 100, now: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	p.w = &crashWatch{list: func() ([]docker.Container, error) { return nil, nil }, pm2Watch: pm2Watch{procs: metrics.NewPM2Watch(p.dir)}}
	p.w.ask = func(context.Context, pm2.Daemon) ([]pm2.App, error) {
		p.asked++
		if p.err != nil {
			return nil, p.err
		}
		return append([]pm2.App(nil), p.apps...), nil
	}
	p.startDaemon()
	return p
}

func (p *pm2Sim) proc(ppid int, comm, title string) int {
	p.t.Helper()
	p.next++
	d := filepath.Join(p.dir, fmt.Sprint(p.next))
	_ = os.Mkdir(d, 0o755)
	for name, s := range map[string]string{
		"stat":    fmt.Sprintf("%d (%s) S %d 1 1 0 -1 0 0 0 0 0 5 5 0 0 20 0 1 0 %d 1000 100 0\n", p.next, comm, ppid, p.next*7),
		"status":  fmt.Sprintf("Name:\t%s\nPPid:\t%d\nUid:\t1000\t1000\t1000\t1000\nVmRSS:\t10 kB\n", comm, ppid),
		"cgroup":  "0::/pm2-demo.service\n",
		"cmdline": title + "\x00",
	} {
		if err := os.WriteFile(filepath.Join(d, name), []byte(s), 0o644); err != nil {
			p.t.Fatal(err)
		}
	}
	return p.next
}

func (p *pm2Sim) startDaemon() {
	p.god = p.proc(1, "PM2 v6.0.5: God", "PM2 v6.0.5: God Daemon (/home/demo/.pm2)")
}

func (p *pm2Sim) kill(pid int) { _ = os.RemoveAll(filepath.Join(p.dir, fmt.Sprint(pid))) }

// app adds an app to PM2 and returns its place in the list.
func (p *pm2Sim) app(name, title string) int {
	p.apps = append(p.apps, pm2.App{ID: len(p.apps), Name: name, Status: "online", PID: p.proc(p.god, "node", title), Started: p.now.UnixMilli()})
	return len(p.apps) - 1
}

func (p *pm2Sim) restart(i int, title string) {
	p.kill(p.apps[i].PID)
	p.apps[i].PID, p.apps[i].Started = p.proc(p.god, "node", title), p.now.UnixMilli()
}

func (p *pm2Sim) down(i int, status string) {
	p.kill(p.apps[i].PID)
	p.apps[i].PID, p.apps[i].Status = 0, status
}

func (p *pm2Sim) sample() map[string]string {
	p.now = p.now.Add(tick)
	cond := map[string]string{}
	p.w.check(true, p.now, cond)
	if q := p.w.asking; q != nil {
		<-q.done
	}
	return cond
}

func (p *pm2Sim) quiet(n int) {
	p.t.Helper()
	for i := range n {
		if got := p.sample(); len(got) > 0 {
			p.t.Fatalf("sample %d: %v", i, got)
		}
	}
}

const api, web = "node /srv/demo/api.js", "node /srv/demo/web.js"

func TestPM2CrashLoop(t *testing.T) {
	p := newPM2Sim(t)
	i := p.app("demo-api", api)
	p.app("demo-web", web)
	p.quiet(20)
	for range 5 {
		p.restart(i, api)
		p.quiet(1)
	}
	got := p.sample()
	if want := "PM2 app demo-api restarted at least 5 times in 10 minutes"; got["pm2.1000.demo-api"] != want || len(got) != 1 {
		t.Fatalf("got %v, want %q", got, want)
	}
	for range 58 {
		if got = p.sample(); len(got) != 1 {
			t.Fatalf("closed too early: %v", got)
		}
	}
	p.sample()
	p.quiet(20)
	if p.asked != 1 {
		t.Errorf("PM2 was asked %d times", p.asked)
	}
}

// In a tight loop the process is another one again when PM2 answers, and may be caught
// before it has its own title.
func TestPM2TightLoop(t *testing.T) {
	p := newPM2Sim(t)
	i := p.app("demo-api", api)
	p.app("demo-web", web)
	p.quiet(20)
	var got map[string]string
	for n := range 7 {
		p.restart(i, api)
		if n%2 == 1 {
			p.restart(i, "node\x00/usr/lib/node_modules/pm2/lib/ProcessContainerFork.js")
		}
		got = p.sample()
		p.restart(i, api)
	}
	if keys(got) != "pm2.1000.demo-api" {
		t.Errorf("got %v", got)
	}
}

func TestPM2NameUnknown(t *testing.T) {
	p := newPM2Sim(t)
	const cmd = "node\x00/srv/demo/api.js\x00--token\x00hunter2"
	i := p.app("demo-api", cmd)
	p.quiet(3)
	p.err = errors.New("PM2 took too long to answer")
	var got map[string]string
	for range 8 {
		p.restart(i, cmd)
		got = p.sample()
	}
	if len(got) != 1 || !strings.HasPrefix(keys(got), "pm2.1000.api.js.") {
		t.Fatalf("got %v", got)
	}
	for _, msg := range got {
		if msg != "PM2 app api.js restarted at least 6 times in 10 minutes" {
			t.Errorf("got %q", msg)
		}
	}
	if p.asked != 1 {
		t.Errorf("PM2 was asked %d times", p.asked)
	}
}

// Without PM2's names, two apps with the same script name in different folders are still
// two alerts: one must not hide the other, or close it when it ends.
func TestPM2NamelessAppsWithSameScript(t *testing.T) {
	p := newPM2Sim(t)
	const one, two = "node /srv/one/index.js", "node /srv/two/index.js"
	i := p.app("one", one)
	j := p.app("two", two)
	p.quiet(3)
	p.err = errors.New("PM2 took too long to answer")
	var got map[string]string
	for range 6 {
		p.restart(i, one)
		p.restart(j, two)
		got = p.sample()
	}
	if len(got) != 2 {
		t.Errorf("got %v, want 2 alerts", got)
	}
}

// Restarting everything, again and again but not 5 times in 10 minutes, is no crash loop;
// nor is reloading a cluster with many workers.
func TestPM2DeliberateRestarts(t *testing.T) {
	p := newPM2Sim(t)
	for i := range 8 {
		p.app("cluster", api)
		p.app(fmt.Sprint("npm-", i), "npm start") // all with the same command line
	}
	p.quiet(5)
	for range 4 { // pm2 restart all
		for i := range p.apps {
			p.restart(i, map[bool]string{true: api, false: "npm start"}[i%2 == 0])
		}
		p.quiet(2)
	}
	p.quiet(41)
	for range 4 { // pm2 reload cluster: each new worker starts before the old one stops
		for i := 0; i < len(p.apps); i += 2 {
			old := p.apps[i].PID
			p.apps[i].PID = p.proc(p.god, "node", api)
			p.quiet(1)
			p.kill(old)
			if i%4 == 0 {
				p.quiet(1)
			}
		}
	}
	p.quiet(41)
	if n := len(p.w.apps); n != 16 {
		t.Errorf("%d apps are followed, want 16", n)
	}
	// pm2 update: another daemon starts everything anew.
	p.kill(p.god)
	p.startDaemon()
	for i := range p.apps {
		p.restart(i, api)
	}
	p.quiet(3)
	if n := len(p.w.apps); n != 16 {
		t.Errorf("%d apps are followed after the daemon was replaced, want 16", n)
	}
	if p.asked != 0 {
		t.Errorf("PM2 was asked %d times", p.asked)
	}
}

func TestPM2ClusterWorkerLoop(t *testing.T) {
	p := newPM2Sim(t)
	for range 4 {
		p.app("cluster", api)
	}
	p.quiet(5)
	var got map[string]string
	for range 6 { // one worker crashes, the others are fine
		p.restart(2, api)
		got = p.sample()
	}
	if keys(got) != "pm2.1000.cluster" {
		t.Errorf("got %v", got)
	}
}

// Two apps with the same command line, one of them stopped: the other one's restarts are
// all its own.
func TestPM2SameCommand(t *testing.T) {
	p := newPM2Sim(t)
	stopped := p.app("one", "npm start")
	i := p.app("two", "npm start")
	p.quiet(5)
	p.down(stopped, "stopped")
	p.quiet(5)
	var got map[string]string
	for n := range 5 {
		if len(got) > 0 {
			t.Fatalf("after %d restarts: %v", n, got)
		}
		p.restart(i, []string{"npm start", "node\x00/usr/lib/node_modules/pm2/lib/ProcessContainerFork.js"}[n%2])
		got = p.sample()
	}
	if keys(got) != "pm2.1000.two" { // PM2 told its name when the other one was stopped
		t.Errorf("got %v", got)
	}
}

// Some apps rename their process once they run, so the first process that replaces one
// has another command line.
func TestPM2TitleChanges(t *testing.T) {
	p := newPM2Sim(t)
	i := p.app("shop", "next-server (v15.0.0)")
	p.quiet(5)
	for range 5 {
		p.restart(i, "node /srv/demo/next")
		p.quiet(1)
	}
	if got := p.sample(); keys(got) != "pm2.1000.shop" {
		t.Errorf("got %v", got)
	}
}

// PM2 gives up on an app that crashes 16 times within a second of its start. That is over
// in seconds, so all /proc shows is an app that went away.
func TestPM2GaveUp(t *testing.T) {
	p := newPM2Sim(t)
	i := p.app("demo-api", api)
	stopped := p.app("demo-web", web)
	old := p.app("old", "node /srv/demo/old.js")
	p.down(old, "errored") // broken since before the gate started
	p.quiet(20)

	p.down(stopped, "stopped") // on purpose
	p.quiet(20)
	if p.asked != 1 {
		t.Errorf("asked %d times about one stopped app", p.asked)
	}

	p.apps[i].Started = p.now.Add(5 * time.Second).UnixMilli()
	p.down(i, "errored")
	p.quiet(2)
	got := p.sample()
	if want := "PM2 app demo-api keeps crashing, and PM2 stopped restarting it"; got["pm2.1000.demo-api"] != want || len(got) != 1 {
		t.Fatalf("got %v, want %q", got, want)
	}
	p.asked = 0
	for range 4 * 60 * 24 { // it stays open for as long as the app is down
		if got = p.sample(); len(got) != 1 {
			t.Fatalf("closed while it is down: %v", got)
		}
	}
	if p.asked < 4 || p.asked > 8 {
		t.Errorf("PM2 was asked %d times in a day", p.asked)
	}
	p.apps[i].Status = "online"
	p.restart(i, api) // fixed
	for range 60 {
		if got = p.sample(); len(got) != 1 {
			t.Fatalf("closed too early: %v", got)
		}
	}
	p.sample()
	p.quiet(20)

	// Broken again, and this time removed.
	p.apps[i].Started = p.now.UnixMilli()
	p.down(i, "errored")
	p.quiet(2)
	if got = p.sample(); len(got) != 1 {
		t.Fatalf("got %v", got)
	}
	p.apps = nil
	for range 4 * 16 {
		got = p.sample()
	}
	if len(got) != 0 {
		t.Errorf("the app was removed: %v", got)
	}
	p.quiet(4 * 61)
	if len(p.w.apps) != 0 {
		t.Errorf("still followed: %+v", p.w.apps[0])
	}
}

// The helper often fails just when it matters: Docker restarts, the database goes away, and
// the app crashes until PM2 gives up.
func TestPM2GaveUpWhileHelperFails(t *testing.T) {
	p := newPM2Sim(t)
	i := p.app("demo-api", api)
	p.quiet(20)
	p.err = errors.New("Docker does not answer")
	p.apps[i].Started = p.now.UnixMilli()
	p.down(i, "errored")
	p.quiet(8)
	p.err = nil
	var got map[string]string
	for range 4 * 5 {
		got = p.sample()
	}
	if keys(got) != "pm2.1000.demo-api" || p.asked != 2 {
		t.Errorf("asked %d times, got %v", p.asked, got)
	}

	// A helper that never works is not started for ever, and the app is forgotten.
	p = newPM2Sim(t)
	i = p.app("demo-api", api)
	p.quiet(20)
	p.err = errors.New("Docker does not answer")
	p.down(i, "stopped")
	p.quiet(4 * 60 * 24 * 3)
	if p.asked != maxFails || len(p.w.apps) != 0 {
		t.Errorf("asked %d times, %d apps are followed", p.asked, len(p.w.apps))
	}
}

// Hiccups of the past do not delay the alert about an app that ran well since.
func TestPM2GaveUpLongAfterHiccups(t *testing.T) {
	p := newPM2Sim(t)
	i := p.app("demo-api", api)
	p.quiet(20)
	for range 4 { // each time PM2 is asked, and says it is between two starts
		p.apps[i].Started = p.now.UnixMilli()
		p.down(i, "waiting restart")
		p.quiet(3)
		p.apps[i].Status = "online"
		p.restart(i, api)
		p.quiet(4 * 90)
	}
	if p.asked != 4 {
		t.Errorf("PM2 was asked %d times", p.asked)
	}
	p.restart(i, api) // seen once between its last crashes
	p.quiet(1)
	p.apps[i].Started = p.now.UnixMilli()
	p.down(i, "errored")
	var got map[string]string
	n := 0
	for ; len(got) == 0 && n < 4*60*24; n++ {
		got = p.sample()
	}
	if n > 4 {
		t.Errorf("the alert came after %s", time.Duration(n)*tick)
	}
}

// An open alert says nothing of "resolved" while nobody knows why the app is away.
func TestPM2LoopThenHelperFails(t *testing.T) {
	for _, status := range []string{"errored", "stopped"} {
		p := newPM2Sim(t)
		i := p.app("demo-api", api)
		p.quiet(20)
		for range 6 {
			p.restart(i, api)
			p.sample()
		}
		p.err = errors.New("Docker does not answer")
		p.apps[i].Started = p.now.UnixMilli()
		p.down(i, status)
		for range 4 * 60 * 48 { // longer than it takes to give up on an app without an alert
			if got := p.sample(); len(got) != 1 {
				t.Fatalf("%s: closed while the helper fails: %v", status, got)
			}
		}
		p.err = nil
		var got map[string]string
		for range 4 * 60 * 25 {
			got = p.sample()
		}
		if open := len(got) == 1; open != (status == "errored") {
			t.Errorf("%s: got %v", status, got)
		}
	}
}

// Stopping an app that crashes closes its alert within about a minute, also when it was
// stopped before.
func TestPM2StoppedAgain(t *testing.T) {
	p := newPM2Sim(t)
	i := p.app("demo-api", api)
	p.quiet(20)
	p.down(i, "stopped")
	p.quiet(8)
	p.apps[i].Status = "online"
	var got map[string]string
	for range 6 {
		p.restart(i, api)
		got = p.sample()
	}
	if len(got) != 1 {
		t.Fatalf("got %v", got)
	}
	p.down(i, "stopped")
	for range 6 {
		got = p.sample()
	}
	if len(got) != 0 {
		t.Errorf("stopped, and still open: %v", got)
	}
}

// An app that stays down for a while in each cycle (restart_delay) must not start a helper
// in each one, whether the helper works, fails, or answers only when the app is back.
func TestPM2LoopIsRarelyAsked(t *testing.T) {
	for _, mode := range []string{"works", "fails", "slow", "slow and fails"} {
		p := newPM2Sim(t)
		i := p.app("demo-api", api)
		p.quiet(20)
		if strings.HasSuffix(mode, "fails") {
			p.err = errors.New("PM2 took too long to answer")
		}
		slow, answer := strings.HasPrefix(mode, "slow"), make(chan struct{})
		if slow {
			ask := p.w.ask
			p.w.ask = func(ctx context.Context, d pm2.Daemon) ([]pm2.App, error) { <-answer; return ask(ctx, d) }
		}
		var got map[string]string
		for k := range 4 * 60 {
			switch k % 4 { // up at one sample, down at three
			case 0:
				p.apps[i].Status = "online"
				p.restart(i, api)
			case 1:
				p.down(i, "waiting restart")
			}
			p.now = p.now.Add(tick)
			got = map[string]string{}
			p.w.check(true, p.now, got)
			if q := p.w.asking; q != nil && (!slow || k%4 == 0) {
				if slow {
					answer <- struct{}{}
				}
				<-q.done
			}
		}
		close(answer)
		if len(got) != 1 {
			t.Errorf("%s: got %v", mode, got)
		}
		if p.asked > 4 {
			t.Errorf("%s: PM2 was asked %d times in an hour", mode, p.asked)
		}
	}
}

// The fixed version runs from another folder, so it does not look like the broken one.
func TestPM2FixedUnderAnotherCommand(t *testing.T) {
	p := newPM2Sim(t)
	i := p.app("demo-api", "node /srv/demo/releases/41/api.js")
	p.app("demo-web", web)
	p.quiet(20)
	p.apps[i].Started = p.now.UnixMilli()
	p.down(i, "errored")
	for range 4 * 60 * 8 {
		p.sample()
	}
	// Other new processes do not start a helper each.
	p.asked = 0
	var jobs [2]int
	for n := range 4 * 60 {
		for i := range jobs {
			p.kill(jobs[i])
			jobs[i] = p.proc(p.god, "node", fmt.Sprint("node /srv/demo/job.js ", n, i))
		}
		if got := p.sample(); len(got) != 1 {
			t.Fatalf("closed while it is down: %v", got)
		}
	}
	if p.asked > 13 {
		t.Errorf("PM2 was asked %d times in an hour", p.asked)
	}
	p.apps[i].Status = "online"
	p.restart(i, "node /srv/demo/releases/42/api.js")
	for range 4*5 + 2 {
		p.sample()
	}
	if got := p.sample(); len(got) != 0 {
		t.Errorf("still open: %v", got)
	}
}

// A new app that is first seen as PM2's wrapper is not the one PM2 gave up on; but that one,
// started again, is known at the next look.
func TestPM2WrapperAfterGaveUp(t *testing.T) {
	const wrapper = "node\x00/usr/lib/node_modules/pm2/lib/ProcessContainerFork.js"
	p := newPM2Sim(t)
	i := p.app("demo-api", api)
	p.quiet(20)
	p.apps[i].Started = p.now.UnixMilli()
	p.down(i, "errored")
	p.quiet(2)
	p.sample()
	retitle := func(i int, title string) {
		if err := os.WriteFile(filepath.Join(p.dir, fmt.Sprint(p.apps[i].PID), "cmdline"), []byte(title+"\x00"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	j := p.app("demo-new", wrapper)
	p.sample()
	retitle(j, "node /srv/demo/new.js")
	for range 4 * 60 {
		if got := p.sample(); keys(got) != "pm2.1000.demo-api" {
			t.Fatalf("got %v", got)
		}
	}
	p.apps[i].Status = "online"
	p.restart(i, wrapper)
	p.sample()
	retitle(i, api)
	for range 4*15 + 1 {
		p.sample()
	}
	p.quiet(20)
	if len(p.w.apps) != 2 {
		t.Errorf("%d apps are followed, want 2", len(p.w.apps))
	}
}

// An answer from before an app went away says nothing about why it did.
func TestPM2OldAnswer(t *testing.T) {
	p := newPM2Sim(t)
	i, j := p.app("demo-api", api), p.app("demo-web", web)
	p.quiet(3)
	p.down(i, "stopped")
	p.quiet(1)
	old, hold := append([]pm2.App(nil), p.apps...), make(chan struct{})
	ask := p.w.ask
	p.w.ask = func(context.Context, pm2.Daemon) ([]pm2.App, error) { <-hold; return old, nil }
	p.now = p.now.Add(tick)
	p.w.check(true, p.now, map[string]string{}) // asks about demo-api
	p.w.ask = ask
	p.apps[j].Started = p.now.UnixMilli()
	p.down(j, "errored")
	p.now = p.now.Add(tick)
	p.w.check(true, p.now, map[string]string{})
	close(hold)
	<-p.w.asking.done
	var got map[string]string
	for range 25 {
		got = p.sample()
	}
	if keys(got) != "pm2.1000.demo-web" {
		t.Errorf("got %v", got)
	}
}

// A job that ends by itself every few minutes must not start a helper each time.
func TestPM2JobIsRarelyAsked(t *testing.T) {
	p := newPM2Sim(t)
	i := p.app("job", "node /srv/demo/job.js")
	for range 6 * 12 { // every 5 minutes for 6 hours
		p.quiet(2)
		p.down(i, "stopped")
		p.quiet(18)
		p.restart(i, "node /srv/demo/job.js")
	}
	if p.asked > 6 {
		t.Errorf("PM2 was asked %d times in 6 hours", p.asked)
	}
}

func TestPM2ProcUnreadable(t *testing.T) {
	p := newPM2Sim(t)
	i := p.app("demo-api", api)
	p.quiet(3)
	for range 6 {
		p.restart(i, api)
		p.sample()
	}
	hidden := p.dir + "-hidden"
	if err := os.Rename(p.dir, hidden); err != nil {
		t.Fatal(err)
	}
	for range 100 {
		if got := p.sample(); len(got) != 1 {
			t.Fatalf("got %v", got)
		}
	}
}

func TestPM2LabelIsHarmless(t *testing.T) {
	a := &pm2App{name: "a\r\nBcc: x@example.com\x1b[31m" + strings.Repeat("é", 100)}
	if s := a.label(); strings.ContainsAny(s, "\r\n\x1b") || len([]rune(s)) > 61 {
		t.Errorf("%q", s)
	}
	for _, name := range []string{"@everyone", "@here", "<!channel>", "<@123>"} {
		for _, a := range []*pm2App{{name: name}, {proc: metrics.PM2Proc{Script: name}}} {
			if s := a.label(); strings.Contains(s, "@everyone") || strings.Contains(s, "@here") || strings.ContainsAny(s, "<>") {
				t.Errorf("%q notifies people in a chat", s)
			}
		}
	}
}

// When many apps crash at different moments and PM2 names none of them, each one needs an
// answer. That must not start a helper container at every sample.
func TestPM2HelpersAreLimited(t *testing.T) {
	p := newPM2Sim(t)
	p.err = errors.New("PM2 does not answer")
	const n = 30
	for i := range n {
		p.app(fmt.Sprintf("demo-%d", i), fmt.Sprintf("node /srv/demo/app-%d.js", i))
	}
	p.quiet(3)
	samples := n + 20
	var got map[string]string
	for k := range samples {
		for i := range n {
			if k >= i && k < i+crashLimit { // each a sample later than the one before
				p.restart(i, fmt.Sprintf("node /srv/demo/app-%d.js", i))
			}
		}
		got = p.sample()
	}
	if len(got) != n {
		t.Errorf("%d alerts, want %d", len(got), n)
	}
	if most := int(time.Duration(samples)*tick/time.Minute) + 1; p.asked > most {
		t.Errorf("PM2 was asked %d times in %s, want at most %d", p.asked, time.Duration(samples)*tick, most)
	}
}
