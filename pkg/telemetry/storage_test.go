package telemetry

import (
	"os"
	"path/filepath"
	"testing"
)

// mkdir creates name, an absolute directory on a box, under root.
func mkdir(t *testing.T, root, name string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, name), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestDataFsIsTheLongestMountHoldingData(t *testing.T) {
	cases := []struct {
		name, mounts, want string
	}{
		{"on the root", "/dev/sda1 / ext4 rw 0 0\n", "ext4"},
		{"its own mount", "/dev/sda1 / ext4 rw 0 0\n/dev/sdb1 /DATA btrfs rw 0 0\n", "btrfs"},
		{"a mount beside it", "/dev/sda1 / ext4 rw 0 0\n/dev/sdc1 /DATA2 xfs rw 0 0\n", "ext4"},
		{"a mount inside it", "/dev/sda1 / ext4 rw 0 0\n/dev/sdd1 /DATA/AppData xfs rw 0 0\n", "ext4"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			write(t, root, "/proc/mounts", tc.mounts)
			mkdir(t, root, "/DATA")
			if got := New(root).storage()["data_fs"]; got != tc.want {
				t.Fatalf("data_fs = %v, want %s", got, tc.want)
			}
		})
	}
}

func TestDataFsFollowsALink(t *testing.T) {
	root := t.TempDir()
	write(t, root, "/proc/mounts", "/dev/sda1 / ext4 rw 0 0\npool /mnt/pool zfs rw 0 0\n")
	mkdir(t, root, "/mnt/pool")
	if err := os.Symlink("/mnt/pool", filepath.Join(root, "DATA")); err != nil {
		t.Fatal(err)
	}
	if got := New(root).storage()["data_fs"]; got != "zfs" {
		t.Fatalf("data_fs = %v, want zfs", got)
	}
}

func TestDataFsMergerfsAndFuse(t *testing.T) {
	cases := []struct {
		name, mounts string
		fs           string
		mergerfs     bool
	}{
		{"mergerfs", "/dev/sda1 / ext4 rw 0 0\na:b /DATA fuse.mergerfs rw 0 0\n", "mergerfs", true},
		{"another fuse", "/dev/sda1 / ext4 rw 0 0\nx /DATA fuse.sshfs rw 0 0\n", "fuse", false},
		{"mergerfs elsewhere", "/dev/sda1 / ext4 rw 0 0\na:b /mnt/pool fuse.mergerfs rw 0 0\n", "ext4", true},
		{"a type out of rule", "/dev/sda1 / Weird-Type rw 0 0\n", "unknown", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			write(t, root, "/proc/mounts", tc.mounts)
			got := New(root).storage()
			if got["data_fs"] != tc.fs || got["mergerfs"] != tc.mergerfs {
				t.Fatalf("data_fs, mergerfs = %v, %v; want %s, %v", got["data_fs"], got["mergerfs"], tc.fs, tc.mergerfs)
			}
		})
	}
	if got := New(t.TempDir()).storage()["data_fs"]; got != "unknown" {
		t.Fatalf("data_fs without /proc/mounts = %v, want unknown", got)
	}
}

func TestZfsNeedsAPoolDirectory(t *testing.T) {
	root := t.TempDir()
	write(t, root, "/proc/spl/kstat/zfs/arcstats", "")
	if New(root).storage()["zfs"] != false {
		t.Fatal("zfs with no pool directory, want false")
	}
	write(t, root, "/proc/spl/kstat/zfs/tank/state", "ONLINE\n")
	if New(root).storage()["zfs"] != true {
		t.Fatal("zfs with tank/state, want true")
	}
}

func TestBtrfsMirror(t *testing.T) {
	for profile, want := range map[string]bool{"raid1": true, "raid1c3": true, "raid1c4": true, "raid10": true, "single": false, "raid0": false} {
		t.Run(profile, func(t *testing.T) {
			root := t.TempDir()
			mkdir(t, root, "/sys/fs/btrfs/4f1c2d3e-0000-4000-8000-000000000001/allocation/data/"+profile)
			if got := New(root).storage()["btrfs_mirror"]; got != want {
				t.Fatalf("btrfs_mirror = %v, want %v", got, want)
			}
		})
	}
}

func TestLvm(t *testing.T) {
	for uuid, want := range map[string]bool{"LVM-abc\n": true, "CRYPT-LUKS2-x\n": false} {
		root := t.TempDir()
		write(t, root, "/sys/block/dm-0/dm/uuid", uuid)
		if got := New(root).storage()["lvm"]; got != want {
			t.Errorf("lvm with uuid %q = %v, want %v", uuid, got, want)
		}
	}
}
