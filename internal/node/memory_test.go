package node

import (
	"testing"

	"servergate/internal/docker"
)

func TestCheckLimit(t *testing.T) {
	for _, c := range []struct {
		limit, swap, used, swapped int64
		ok                         bool
	}{
		{512, 1024, 300, 0, true}, {310, 620, 300, 0, false}, {8, 16, 1, 0, false}, {9000, 18000, 300, 0, false},
		{400, 800, 100, 2000, false}, // room for what is in memory, not for what is in swap
		{1200, 2400, 100, 2000, true},
		{400, -1, 100, 2000, true}, // no limit on swap
	} {
		swap := c.swap
		if swap != -1 {
			swap *= mib
		}
		if msg := checkLimit(c.limit*mib, swap, c.used*mib, c.swapped*mib, 8000*mib); (msg == "") != c.ok {
			t.Errorf("%+v: %q", c, msg)
		}
	}
}

func TestSwapLimitKeepsTheRule(t *testing.T) {
	for _, c := range []struct{ mem, swap, want int64 }{
		{0, 0, 200}, {50, 100, 200}, {50, 50, 100}, {50, 70, 120}, {50, 400, 450}, {50, -1, -1},
	} {
		var j docker.ContainerJSON
		j.HostConfig.Memory, j.HostConfig.MemorySwap = c.mem, c.swap
		if got := swapLimit(&j, 100); got != c.want {
			t.Errorf("%+v: got %d", c, got)
		}
	}
}
