package audit

import "time"

// Anyone who reaches the sign-in form or a webhook can cause entries. Without a limit
// they could push the real actions out of the log, so repeats are folded into one line
// with a count, and strangers get only so many lines an hour.
const (
	foldFirst = time.Minute // how long repeats are counted before a line is written
	foldMost  = time.Hour   // the same for something that goes on and on
	hourLines = 60          // lines an hour for what failed; the rest share one
	restEvery = 10 * time.Minute
	maxFolds  = 500 // kept in memory at once
)

// restKey is the fold of everything over hourLines or maxFolds.
const restKey = ""

type fold struct {
	e       Entry
	limited bool // its lines count against hourLines
	wait    time.Duration
	until   time.Time
}

// AddRepeat is Add for what a stranger can cause. The first one is written at once.
// The same action from the same address is then counted, and written as one more entry
// when a minute has passed, and later less and less often.
func (l *Log) AddRepeat(e Entry) { l.addRepeat(e, !e.OK) }

// AddLimited is AddRepeat with the hourly limit whatever the outcome: for a step that
// went well but did nothing yet, such as a sign-in waiting for its second step.
func (l *Log) AddLimited(e Entry) { l.addRepeat(e, true) }

// AddUnlimited is AddRepeat without the hourly limit whatever the outcome: for what only
// someone who knows the password can cause, such as a wrong two-factor code. Strangers
// who use up the hour must not hide it in the line that only counts. It is still folded
// by address, and the sign-in and code limits bound how often it can happen.
func (l *Log) AddUnlimited(e Entry) { l.addRepeat(e, false) }

func (l *Log) addRepeat(e Entry, limited bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.path == "" {
		return
	}
	now := l.now()
	e.T = now
	l.flush(now, false)
	key := e.IP + "|" + e.User + "|" + e.Action
	if f := l.folds[key]; f != nil {
		e.Again = f.e.Again + 1
		f.e = e
		return
	}
	if len(l.folds) < maxFolds && (!limited || l.allowed(now)) {
		l.write(e)
		l.folds[key] = &fold{e: e, limited: limited, wait: foldFirst, until: now.Add(foldFirst)}
	} else {
		l.rest(now, 1, e.Status)
	}
	l.schedule(now)
}

// Flush writes the repeats counted so far. Call it before the program ends.
func (l *Log) Flush() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.flush(l.now(), true)
}

// allowed takes one of this hour's lines.
func (l *Log) allowed(now time.Time) bool {
	if d := now.Sub(l.hour); d < 0 || d >= time.Hour {
		l.hour, l.used = now, 0
	}
	if l.used >= hourLines {
		return false
	}
	l.used++
	return true
}

func (l *Log) rest(now time.Time, n, status int) {
	f := l.folds[restKey]
	if f == nil {
		f = &fold{e: Entry{User: "unknown", Action: "More sign-in tries and webhooks, from one or more addresses"},
			until: now.Add(restEvery)}
		l.folds[restKey] = f
	}
	f.e.T, f.e.Status = now, status
	f.e.Again += n
}

// flush writes the folds whose time is up, or all of them, and forgets the quiet ones.
func (l *Log) flush(now time.Time, all bool) {
	for k, f := range l.folds {
		if k == restKey || (!all && now.Before(f.until)) {
			continue
		}
		if f.e.Again == 0 {
			delete(l.folds, k)
			continue
		}
		if !f.limited || l.allowed(now) {
			l.write(f.e)
		} else {
			l.rest(now, f.e.Again, f.e.Status)
		}
		f.e.Again = 0
		f.wait = min(f.wait*2, foldMost)
		f.until = now.Add(f.wait)
	}
	if f := l.folds[restKey]; f != nil && (all || !now.Before(f.until)) {
		l.write(f.e)
		delete(l.folds, restKey)
	}
}

// schedule sets the one timer to the next fold that is due. There is none while
// nothing is folded.
func (l *Log) schedule(now time.Time) {
	var next time.Time
	for _, f := range l.folds {
		if next.IsZero() || f.until.Before(next) {
			next = f.until
		}
	}
	if next.IsZero() {
		return
	}
	if l.timer != nil {
		l.timer.Stop()
	}
	l.timer = time.AfterFunc(max(next.Sub(now), time.Second), func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		now := l.now()
		l.flush(now, false)
		l.schedule(now)
	})
}
