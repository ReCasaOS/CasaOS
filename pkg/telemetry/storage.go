package telemetry

import (
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

// dataDir is where ReCasaOS keeps the apps' data.
const dataDir = "/DATA"

// mount is a line of /proc/mounts: where, and what kind of filesystem.
type mount struct{ point, fstype string }

// fsWord is the shape of a filesystem type that may be sent.
var fsWord = regexp.MustCompile(`^[a-z0-9_.]{1,16}$`)

// storage is the storage layers the box uses: the filesystem holding /DATA, and whether ZFS,
// a Btrfs mirror, mergerfs or LVM are there.
func (t *Telemetry) storage() map[string]any {
	mounts := t.mounts()
	mergerfs := false
	for _, m := range mounts {
		if m.fstype == "fuse.mergerfs" {
			mergerfs = true
		}
	}
	return map[string]any{
		"data_fs":      t.dataFS(mounts),
		"zfs":          t.zfsPool(),
		"btrfs_mirror": t.btrfsMirror(),
		"mergerfs":     mergerfs,
		"lvm":          t.lvm(),
	}
}

// mounts is /proc/mounts, nil when it cannot be read.
func (t *Telemetry) mounts() []mount {
	data, err := os.ReadFile(t.path("/proc/mounts"))
	if err != nil {
		return nil
	}
	var mounts []mount
	for _, line := range strings.Split(string(data), "\n") {
		if fields := strings.Fields(line); len(fields) >= 3 {
			// the kernel writes a space in a mount point as \040
			mounts = append(mounts, mount{strings.ReplaceAll(fields[1], `\040`, " "), fields[2]})
		}
	}
	return mounts
}

// dataFS is the type of the longest mount that holds /DATA, or what /DATA links to.
func (t *Telemetry) dataFS(mounts []mount) string {
	data := t.resolve(dataDir)
	best := mount{}
	for _, m := range mounts {
		holds := m.point == "/" || m.point == data || strings.HasPrefix(data, m.point+"/")
		if holds && len(m.point) >= len(best.point) {
			best = m
		}
	}
	switch {
	case best.fstype == "fuse.mergerfs":
		return "mergerfs"
	case best.fstype == "fuse" || strings.HasPrefix(best.fstype, "fuse."):
		return "fuse"
	case fsWord.MatchString(best.fstype):
		return best.fstype
	}
	return unknown
}

// resolve follows name, an absolute path on a box, while it is a link (eight times at most), the
// way the box would: an absolute target is a path on the box, not under Root's own parents.
func (t *Telemetry) resolve(name string) string {
	for range 8 {
		target, err := os.Readlink(t.path(name))
		if err != nil {
			return name
		}
		if !path.IsAbs(target) {
			target = path.Join(path.Dir(name), target)
		}
		name = path.Clean(target)
	}
	return name
}

// zfsPool reports whether a pool is imported: the kernel keeps a directory with a state file for each.
func (t *Telemetry) zfsPool() bool {
	matches, _ := filepath.Glob(t.path("/proc/spl/kstat/zfs/*/state"))
	return len(matches) > 0
}

// btrfsMirror reports whether a mounted Btrfs filesystem keeps its data on two disks or more.
func (t *Telemetry) btrfsMirror() bool {
	for _, profile := range []string{"raid1", "raid1c3", "raid1c4", "raid10"} {
		if matches, _ := filepath.Glob(t.path("/sys/fs/btrfs/*/allocation/data/" + profile)); len(matches) > 0 {
			return true
		}
	}
	return false
}

// lvm reports whether a device-mapper device is an LVM volume.
func (t *Telemetry) lvm() bool {
	uuids, _ := filepath.Glob(t.path("/sys/block/dm-*/dm/uuid"))
	for _, name := range uuids {
		if data, err := os.ReadFile(name); err == nil && strings.HasPrefix(string(data), "LVM-") {
			return true
		}
	}
	return false
}
