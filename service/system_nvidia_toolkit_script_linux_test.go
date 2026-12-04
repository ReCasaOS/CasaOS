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

func TestNvidiaToolkitScriptStoppedDuringTheInstallSaysInstall(t *testing.T) {
	b := newNTBox(t)
	b.set("install.block", "")
	r := b.runStopped("install.started")
	b.checkFailed(r, nvidiatoolkit.FailInstall)
	// the repository was done: it stays
	if b.read(b.source()) != ntSourceLine {
		t.Errorf("source = %q", b.read(b.source()))
	}
}
