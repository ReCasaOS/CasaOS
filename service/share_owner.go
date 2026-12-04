package service

import (
	"os"
	"os/user"
	"strconv"
	"syscall"
)

// RestrictShareToUser lets the account allowed to mount a share into its
// directory.
//
// Without this the directory stays root-owned, while the Samba session runs as
// that account: the share would authenticate correctly and then refuse every
// write, which reads as a broken feature rather than a permissions problem.
//
// Where the filesystem enforces POSIX ACLs the directory keeps its owner and
// mode, and the account gets an entry on it and on what is made in it: an app
// that owns its folder, and takes it back when it starts, keeps working, and so
// does the share. Elsewhere (FAT, exFAT, NTFS, a mergerfs pool mounted without
// posix_acl) the directory goes to the account, 0770, as it always has, and so
// does a directory a share account owns already: an owner change re-owns its
// files.
//
// path must already have been through ValidateSharePath.
func RestrictShareToUser(path, username string) error {
	account, err := user.Lookup(username)
	if err != nil {
		return err
	}

	uid, err := strconv.Atoi(account.Uid)
	if err != nil {
		return err
	}

	gid, err := strconv.Atoi(account.Gid)
	if err != nil {
		return err
	}

	if !ownedByShareAccount(path) {
		// a guest share leaves root's folder open to everyone: a protected one closes it, before the entry,
		// since a chmod after it would narrow the entry's mask
		if err := closeGuestFolder(path); err != nil {
			return err
		}

		if grantShareACL(path, uid, gid) {
			return nil
		}
	}

	if err := os.Chown(path, uid, gid); err != nil {
		return err
	}

	return os.Chmod(path, 0o770)
}

// ReleaseShareFromUser takes a share's account out of its directory when the
// share goes away or changes owner.
//
// A directory handed to the account goes back to root: leaving it owned by a
// share account would keep that account in control of the folder long after
// the share, and the account itself, are gone. So does one whose account is
// gone and whose owner no account has. A directory that kept its owner only
// loses the account's entries.
func ReleaseShareFromUser(path, username string) error {
	if _, err := ValidateSharePath(path); err != nil {
		return err
	}

	info, err := os.Stat(path)
	if err != nil {
		return err
	}

	owner := int(info.Sys().(*syscall.Stat_t).Uid)

	if account, err := user.Lookup(username); err == nil {
		if uid, err := strconv.Atoi(account.Uid); err == nil && uid != owner {
			revokeShareACL(path, uid)

			return nil
		}
	} else if _, err := user.LookupId(strconv.Itoa(owner)); err == nil {
		// the account is gone and the folder is somebody's: its entry cannot be named any more
		return nil
	}

	if err := os.Chown(path, 0, 0); err != nil {
		return err
	}

	return os.Chmod(path, 0o755)
}

// ownedByShareAccount says whether path belongs to a share account, as a share
// made before ACLs, or on a filesystem without them, leaves it. A variable for
// the tests, which cannot make one.
var ownedByShareAccount = func(path string) bool {
	info, err := os.Stat(path)
	if err != nil {
		return false
	}

	account, err := user.LookupId(strconv.FormatUint(uint64(info.Sys().(*syscall.Stat_t).Uid), 10))

	return err == nil && IsSambaShareAccount(account.Username)
}

// closeGuestFolder takes everyone's write off a folder a guest share left as
// root's and 0777.
func closeGuestFolder(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}

	if info.Sys().(*syscall.Stat_t).Uid != 0 || info.Mode().Perm() != 0o777 {
		return nil
	}

	return os.Chmod(path, 0o755)
}
