//go:build linux

package file

func lchown(fsys Lchowner, name string, uid, gid int) error { return fsys.Lchown(name, uid, gid) }
