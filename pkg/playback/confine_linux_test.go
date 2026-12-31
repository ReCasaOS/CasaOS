package playback

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// A process confined as a conversion is, seen from outside. As root only: the core's own case.
func TestAConversionIsConfined(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("not root")
	}
	uid, gid, err := nobody()
	if err != nil {
		t.Fatal(err)
	}
	groups := map[bool]string{false: ""}
	if render, err := groupOf(renderNode); err == nil {
		groups[true] = fmt.Sprint(render)
	}
	for gpu, group := range groups {
		cmd := exec.Command("sleep", "20")
		if err := confine(cmd, gpu); err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		pid := cmd.Process.Pid
		defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
		if err := limit(pid); err != nil {
			t.Fatal(err)
		}

		status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
		if err != nil {
			t.Fatal(err)
		}
		said := map[string]string{}
		for _, line := range strings.Split(string(status), "\n") {
			key, value, _ := strings.Cut(line, ":")
			said[key] = strings.Join(strings.Fields(value), " ")
		}
		four := func(id uint32) string { return fmt.Sprintf("%d %d %d %d", id, id, id, id) }
		for key, want := range map[string]string{
			"Uid": four(uid), "Gid": four(gid), "Groups": group, "NSpid": fmt.Sprintf("%d 1", pid),
			"CapPrm": "0000000000000000", "CapEff": "0000000000000000",
		} {
			if said[key] != want {
				t.Errorf("gpu %v: %s is %q, want %q", gpu, key, said[key], want)
			}
		}
		for _, ns := range []string{"net", "pid", "ipc"} {
			its, err := os.Readlink(fmt.Sprintf("/proc/%d/ns/%s", pid, ns))
			ours, _ := os.Readlink("/proc/self/ns/" + ns)
			if err != nil || its == ours {
				t.Errorf("gpu %v: the %s namespace is the core's (%s, %v)", gpu, ns, its, err)
			}
		}
		var data unix.Rlimit
		if err := unix.Prlimit(pid, unix.RLIMIT_DATA, nil, &data); err != nil || data.Cur != memoryCeiling || data.Max != memoryCeiling {
			t.Errorf("gpu %v: memory ceiling %+v, %v", gpu, data, err)
		}
		// the system call gives 20 - nice
		if priority, err := syscall.Getpriority(syscall.PRIO_PROCESS, pid); err != nil || 20-priority != niceness {
			t.Errorf("gpu %v: priority %d, %v", gpu, priority, err)
		}
	}
}

func TestAConversionDoesNotSeeTheCoresEnvironment(t *testing.T) {
	t.Setenv("SECRET", "the core's")
	out, err := run(context.Background(), nil, false, "env")
	if err != nil || strings.Contains(string(out), "SECRET") || !strings.Contains(string(out), "PATH=") {
		t.Errorf("%s, %v", out, err)
	}
}
