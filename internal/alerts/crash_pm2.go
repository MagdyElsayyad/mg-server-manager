package alerts

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"servergate/internal/metrics"
	"servergate/internal/pm2"
)

// PM2 restarts an app itself, so an app that crashes shows only as a process that vanished
// and another one with the same command in its place. /proc tells that at every sample.
// What it does not tell, the app's name and whether PM2 gave up on it, PM2 is asked for in
// a helper container: only when an alert is about to open or close, or an app stays away.
const (
	askTimeout  = 20 * time.Second
	askPause    = time.Minute     // between any two questions: each one starts a container
	askGap      = 5 * time.Minute // between questions about apps that stay away
	askAgain    = time.Hour       // for the same app
	maxPause    = 24 * time.Hour  // the longest wait before asking again about a broken app
	maxFails    = 10              // failed questions, over 2 days, before an app that is gone is forgotten
	reloadGap   = 2 * time.Minute // a reload starts the new process, then stops the old one
	maxPM2Slots = 2000
)

type pm2Watch struct {
	procs  *metrics.PM2Watch
	ask    func(context.Context, pm2.Daemon) ([]pm2.App, error)
	apps   []*pm2App
	asking *pm2Answer // the question PM2 has not answered yet: one at a time
	asked  time.Time  // the last question about an app that stayed away
	sent   time.Time  // the last question of any kind

	restored bool // the next look is the first one after a restart with an open alert
}

// pm2App is an app of PM2, or one worker of an app in cluster mode.
type pm2App struct {
	daemon pm2.Daemon
	proc   metrics.PM2Proc
	cmds   []uint64 // the command lines it had, at most 4: some apps change theirs
	prev   int      // the PID before this one
	born   time.Time
	seen   time.Time // when it last ran
	looks  int       // at how many looks it ran
	gone   time.Time // since when it does not run; zero while it does
	name   string    // PM2's name for it, "" until asked
	r      restarts
	key    string // of the open alert

	nameless bool // PM2 did not tell its name

	settled bool      // PM2 said why it is gone, or never answered
	wait    time.Time // not to be asked about before
	pause   time.Duration
	fails   int  // questions in a row that PM2 did not answer
	gaveUp  bool // PM2 stopped restarting it
}

type pm2Answer struct {
	daemon pm2.Daemon
	at     time.Time // when it was asked
	about  []*pm2App // those that were away then
	done   chan struct{}
	apps   []pm2.App
	err    error
}

func (w *pm2Watch) forget() {
	w.apps, w.asking, w.asked, w.restored = nil, nil, time.Time{}, false
}

func (w *pm2Watch) checkPM2(now time.Time, cond map[string]string) {
	daemons, procs, ok := w.procs.Look()
	if ok {
		w.follow(daemons, procs, now)
		w.takeAnswer(now)
		w.question(now)
		w.tidy(now)
	}
	for _, a := range w.apps {
		if a.r.msg != "" {
			cond[a.key] = a.r.msg
		}
	}
}

// follow finds out which processes took the place of others.
func (w *pm2Watch) follow(daemons []pm2.Daemon, procs []metrics.PM2Proc, now time.Time) {
	byPID := make(map[int]metrics.PM2Proc, len(procs))
	for _, p := range procs {
		byPID[p.PID] = p
	}
	// With its daemon an app is gone for good: a new daemon starts it anew.
	w.apps = slices.DeleteFunc(w.apps, func(a *pm2App) bool { return !slices.Contains(daemons, a.daemon) })
	for _, a := range w.apps {
		if p, ok := byPID[a.proc.PID]; ok && a.gone.IsZero() && p.Start == a.proc.Start {
			a.sees(p, now)
			delete(byPID, p.PID)
		} else if a.gone.IsZero() {
			a.gone = now
		}
	}
	for _, d := range daemons {
		var left []metrics.PM2Proc
		for _, p := range procs {
			if _, ok := byPID[p.PID]; !ok || p.Daemon != d.PID {
				continue
			}
			if a := w.replaced(d, p); a != nil {
				a.back(p, now)
			} else if !p.Boot { // else its command line is known at the next look
				left = append(left, p)
			}
		}
		if len(left) > 0 {
			w.hurry(d)
		}
		// A title that changes while the app runs does not match a fresh process. When one
		// process goes and one comes, they are still the same app. After a restart of the
		// gate every other app is new here too, so that says nothing.
		var just []*pm2App
		for _, a := range w.apps {
			if a.daemon == d && a.gone.Equal(now) {
				just = append(just, a)
			}
		}
		if len(just) == 1 && len(left) == 1 && !w.restored {
			just[0].name = ""
			just[0].back(left[0], now)
			continue
		}
		for _, p := range left {
			if len(w.apps) < maxPM2Slots {
				a := &pm2App{daemon: d, born: now}
				a.sees(p, now)
				w.apps = append(w.apps, a)
			}
		}
	}
	w.reloaded(now)
	w.restored = false
}

// hurry brings the next question forward for apps with an open alert that are gone: what d
// just started can be one of them, fixed and with another command line.
func (w *pm2Watch) hurry(d pm2.Daemon) {
	next := w.asked.Add(askGap)
	for _, a := range w.apps {
		if a.daemon == d && a.r.msg != "" && !a.gone.IsZero() && a.wait.After(next) {
			a.wait = next
		}
	}
}

func (a *pm2App) sees(p metrics.PM2Proc, now time.Time) {
	a.proc, a.seen, a.gone = p, now, time.Time{}
	a.looks++
	if !p.Boot && !slices.Contains(a.cmds, p.Cmd) && len(a.cmds) < 4 {
		a.cmds = append(a.cmds, p.Cmd)
	}
}

// back puts a new process in the place of the one that is gone.
func (a *pm2App) back(p metrics.PM2Proc, now time.Time) {
	script := a.proc.Script
	a.prev = a.proc.PID
	a.sees(p, now)
	if p.Boot { // PM2's wrapper, not the app's own script
		a.proc.Script = script
	}
	a.r.add(now, 1)
	if a.gaveUp { // if it fails again, that is news
		a.wait, a.pause = time.Time{}, 0
	} else if a.pause > 0 { // PM2 was asked already: again only if it stays away for long
		a.wait = now.Add(max(a.pause, crashQuiet))
	}
	a.settled, a.gaveUp, a.fails = false, false, 0
}

// replaced finds the app p is a restart of. Several can have the same command, such as the
// workers of a cluster or all that run "npm start": then it is the one that went last, and
// of those that went together the one that restarted longest ago.
func (w *pm2Watch) replaced(d pm2.Daemon, p metrics.PM2Proc) *pm2App {
	var best *pm2App
	tied := false
	for _, a := range w.apps {
		if a.daemon != d || a.gone.IsZero() {
			continue
		}
		if p.Boot && (a.settled || a.gaveUp) || !p.Boot && !slices.Contains(a.cmds, p.Cmd) {
			continue // a wrapper is more likely another app than one PM2 no longer restarts
		}
		switch {
		case best == nil || a.gone.After(best.gone):
			best, tied = a, false
		case a.gone.Equal(best.gone):
			tied = true
			if a.r.last.Before(best.r.last) {
				best = a
			}
		}
	}
	if p.Boot && tied {
		return nil // it could be any of them
	}
	return best
}

// reloaded joins an app that is gone with the process that was started before it went, as
// "pm2 reload" does.
func (w *pm2Watch) reloaded(now time.Time) {
	joined := map[*pm2App]bool{}
	for _, a := range w.apps {
		if !a.gone.Equal(now) {
			continue
		}
		for _, b := range w.apps {
			if b.daemon == a.daemon && b.gone.IsZero() && b.prev == 0 && a.born.Before(b.born) &&
				now.Sub(b.born) < reloadGap && slices.Contains(a.cmds, b.proc.Cmd) {
				a.back(b.proc, now)
				joined[b] = true
				b.prev = -1 // taken
				break
			}
		}
	}
	w.apps = slices.DeleteFunc(w.apps, func(b *pm2App) bool { return joined[b] })
}

// question asks PM2 what /proc does not tell, one question at a time.
func (w *pm2Watch) question(now time.Time) {
	for _, a := range w.apps {
		if a.r.count(now) < crashLimit || a.r.msg != "" {
			continue
		}
		if a.name != "" || a.nameless {
			a.open(fmt.Sprintf("PM2 app %s restarted at least %d times in %d minutes", a.label(), a.r.count(now), int(crashWindow.Minutes())))
		} else {
			w.send(a.daemon, now)
		}
	}
	for _, a := range w.apps {
		if a.away(now) && (a.r.msg != "" || now.Sub(w.asked) >= askGap) && w.send(a.daemon, now) {
			w.asked = now
		}
	}
}

// away reports whether PM2 has to say why an app stays away: it can be stopped, or have
// crashed so often that PM2 gave up. One look may simply fall between two starts, and a
// process seen only once may not have been an app.
func (a *pm2App) away(now time.Time) bool {
	return !a.gone.IsZero() && a.gone.Before(now) && a.looks > 1 && !a.settled && !now.Before(a.wait)
}

// send starts asking d, and reports false while another question is open or was asked a
// moment ago: one answer serves all apps that wait for it. The answer is used at a later
// sample: the helper must not hold up sampling.
func (w *pm2Watch) send(d pm2.Daemon, now time.Time) bool {
	if w.asking != nil || now.Sub(w.sent) < askPause {
		return false
	}
	w.sent = now
	q := &pm2Answer{daemon: d, at: now, done: make(chan struct{})}
	for _, a := range w.apps {
		if a.daemon == d && a.away(now) {
			q.about = append(q.about, a)
		}
	}
	w.asking = q
	ask := w.ask
	go func() {
		defer close(q.done)
		ctx, cancel := context.WithTimeout(context.Background(), askTimeout)
		defer cancel()
		q.apps, q.err = ask(ctx, d)
	}()
	return true
}

func (w *pm2Watch) takeAnswer(now time.Time) {
	q := w.asking
	if q == nil {
		return
	}
	select {
	case <-q.done:
		w.asking = nil
	default:
		return
	}
	for _, a := range q.about {
		if a.gone.IsZero() || a.gone.After(q.at) { // it came back before the answer: that counts too
			a.again(askGap, now)
		}
	}
	taken := make([]bool, len(q.apps)) // which of PM2's apps are known to be which of ours
	for _, a := range w.apps {
		for i, x := range q.apps {
			if a.daemon == q.daemon && x.PID > 0 && (x.PID == a.proc.PID || x.PID == a.prev) {
				a.name, taken[i] = x.Name, true
			}
		}
	}
	// lately finds the apps that are none of the others and that PM2 started after a last
	// ran: an app that crashes has a new PID by the time PM2 answers.
	lately := func(a *pm2App, ok func(pm2.App) bool) (found []int) {
		for i, x := range q.apps {
			if !taken[i] && x.Started >= a.seen.Add(-reloadGap).UnixMilli() && (a.name == "" || a.name == x.Name) && ok(x) {
				found = append(found, i)
			}
		}
		return found
	}
	for _, a := range w.apps {
		if a.daemon != q.daemon {
			continue
		}
		if a.away(now) && !a.gone.After(q.at) { // else the answer is older than the question
			if a.explain(q, taken, lately, now); a.gaveUp || a.settled {
				continue
			}
		}
		if a.r.count(now) >= crashLimit && a.r.msg == "" && a.name == "" {
			if f := lately(a, func(x pm2.App) bool { return x.Status != "stopped" }); len(f) == 1 {
				a.name, taken[f[0]] = q.apps[f[0]].Name, true
			}
			a.nameless = a.name == ""
		}
	}
}

// again puts off the next question about an app, longer each time.
func (a *pm2App) again(first time.Duration, now time.Time) {
	a.pause = min(max(2*a.pause, first), maxPause)
	a.wait = now.Add(a.pause)
}

// explain uses PM2's answer on an app that stays away.
func (a *pm2App) explain(q *pm2Answer, taken []bool, lately func(*pm2App, func(pm2.App) bool) []int, now time.Time) {
	errored := func(x pm2.App) bool { return x.Status == "errored" }
	if q.err != nil { // not known: what is open stays open, and nothing is opened
		a.again(askGap, now)
		a.fails++
		a.settled = a.fails >= maxFails && a.r.msg == ""
		return
	}
	a.fails = 0
	if a.gaveUp {
		for i, x := range q.apps {
			if !taken[i] && x.Name == a.name && errored(x) {
				taken[i] = true
				a.again(crashQuiet, now)
				return
			}
		}
	} else if f := lately(a, errored); len(f) > 0 {
		a.name, taken[f[0]] = q.apps[f[0]].Name, true
		a.gaveUp = true
		a.again(crashQuiet, now)
		if a.r.msg == "" {
			a.open(fmt.Sprintf("PM2 app %s keeps crashing, and PM2 stopped restarting it", a.label()))
		}
		return
	} else if len(lately(a, func(x pm2.App) bool { return x.Status != "stopped" })) > 0 {
		a.again(askGap, now) // between two starts
		return
	}
	// Stopped or deleted on purpose.
	a.settled, a.gaveUp, a.r.msg = true, false, ""
	a.r.at = nil
	a.wait, a.pause = now.Add(askAgain), 0
}

func (a *pm2App) open(msg string) {
	a.r.msg = msg
	a.key = fmt.Sprintf("pm2.%d.%s", a.daemon.UID, a.label())
	if a.name == "" && len(a.cmds) > 0 {
		// Without PM2's name the label is only a script's base name, and two apps can share
		// it (two folders with an index.js): one alert must not hide the other.
		a.key += fmt.Sprintf(".%08x", uint32(a.cmds[0]))
	}
	if a.pause == 0 { // it was stopped lately, and is not now
		a.wait = time.Time{}
	}
}

// label is what to call the app: PM2's name for it or, without that, its script. Any user
// of the host can choose both.
func (a *pm2App) label() string {
	s := strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, cmp.Or(a.name, a.proc.Script, "without a name"))
	s = noMentions.Replace(s)
	if r := []rune(s); len(r) > 60 {
		s = string(r[:60]) + "…"
	}
	return s
}

// noMentions keeps a name such as "@everyone" or "<!channel>" from notifying a whole chat
// when the alert goes to Discord or Slack. The space after the "@" is an invisible one.
var noMentions = strings.NewReplacer("@", "@\u200b", "<", "‹", ">", "›")

// tidy closes alerts about apps that are steady again and drops apps that are gone. While
// nobody knows why an app is away, its alert stays: PM2 may have given up on it.
func (w *pm2Watch) tidy(now time.Time) {
	w.apps = slices.DeleteFunc(w.apps, func(a *pm2App) bool {
		if a.r.msg != "" && a.r.quiet(now) && !a.gaveUp && (a.gone.IsZero() || a.settled) {
			a.r.msg, a.nameless, a.pause = "", false, 0
		}
		if a.gone.IsZero() && a.r.msg == "" && a.pause > 0 && now.Sub(a.r.last) >= askAgain {
			a.wait, a.pause = time.Time{}, 0 // it ran well since: the next time is news
		}
		if a.gone.IsZero() || a.r.msg != "" {
			return false
		}
		away := now.Sub(a.gone)
		return a.settled && away > askAgain || a.looks < 2 && away > crashQuiet
	})
}
