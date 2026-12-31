package alerts

import (
	"fmt"
	"time"

	"servergate/internal/metrics"
)

// growthProblems adds the containers whose memory keeps growing to what is wrong now. An
// alert keeps the text it started with, so it names a time and not how long that is away.
func growthProblems(growing map[string]metrics.MemGrowth, now time.Time, cond map[string]string) {
	for name, g := range growing {
		msg := fmt.Sprintf("Memory of container %s keeps growing: from %s to %s in %.0f hours, about %s an hour",
			name, size(float64(g.From)), size(float64(g.To)), g.Hours, size(g.PerHour))
		if g.LimitIn != nil {
			at := now.Add(time.Duration(*g.LimitIn * float64(time.Hour))).Truncate(time.Hour).Add(time.Hour)
			msg += fmt.Sprintf(". At this rate it reaches its limit of %s around %s", size(float64(g.Limit)), at.UTC().Format("2006-01-02 15:04 UTC"))
		}
		cond["memgrow."+name] = msg
	}
}

func size(b float64) string {
	const mb, gb = 1 << 20, 1 << 30
	if b >= gb {
		return fmt.Sprintf("%.1f GB", b/gb)
	}
	return fmt.Sprintf("%.0f MB", b/mb)
}
