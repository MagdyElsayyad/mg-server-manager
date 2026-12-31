package alerts

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"time"

	"servergate/internal/docker"
	"servergate/internal/pm2"
)

// An app that crashes and is started again at once looks healthy whenever it is looked at.
// What gives it away is how often that happens: crashLimit restarts in crashWindow open an
// alert, and crashQuiet without one closes it.
const (
	crashLimit  = 5
	crashWindow = 10 * time.Minute
	crashQuiet  = 15 * time.Minute
)

// lookSlack covers the time between Docker's container list and the look at it: the
// collector reads every container's stats in between.
const lookSlack = 20 * time.Second

// crashWatch finds containers and PM2 apps that crash and come back. Its zero value does
// nothing until WatchCrashes. Only the sampling loop uses it, through Evaluate.
type crashWatch struct {
	dc     *docker.Client
	list   func() ([]docker.Container, error)
	ctrs   map[string]*ctrCrash // by container ID, those that started lately
	looked time.Time            // when the list was last read
	began  bool                 // the alerts from before a restart were taken over

	pm2Watch
}

// WatchCrashes makes Evaluate look for apps that crash and come back too. Call it before
// the collector runs.
func (m *Manager) WatchCrashes(dc *docker.Client) {
	m.crash.dc = dc
	m.crash.list = func() ([]docker.Container, error) {
		list, _, err := m.col.Containers()
		return list, err
	}
	m.crash.procs = m.col.PM2Watch()
	m.crash.ask = func(ctx context.Context, d pm2.Daemon) ([]pm2.App, error) {
		// The helper runs from this container's own image, as on the Memory page.
		host, err := os.Hostname()
		if err != nil {
			return nil, err
		}
		self, err := dc.Inspect(ctx, host)
		if err != nil {
			return nil, err
		}
		return pm2.Call(ctx, dc, self.Image, d, pm2.Request{Action: "list"})
	}
}

// check adds what is wrong to cond.
func (w *crashWatch) check(on bool, now time.Time, cond map[string]string) {
	if w.list == nil {
		return
	}
	if !on { // turned on again, it starts over
		w.ctrs, w.looked = nil, time.Time{}
		w.forget()
		return
	}
	w.checkContainers(now, cond)
	w.checkPM2(now, cond)
}

// restarts is when one app was restarted lately, and the alert that is open about it.
type restarts struct {
	at   []restart // within crashWindow, oldest first
	last time.Time
	msg  string // "" while no alert is open
}

type restart struct {
	t time.Time
	n int
}

func (r *restarts) add(now time.Time, n int) {
	if n > 0 {
		r.at, r.last = append(r.at, restart{now, n}), now
	}
}

func (r *restarts) count(now time.Time) (n int) {
	for len(r.at) > 0 && now.Sub(r.at[0].t) > crashWindow {
		r.at = r.at[1:]
	}
	for _, x := range r.at {
		n += x.n
	}
	return n
}

func (r *restarts) quiet(now time.Time) bool { return now.Sub(r.last) >= crashQuiet }

// ---- containers ---------------------------------------------------------------------

type ctrCrash struct {
	name       string
	count      int       // Docker's restart count when last read, -1 before that
	looked     time.Time // when it was read
	pending    bool      // reading it failed
	restarting bool
	loop       bool // reached crashLimit
	exit       string
	oom        time.Time // when a lack of memory last killed it
	limit      int64     // its memory limit, 0 for none
	oomExit    bool      // it ended that way, and stays down
	looped     bool      // it is down, and its alert was open when it ended
	stopped    bool      // someone stopped it then
	r          restarts
}

func (w *crashWatch) checkContainers(now time.Time, cond map[string]string) {
	list, err := w.list()
	if err == nil {
		w.lookAtContainers(list, now)
	}
	for _, c := range w.ctrs {
		if err == nil { // without a list nobody knows whether it is quiet
			if c.r.quiet(now) {
				c.r.msg, c.loop = "", false
			}
			if now.Sub(c.oom) >= crashQuiet {
				c.oom = time.Time{}
			}
		}
		// The same key as the alerts about a container's state: a loop is seen restarting
		// at one sample and running at the next, and is still one problem.
		key := "ctr." + c.name
		if c.stopped { // whatever its exit code is: "docker stop" often ends in 137
			delete(cond, key)
		}
		if c.r.msg != "" && (cond[key] == "" || c.loop && c.restarting) {
			cond[key] = c.r.msg
		}
		if c.oomExit && cond[key] != "" {
			cond[key] += ": it ran out of memory"
		}
		if !c.oom.IsZero() {
			why := "it has no limit of its own"
			if c.limit > 0 {
				why = fmt.Sprintf("its limit is %d MB", c.limit>>20)
			}
			cond["oom."+c.name] = fmt.Sprintf("Container %s ran out of memory and was killed (%s)", c.name, why)
		}
	}
}

// lookAtContainers asks Docker about the containers that started or ended since the last
// look, which their status in the list tells, and no others.
func (w *crashWatch) lookAtContainers(list []docker.Container, now time.Time) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if w.ctrs == nil {
		w.ctrs = map[string]*ctrCrash{}
	}
	prev := w.looked
	if prev.IsZero() {
		prev = now.Add(-time.Minute)
	}
	w.looked = now
	since := prev.Add(-lookSlack)
	here := make(map[string]bool, len(list))
	var back []string // running again after a crash
	for _, ct := range list {
		if ct.ShortLived() {
			continue
		}
		here[ct.ID] = true
		c := w.ctrs[ct.ID]
		from := since
		if c != nil {
			c.name, c.restarting = ct.Name(), ct.State == "restarting"
			if ct.State != "exited" && ct.State != "dead" {
				c.looped, c.stopped = false, false
			}
			if c.looked.After(from) {
				from = c.looked
			}
		}
		code, age, recent := statusAge(ct.Status)
		recent = recent && !now.Add(-age).Before(from) || c != nil && c.pending
		switch ct.State {
		case "restarting":
		case "running":
			if !recent {
				continue
			}
		case "exited", "dead":
			// Whatever ended it, it does not come back: the alert about its state says so,
			// unless someone stopped it to end the loop.
			if c != nil {
				if c.r.msg != "" {
					c.looped, recent = true, true
				}
				c.r, c.loop = restarts{}, false
			}
			if !recent || code == "0" {
				continue
			}
		default:
			continue
		}
		if c == nil {
			c = &ctrCrash{name: ct.Name(), count: -1, restarting: ct.State == "restarting"}
			w.ctrs[ct.ID] = c
		}
		info, err := w.dc.CrashInfo(ctx, ct.ID)
		c.pending = err != nil
		if err != nil {
			continue
		}
		c.looked = now
		n := c.restartsSince(info.RestartCount, now.Sub(prev), now.Sub(time.Unix(ct.Created, 0)))
		c.count, c.limit, c.oomExit = info.RestartCount, info.HostConfig.Memory, false
		if ct.State == "exited" || ct.State == "dead" {
			c.oomExit = info.State.OOMKilled
			c.stopped = c.looped && info.StoppedOnPurpose()
			continue
		}
		c.r.add(now, n)
		// Not ct.State: it can have started or crashed again since the list was made.
		if info.State.Running && !info.State.Restarting {
			if n > 0 {
				c.exit = code // the list may still have it
				back = append(back, ct.ID)
			}
			continue
		}
		c.exit = strconv.Itoa(info.State.ExitCode)
		if info.State.OOMKilled && n > 0 {
			c.oom = now
		}
	}
	if len(back) > 0 { // Docker forgets a container's last exit when it runs again
		exits, _ := w.dc.Exits(ctx, since, now)
		for _, id := range back {
			c := w.ctrs[id]
			c.exit = cmp.Or(exits[id].Code, c.exit)
			if exits[id].OOM {
				c.oom = now
			}
		}
	}
	for id, c := range w.ctrs {
		if !here[id] { // removed, or replaced by a new one that starts from zero
			delete(w.ctrs, id)
			continue
		}
		c.judge(now)
	}
}

// restartsSince is how many restarts a new restart count of Docker's stands for. Starting
// a container by hand sets the count to 0, so deliberate restarts are never among them.
func (c *ctrCrash) restartsSince(count int, gap, age time.Duration) int {
	switch {
	case c.count < 0 && age < crashWindow:
		return count // all of them happened lately
	case c.count < 0 || gap > crashWindow:
		// It restarted at least once just now. When the others happened is unknown.
		if count == c.count {
			return 0
		}
		return min(count, 1)
	case count < c.count:
		return count
	}
	return count - c.count
}

// judge opens an alert when the container restarts too often.
func (c *ctrCrash) judge(now time.Time) {
	last := ""
	if c.exit != "" {
		last = fmt.Sprintf(" (last exit code %s)", c.exit)
	}
	n := c.r.count(now)
	switch {
	case n >= crashLimit && !c.loop:
		c.loop = true
		c.r.msg = fmt.Sprintf("Container %s restarted %d times in %d minutes%s", c.name, n, int(crashWindow.Minutes()), last)
	case c.restarting && c.r.msg == "":
		c.r.msg = fmt.Sprintf("Container %s keeps restarting%s", c.name, last)
	}
}

var statusRe = regexp.MustCompile(`^(?:Up|(?:Exited|Restarting) \((\d+)\)) (?:(Less than a second)|(\d+) seconds?|(About a minute)|(\d+) minutes)\b`)

// statusAge reads the exit code and the age from a container's status, such as "Up 5
// seconds" or "Exited (137) 2 minutes ago". Docker rounds the age down. ok is false when
// it is an hour or more, or missing.
func statusAge(status string) (code string, age time.Duration, ok bool) {
	m := statusRe.FindStringSubmatch(status)
	if m == nil {
		return "", 0, false
	}
	switch {
	case m[3] != "":
		n, _ := strconv.Atoi(m[3])
		age = time.Duration(n) * time.Second
	case m[4] != "":
		age = time.Minute
	case m[5] != "":
		n, _ := strconv.Atoi(m[5])
		age = time.Duration(n) * time.Minute
	}
	return m[1], age, true
}
