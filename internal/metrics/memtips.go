package metrics

import "slices"

// MemTip is one thing worth knowing or doing about the host's memory. The page words it;
// a tip only says which rule fired, for which groups, and the figure behind it.
type MemTip struct {
	Rule   string   `json:"rule"`
	Level  string   `json:"level"`            // critical, warning or info
	Groups []string `json:"groups,omitempty"` // MemGroup IDs
	Value  float64  `json:"value,omitempty"`

	Growth *MemGrowth `json:"growth,omitempty"` // for the growing rule
}

const (
	tipSwapped   = 200 << 20 // swap a restart is worth suggesting for
	maxSwapTips  = 3
	maxGrowTips  = 5
	tipNearLimit = 85 // percent of a container's own limit
)

func memTips(r *MemReport, stats map[string]CtrSample) []MemTip {
	tips := []MemTip{}
	add := func(rule, level string, v float64, groups ...string) {
		tips = append(tips, MemTip{Rule: rule, Level: level, Value: v, Groups: groups})
	}
	pct := func(v, of uint64) float64 {
		if of == 0 {
			return 0
		}
		return float64(v) / float64(of) * 100
	}

	// Full swap alone is no emergency: Linux parks what programs do not touch. Programs
	// waiting for memory are what a user feels.
	switch {
	case r.Pressure >= 20:
		add("pressure", "critical", r.Pressure)
	case r.Pressure >= 5:
		add("pressure", "warning", r.Pressure)
	}
	if used := pct(r.Used, r.Total); used >= 90 {
		add("low", "warning", used)
	}
	if p := pct(r.SwapUsed, r.SwapTotal); p >= 80 {
		level := "info"
		if r.Pressure >= 1 {
			level = "warning"
		}
		add("swap-full", level, p)
	}
	if r.SwapTotal == 0 && pct(r.Used, r.Total) >= 80 {
		add("no-swap", "info", 0)
	}

	var unlimited []string
	swapped, growing := 0, 0
	for _, g := range r.Groups { // largest first
		if g.Limit > 0 {
			if p := pct(g.Mem, g.Limit); p >= tipNearLimit {
				add("near-limit", "warning", p, g.ID)
			}
		} else if _, sampled := stats[g.Name]; g.Kind == "container" && sampled && !g.Self {
			unlimited = append(unlimited, g.ID)
		}
		if grown, ok := r.growing[g.Name]; ok && g.Kind == "container" && growing < maxGrowTips {
			add("growing", "warning", 0, g.ID)
			tips[len(tips)-1].Growth = &grown
			growing++
		}
		restartable := (g.Kind == "container" || g.Kind == "pm2") && !g.Self && g.Owner == ""
		if restartable && g.Swap >= tipSwapped && g.Swap > g.Mem && swapped < maxSwapTips {
			add("swapped", "info", float64(g.Swap), g.ID)
			swapped++
		}
	}
	if len(unlimited) > 0 {
		add("no-limit", "info", float64(len(unlimited)), unlimited...)
	}
	if r.OOMKills > 0 {
		add("oom", "info", float64(r.OOMKills))
	}
	rank := map[string]int{"critical": 0, "warning": 1, "info": 2}
	slices.SortStableFunc(tips, func(a, b MemTip) int { return rank[a.Level] - rank[b.Level] })
	return tips
}
