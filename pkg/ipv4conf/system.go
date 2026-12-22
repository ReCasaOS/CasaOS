package ipv4conf

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Runner runs a program with its arguments apart (never through a shell) and returns its standard
// output; when it fails, the error carries its standard error.
type Runner func(ctx context.Context, name string, args ...string) (string, error)

// outputGrace is how long a command that ended may still have its output held open.
var outputGrace = 5 * time.Second

// ExecRunner is the Runner of the real machine: LC_ALL=C, at most 30 seconds a command unless ctx has its own limit.
func ExecRunner(ctx context.Context, name string, args ...string) (string, error) {
	if _, own := ctx.Deadline(); !own {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	// past the limit, a program is asked to end; one it left behind does not hold its output open
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = outputGrace
	if err := cmd.Run(); err != nil && !errors.Is(err, exec.ErrWaitDelay) { // that one: it succeeded, a daemon kept the output
		return stdout.String(), fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

// system is the machine the package reads and changes: its files under root ("" on the real
// machine), its programs through run, the addresses its cards have now.
type system struct {
	root  string
	run   Runner
	addrs func(name string) []netip.Prefix
	// probe says whether another machine answers for addr on the card's network; checked is false
	// when it could not be asked (the address is outside the card's network now)
	probe func(ctx context.Context, iface string, addr netip.Addr) (taken, checked bool)
}

func (s *system) path(p string) string { return filepath.Join(s.root, filepath.FromSlash(p)) }

func (s *system) exists(p string) bool {
	_, err := os.Lstat(s.path(p))
	return err == nil
}

func (s *system) read(p string) string {
	b, err := os.ReadFile(s.path(p))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func (s *system) active(ctx context.Context, unit string) bool {
	out, _ := s.run(ctx, "systemctl", "is-active", unit)
	return strings.TrimSpace(out) == "active"
}

// kernelAddrs is the IPv4 addresses a card has now, as the kernel has them.
func kernelAddrs(name string) []netip.Prefix {
	iface, err := net.InterfaceByName(name)
	if err != nil {
		return nil
	}
	addrs, err := iface.Addrs()
	if err != nil {
		return nil
	}
	var out []netip.Prefix
	for _, a := range addrs {
		ipnet, ok := a.(*net.IPNet)
		if !ok || ipnet.IP.To4() == nil {
			continue
		}
		addr, _ := netip.AddrFromSlice(ipnet.IP.To4())
		bits, _ := ipnet.Mask.Size()
		out = append(out, netip.PrefixFrom(addr, bits))
	}
	return out
}

// arpProbe sends one datagram to addr so the kernel asks the network who has it, then reads the
// kernel's neighbour table: an entry that is complete means another machine answered.
func arpProbe(root string) func(ctx context.Context, iface string, addr netip.Addr) (bool, bool) {
	return func(ctx context.Context, iface string, addr netip.Addr) (bool, bool) {
		inNetwork := false
		for _, p := range kernelAddrs(iface) {
			if p.Addr() == addr {
				return false, true // the card's own address
			}
			if p.Masked().Contains(addr) {
				inNetwork = true
			}
		}
		if !inNetwork {
			return false, false
		}
		// the datagram leaves by this card, or the answer would say nothing of its network
		d := net.Dialer{Control: bindToDevice(iface)}
		conn, err := d.DialContext(ctx, "udp4", netip.AddrPortFrom(addr, 9).String())
		if err != nil {
			return false, false
		}
		_, _ = conn.Write([]byte{0})
		_ = conn.Close()
		select {
		case <-ctx.Done():
			return false, false
		case <-time.After(1500 * time.Millisecond):
		}
		return arpComplete(filepath.Join(root, "proc", "net", "arp"), iface, addr), true
	}
}

// arpComplete reads /proc/net/arp: "IP address  HW type  Flags  HW address  Mask  Device"; flag
// 0x2 is a complete entry.
func arpComplete(file, iface string, addr netip.Addr) bool {
	b, err := os.ReadFile(file)
	if err != nil {
		return false
	}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 6 || f[0] != addr.String() || f[5] != iface {
			continue
		}
		var flags int
		if _, err := fmt.Sscanf(f[2], "0x%x", &flags); err == nil && flags&0x2 != 0 && f[3] != "00:00:00:00:00:00" {
			return true
		}
	}
	return false
}

// writeAtomic writes a file through a temporary file in its directory, synced, then renamed. A file that was there
// keeps its owner.
func writeAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".recasaos-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if uid, gid, ok := ownerOf(path); ok {
		if err := tmp.Chown(uid, gid); err != nil {
			tmp.Close()
			return err
		}
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return err
	}
	return syncDir(dir)
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	if err := d.Sync(); err != nil && !errors.Is(err, os.ErrInvalid) {
		return err
	}
	return nil
}
