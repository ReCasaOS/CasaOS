package fleet

import (
	"errors"
	"os"
	"path/filepath"
)

// A change of master (handover) keeps its state in handover.json on the master
// that gives the role and in handover-in.json on the box that takes it.
func (f *Fleet) handoverPath() string   { return filepath.Join(f.Root, StateDir, "handover.json") }
func (f *Fleet) handoverInPath() string { return filepath.Join(f.Root, StateDir, "handover-in.json") }

// ErrHandoverPending: a change of master is under way on this box, and what was
// asked would end the fleet at its relay, or change what is being handed over.
var ErrHandoverPending = errors.New("a change of master is under way on this box: wait for it to end")

// handoverPending says whether either handover file exists: while one does,
// nothing deletes the fleet at its relay or leaves its private network.
func (f *Fleet) handoverPending() bool {
	for _, p := range []string{f.handoverPath(), f.handoverInPath()} {
		if _, err := os.Lstat(p); err == nil {
			return true
		}
	}
	return false
}
