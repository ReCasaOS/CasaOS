package playback

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

const (
	// what one conversion may allocate; a 2160p 10-bit video takes about half
	memoryCeiling = 2 << 30
	// after everything else on the box
	niceness = 10
)

// confine has cmd run as nobody, without another group, a network, or a way to signal the
// other processes: ffmpeg parses files anybody may have made, and all it needs is the
// descriptor it is given. /proc stays the box's: what any account reads there, it can too.
// With gpu it also has the group of the render node. A core that is not root (a developer's)
// has nothing to give up, and may not make the namespaces.
func confine(cmd *exec.Cmd, gpu bool) error {
	// a group of its own, for the priority of all its threads
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if os.Geteuid() != 0 {
		return nil
	}
	uid, gid, err := nobody()
	if err != nil {
		return err
	}
	credential := &syscall.Credential{Uid: uid, Gid: gid}
	if gpu {
		group, err := groupOf(renderNode)
		if err != nil {
			return err
		}
		credential.Groups = []uint32{group}
	}
	cmd.SysProcAttr.Credential = credential
	cmd.SysProcAttr.Cloneflags = syscall.CLONE_NEWNET | syscall.CLONE_NEWPID | syscall.CLONE_NEWIPC
	return nil
}

func nobody() (uid, gid uint32, err error) {
	account, err := user.Lookup("nobody")
	if err != nil {
		return 0, 0, fmt.Errorf("no account to run ffmpeg as: %w", err)
	}
	u, errU := strconv.ParseUint(account.Uid, 10, 32)
	g, errG := strconv.ParseUint(account.Gid, 10, 32)
	if errU != nil || errG != nil || u == 0 || g == 0 {
		return 0, 0, errors.New("no account to run ffmpeg as: nobody is not an ordinary one")
	}
	return uint32(u), uint32(g), nil
}

// groupOf is the group of a device: render on most systems, video on others, never root's.
func groupOf(device string) (uint32, error) {
	var stat syscall.Stat_t
	if err := syscall.Stat(device, &stat); err != nil {
		return 0, err
	}
	if stat.Gid == 0 {
		return 0, fmt.Errorf("%s belongs to root's group", device)
	}
	return stat.Gid, nil
}

// limit sets the memory ceiling and the priority of a process that has just started. What it
// did before counts too: past the ceiling, its next allocation fails.
func limit(pid int) error {
	ceiling := &unix.Rlimit{Cur: memoryCeiling, Max: memoryCeiling}
	err := errors.Join(
		unix.Prlimit(pid, unix.RLIMIT_DATA, ceiling, nil),
		unix.Prlimit(pid, unix.RLIMIT_CORE, &unix.Rlimit{}, nil),
		unix.Setpriority(unix.PRIO_PGRP, pid, niceness))
	if errors.Is(err, unix.ESRCH) {
		return nil // it has already ended
	}
	return err
}
