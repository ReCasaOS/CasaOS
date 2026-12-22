//go:build !linux

package ipv4conf

import "os"

// lock is the in-process lock alone where there is no flock (development builds).
func (m *Manager) lock() (func(), error) {
	if err := os.MkdirAll(m.Dir, 0o700); err != nil {
		return nil, err
	}
	return func() {}, nil
}

func ownerOf(string) (uid, gid int, ok bool) { return 0, 0, false }
