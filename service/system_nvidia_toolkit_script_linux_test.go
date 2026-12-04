//go:build linux

package service

import (
	"bytes"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ReCasaOS/CasaOS/pkg/nvidiatoolkit"
)

// runStopped runs the script and stops it as `systemctl stop` does, once the fake that waits writes its
// file: SIGTERM to every process of the unit (here, of the process group), the hanging apt-get included.
func (b *ntBox) runStopped(started string) ntRun {
	b.t.Helper()
	return b.runWith(func(cmd *exec.Cmd) ([]byte, error) {
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		deadline := time.Now().Add(20 * time.Second)
		for {
			if _, err := os.Stat(b.path(started)); err == nil {
				break
			}
			if time.Now().After(deadline) {
				syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
				cmd.Wait()
				b.t.Fatalf("%s never came: %s", started, out.String())
			}
			time.Sleep(20 * time.Millisecond)
		}
		syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		err := cmd.Wait()
		return out.Bytes(), err
	})
}

func TestNvidiaToolkitScriptStoppedDuringTheRepositoryTakesItBack(t *testing.T) {
	b := newNTBox(t)
	b.set("update.block", "")
	r := b.runStopped("update.started")
	b.checkFailed(r, nvidiatoolkit.FailRepository)
	if b.read(b.source()) != "<none>" || b.read(b.keyring()) != "<none>" {
		t.Errorf("source = %q, keyring = %q: what the stopped run wrote was left", b.read(b.source()), b.read(b.keyring()))
	}
	if !strings.HasSuffix(strings.TrimRight(r.log, "\n"), " repository") {
		t.Errorf("the log does not end with FAILED repository:\n%s", r.log)
	}
}

func TestNvidiaToolkitScriptStoppedDuringTheRepositoryPutsBackWhatWasThere(t *testing.T) {
	b := newNTBox(t)
	b.set("root/etc/apt/sources.list.d/nvidia-container-toolkit.list", "OLD LIST\n")
	b.set("root/usr/share/keyrings/nvidia-container-toolkit-keyring.gpg", "OLD KEY")
	b.set("update.block", "")
	r := b.runStopped("update.started")
	b.checkFailed(r, nvidiatoolkit.FailRepository)
	if b.read(b.source()) != "OLD LIST\n" || b.read(b.keyring()) != "OLD KEY" {
		t.Errorf("source = %q, keyring = %q: not what was there", b.read(b.source()), b.read(b.keyring()))
	}
}

// A stop that lands in fail's own undo (here, while it moves the old source back) does not cut it short:
// the source is put back and the run still ends with its FAILED marker.
func TestNvidiaToolkitScriptStoppedDuringItsUndoFinishesIt(t *testing.T) {
	b := newNTBox(t)
	b.set("root/etc/apt/sources.list.d/nvidia-container-toolkit.list", "OLD LIST\n")
	b.set("root/usr/share/keyrings/nvidia-container-toolkit-keyring.gpg", "OLD KEY")
	b.set("update.rc", "100")
	// mv takes a second over the source it puts back, and says when it started (/bin/sleep: not the fake)
	writeFile(t, b.path("bin/mv"), "#!/bin/sh\ncase $2 in */source.prev) : > \"$FAKE_DIR/undo.started\"; /bin/sleep 1 ;; esac\nexec /bin/mv \"$@\"\n", 0o755)
	r := b.runStopped("undo.started")
	b.checkFailed(r, nvidiatoolkit.FailRepository)
	if b.read(b.source()) != "OLD LIST\n" || b.read(b.keyring()) != "OLD KEY" {
		t.Errorf("source = %q, keyring = %q: the undo was cut short", b.read(b.source()), b.read(b.keyring()))
	}
}

// A stop during the install with nothing of the toolkit on the box takes the repository back.
func TestNvidiaToolkitScriptStoppedDuringTheInstallSaysInstall(t *testing.T) {
	b := newNTBox(t)
	b.set("install.block", "")
	r := b.runStopped("install.started")
	b.checkFailed(r, nvidiatoolkit.FailInstall)
	if b.read(b.source()) != "<none>" || b.read(b.keyring()) != "<none>" {
		t.Errorf("source = %q, keyring = %q: the repository of a toolkit that is not there was left", b.read(b.source()), b.read(b.keyring()))
	}
}
