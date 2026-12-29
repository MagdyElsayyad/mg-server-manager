package node

import (
	"testing"

	"servergate/internal/docker"
)

func TestCheckLimit(t *testing.T) {
	for _, c := range []struct {
		limit, used int64
		ok          bool
	}{{512, 300, true}, {310, 300, false}, {8, 1, false}, {9000, 300, false}} {
		if msg := checkLimit(c.limit*mib, c.used*mib, 8000*mib); (msg == "") != c.ok {
			t.Errorf("limit %d with %d in use: %q", c.limit, c.used, msg)
		}
	}
}

func TestSwapLimitKeepsTheRule(t *testing.T) {
	for _, c := range []struct{ mem, swap, want int64 }{
		{0, 0, 200}, {50, 100, 200}, {50, 50, 100}, {50, -1, -1},
	} {
		var j docker.ContainerJSON
		j.HostConfig.Memory, j.HostConfig.MemorySwap = c.mem, c.swap
		if got := swapLimit(&j, 100); got != c.want {
			t.Errorf("%+v: got %d", c, got)
		}
	}
}
