//go:build linux

package fileroots

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

var (
	// linkParents: the folders a declared link may sit in; rootOwned: whether the owner of a
	// link is root. Tests set both.
	linkParents = []string{"/", "/DATA"}
	rootOwned   = func(uid uint32) bool { return uid == 0 }
)

const maxHops = 40

// OpenWrite opens dir as an os.Root for the owner's writes, like OpenFolder: no symlink
// anywhere in its path, except one of TrustedLinks that sits directly in / or /DATA and is
// owned by root, its target then held to the same rule. Anything else: ErrLinkInPath.
// Each component is opened without following it, so what is checked is what is opened.
func OpenWrite(dir string) (*os.Root, error) {
	if !filepath.IsAbs(dir) {
		return nil, &os.PathError{Op: "open", Path: dir, Err: fs.ErrInvalid}
	}
	// no link at all, as OpenFolder; only a path that holds one is walked
	fd, err := unix.Openat2(unix.AT_FDCWD, filepath.Clean(dir), &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS,
	})
	if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOSYS) {
		fd, err = walkNoLinks(dir)
	}
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: dir, Err: err}
	}
	defer unix.Close(fd)
	return os.OpenRoot(fmt.Sprintf("/proc/self/fd/%d", fd))
}

// walkNoLinks opens path one component at a time from /, O_PATH|O_NOFOLLOW, a declared link
// replaced by its target and the walk started again from /.
func walkNoLinks(path string) (int, error) {
	fd, err := unix.Open("/", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	at, rest, hops := "/", components(path), 0
	for len(rest) > 0 {
		name := rest[0]
		rest = rest[1:]
		next, err := unix.Openat(fd, name, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			unix.Close(fd)
			return -1, err
		}
		var st unix.Stat_t
		if err := unix.Fstat(next, &st); err != nil {
			unix.Close(next)
			unix.Close(fd)
			return -1, err
		}
		here := filepath.Join(at, name)
		if st.Mode&unix.S_IFMT != unix.S_IFLNK {
			unix.Close(fd)
			fd, at = next, here
			continue
		}
		target, err := declaredTarget(next, at, here, st.Uid)
		unix.Close(next)
		unix.Close(fd)
		if hops++; err != nil || hops > maxHops {
			return -1, ErrLinkInPath
		}
		if fd, err = unix.Open("/", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0); err != nil {
			return -1, err
		}
		at, rest = "/", append(components(target), rest...)
	}
	return fd, nil
}

// declaredTarget is the absolute target of the link fd (here, in the folder at), or
// ErrLinkInPath when the link is not one that may be followed.
func declaredTarget(fd int, at, here string, uid uint32) (string, error) {
	if !slices.Contains(TrustedLinks, here) || !slices.Contains(linkParents, at) || !rootOwned(uid) {
		return "", ErrLinkInPath
	}
	buf := make([]byte, unix.PathMax)
	n, err := unix.Readlinkat(fd, "", buf)
	if err != nil || n >= len(buf) {
		return "", ErrLinkInPath
	}
	target := string(buf[:n])
	if !filepath.IsAbs(target) {
		// a leading ".." climbs from at, which has no link in it; one after a name would
		// climb from wherever that name leads: refused
		parts := strings.Split(target, "/")
		for len(parts) > 0 && (parts[0] == ".." || parts[0] == "." || parts[0] == "") {
			parts = parts[1:]
		}
		if slices.Contains(parts, "..") {
			return "", ErrLinkInPath
		}
		target = filepath.Join(at, target)
	} else if slices.Contains(strings.Split(target, "/"), "..") {
		return "", ErrLinkInPath
	}
	return filepath.Clean(target), nil
}

func components(path string) []string {
	return strings.FieldsFunc(filepath.Clean(path), func(r rune) bool { return r == '/' })
}

// RootLinks: data itself when it is a symlink root owns, else the symlinks root owns directly
// in data. The first value of [file] TrustedLinks.
func RootLinks(data string) []string {
	owned := func(info os.FileInfo) bool {
		st, ok := info.Sys().(*syscall.Stat_t)
		return ok && info.Mode()&os.ModeSymlink != 0 && rootOwned(st.Uid)
	}
	info, err := os.Lstat(data)
	if err != nil {
		return nil
	}
	if info.Mode()&os.ModeSymlink != 0 {
		if owned(info) {
			return []string{data}
		}
		return nil
	}
	entries, err := os.ReadDir(data)
	if err != nil {
		return nil
	}
	var links []string
	for _, e := range entries {
		// a name the comma-separated setting cannot hold is left out
		if info, err := e.Info(); err == nil && owned(info) && !strings.ContainsAny(e.Name(), ",;# \t\r\n") {
			links = append(links, filepath.Join(data, e.Name()))
		}
	}
	return links
}

// RenameBetween renames fromName in the folder of from to toName in the folder of to, both
// single names, the two folders held by their roots (renameat): neither path is read again.
func RenameBetween(from *os.Root, fromName string, to *os.Root, toName string) error {
	if strings.Contains(fromName, "/") || strings.Contains(toName, "/") {
		return &os.LinkError{Op: "rename", Old: fromName, New: toName, Err: fs.ErrInvalid}
	}
	src, err := from.Open(".")
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := to.Open(".")
	if err != nil {
		return err
	}
	defer dst.Close()
	if err := unix.Renameat(int(src.Fd()), fromName, int(dst.Fd()), toName); err != nil {
		return &os.LinkError{Op: "rename", Old: fromName, New: toName, Err: err}
	}
	return nil
}

// Held is the path the folder of root has now, read from its descriptor.
func Held(root *os.Root) (string, error) {
	dir, err := root.Open(".")
	if err != nil {
		return "", err
	}
	defer dir.Close()
	return os.Readlink(fmt.Sprintf("/proc/self/fd/%d", dir.Fd()))
}
