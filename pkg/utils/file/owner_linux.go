//go:build linux

package file

import "os"

func lchown(fsys Lchowner, name string, uid, gid int) error { return fsys.Lchown(name, uid, gid) }

func fchown(f *os.File, uid, gid int) error { return f.Chown(uid, gid) }
