package hoststats

import "github.com/shirou/gopsutil/v3/mem"

// UsedMemory returns used bytes the way `free` does: Total - Available, so
// shared memory (tmpfs, memfd, VM RAM) counts as used. gopsutil's own Used
// subtracts all of Cached, and Cached includes Shmem, which cannot be reclaimed.
// Without a usable Available (old kernels, or Available > Total) it keeps vm.Used.
func UsedMemory(vm *mem.VirtualMemoryStat) uint64 {
	if vm.Available == 0 || vm.Available > vm.Total {
		return vm.Used
	}
	return vm.Total - vm.Available
}

// UsedPercent is UsedMemory as a percentage of Total.
func UsedPercent(vm *mem.VirtualMemoryStat) float64 {
	if vm.Total == 0 {
		return 0
	}
	return float64(UsedMemory(vm)) / float64(vm.Total) * 100
}

// ReclaimableCache is Cached+Buffers without Shmem, clamped so that used + cache
// never exceeds Total (the dashboard stacks the two).
func ReclaimableCache(vm *mem.VirtualMemoryStat) uint64 {
	c := vm.Cached + vm.Buffers
	if c > vm.Shared {
		c -= vm.Shared
	} else {
		c = 0
	}
	if u := UsedMemory(vm); u+c > vm.Total {
		if u >= vm.Total {
			return 0
		}
		c = vm.Total - u
	}
	return c
}
