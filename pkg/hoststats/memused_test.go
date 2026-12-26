package hoststats

import (
	"math"
	"testing"

	"github.com/shirou/gopsutil/v3/mem"
)

const gib = 1 << 30

func TestUsedMemory(t *testing.T) {
	cases := []struct {
		name  string
		vm    mem.VirtualMemoryStat
		used  uint64
		cache uint64
	}{
		// Issue #404: 7.2 GiB box, 4 GiB of memfd in Cached/Shmem.
		{"shared memory counts as used", mem.VirtualMemoryStat{Total: 7*gib + gib/5, Available: 2 * gib, Used: 974 << 20, Cached: 4*gib + gib/2, Buffers: 0, Shared: 4 * gib}, 7*gib + gib/5 - 2*gib, gib / 2},
		{"no MemAvailable keeps gopsutil Used", mem.VirtualMemoryStat{Total: 8 * gib, Available: 0, Used: 3 * gib, Cached: gib}, 3 * gib, gib},
		{"Available > Total keeps gopsutil Used", mem.VirtualMemoryStat{Total: 8 * gib, Available: 9 * gib, Used: 3 * gib}, 3 * gib, 0},
		{"cache clamped to what is left", mem.VirtualMemoryStat{Total: 8 * gib, Available: 2 * gib, Cached: 5 * gib}, 6 * gib, 2 * gib},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			vm := c.vm
			if got := UsedMemory(&vm); got != c.used {
				t.Errorf("used = %d, want %d", got, c.used)
			}
			if got := ReclaimableCache(&vm); got != c.cache {
				t.Errorf("cache = %d, want %d", got, c.cache)
			}
		})
	}
	vm := mem.VirtualMemoryStat{Total: 8 * gib, Available: 2 * gib}
	if p := UsedPercent(&vm); math.Abs(p-75) > 1e-9 {
		t.Errorf("percent = %v, want 75", p)
	}
	if UsedPercent(&mem.VirtualMemoryStat{}) != 0 {
		t.Error("zero total must give 0")
	}
}
