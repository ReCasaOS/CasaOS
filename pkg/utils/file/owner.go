package file

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sync"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"go.uber.org/zap"
)

// The owner of what Files writes: a box setting (files-owner.json), absent by default, and
// then nothing is chowned and new files stay root's, as before. When it is set, every file
// and folder a Files operation has just made is given that uid and gid; what was already
// there keeps its owner.

// OwnerFile is the setting's file (a var for the tests).
var OwnerFile = "/var/lib/casaos/files-owner.json"

// MaxOwnerID is the highest uid or gid taken: what an int holds on every build (arm-7 included),
// well past the ids a box gives its accounts.
const MaxOwnerID = math.MaxInt32

// Owner is files-owner.json.
type Owner struct {
	UID int64 `json:"uid"`
	GID int64 `json:"gid"`
}

// Valid says whether both ids are ones chown takes.
func (o Owner) Valid() bool {
	return o.UID >= 0 && o.UID <= MaxOwnerID && o.GID >= 0 && o.GID <= MaxOwnerID
}

var (
	ownerMu     sync.Mutex
	ownerCached *Owner
	ownerLoaded bool
)

// LoadOwner is the setting, nil when there is none. A file that cannot be read or parsed,
// or holds ids out of range, is no setting: when in doubt, nothing is chowned.
func LoadOwner() *Owner {
	ownerMu.Lock()
	defer ownerMu.Unlock()
	if !ownerLoaded {
		ownerCached, ownerLoaded = readOwner(), true
	}
	if ownerCached == nil {
		return nil
	}
	o := *ownerCached
	return &o
}

func readOwner() *Owner {
	data, err := os.ReadFile(OwnerFile)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			logger.Error("the owner of Files' new files cannot be read: none is set", zap.Error(err))
		}
		return nil
	}
	var raw struct{ UID, GID *int64 }
	if json.Unmarshal(data, &raw) != nil || raw.UID == nil || raw.GID == nil || !(Owner{*raw.UID, *raw.GID}).Valid() {
		logger.Error("the owner of Files' new files is malformed: none is set", zap.String("file", OwnerFile))
		return nil
	}
	return &Owner{UID: *raw.UID, GID: *raw.GID}
}

// SaveOwner writes the setting, or removes it for nil (new files stay root's).
func SaveOwner(o *Owner) error {
	ownerMu.Lock()
	defer ownerMu.Unlock()
	if o == nil {
		if err := os.Remove(OwnerFile); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	} else {
		if !o.Valid() {
			return fmt.Errorf("uid and gid go from 0 to %d", MaxOwnerID)
		}
		data, err := json.Marshal(o)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(OwnerFile), 0o755); err != nil {
			return err
		}
		if err := WriteFileAtomic(OwnerFile, data); err != nil {
			return err
		}
	}
	ownerCached, ownerLoaded = nil, true
	if o != nil {
		c := *o
		ownerCached = &c
	}
	return nil
}

// Lchowner is where a name is chowned: the host's paths (Host) or an account's os.Root.
type Lchowner interface {
	Lchown(name string, uid, gid int) error
}

type hostPaths struct{}

func (hostPaths) Lchown(name string, uid, gid int) error { return os.Lchown(name, uid, gid) }

// Host chowns by the host's paths.
var Host Lchowner = hostPaths{}

// Chown gives what one operation makes the setting's owner. A nil *Chown (no setting) does
// nothing. A filesystem that keeps no owners (FAT, exFAT, NTFS, a network share) refuses:
// that is logged once for the operation and never fails it.
type Chown struct {
	uid, gid int
	once     sync.Once
}

// NewChown is the setting as it is now, for one operation; nil when none is set.
func NewChown() *Chown {
	o := LoadOwner()
	if o == nil {
		return nil
	}
	return &Chown{uid: int(o.UID), gid: int(o.GID)}
}

// Apply chowns name, which the operation has just made; a link is chowned itself, never
// what it points to.
func (c *Chown) Apply(fsys Lchowner, name string) {
	if c == nil {
		return
	}
	c.refused(name, lchown(fsys, name, c.uid, c.gid))
}

// ApplyFile chowns the open file f, which the operation has just made (by its descriptor: no
// name to resolve again).
func (c *Chown) ApplyFile(f *os.File) {
	if c == nil {
		return
	}
	c.refused(f.Name(), fchown(f, c.uid, c.gid))
}

func (c *Chown) refused(name string, err error) {
	if err != nil {
		c.once.Do(func() {
			logger.Info("the owner of Files' new files could not be set here: they stay root's", zap.String("path", name), zap.Error(err))
		})
	}
}

// ApplyDown chowns first, which the operation has just made, and each folder below it on the
// way to leaf (leaf included). first "" (nothing was made) chowns nothing. The deepest goes
// first: while a level is chowned, the folders above it are still root's, so the new owner
// cannot swap one of them for a link that would lead a later chown elsewhere.
func (c *Chown) ApplyDown(fsys Lchowner, first, leaf string) {
	if c == nil || first == "" {
		return
	}
	var chain []string
	for p := filepath.Clean(leaf); ; p = filepath.Dir(p) {
		chain = append(chain, p)
		if p == filepath.Clean(first) || p == filepath.Dir(p) || p == "." {
			break
		}
	}
	for _, p := range chain {
		c.Apply(fsys, p)
	}
}

// FirstMissing is the highest folder of dir's path that lstat does not find, "" when dir is
// there: what a MkdirAll of dir will make, from there down. Read before the MkdirAll.
func FirstMissing(lstat func(string) (fs.FileInfo, error), dir string) string {
	missing := ""
	for p := filepath.Clean(dir); ; p = filepath.Dir(p) {
		if _, err := lstat(p); err == nil {
			return missing
		}
		missing = p
		if p == filepath.Dir(p) || p == "." {
			return missing
		}
	}
}

type chownKey struct{}

// WithChown carries an operation's Chown down to the copies it makes (CopyDirContext, CopyInRoots).
func WithChown(ctx context.Context, c *Chown) context.Context {
	return context.WithValue(ctx, chownKey{}, c)
}

func chownOf(ctx context.Context) *Chown {
	c, _ := ctx.Value(chownKey{}).(*Chown)
	return c
}
