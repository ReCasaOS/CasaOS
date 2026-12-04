package service

import (
	"errors"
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
// A directory somebody other than root owns (an app, which takes it back when
// it starts, or a person) keeps its owner where the filesystem enforces POSIX
// ACLs: the account gets an entry on it and on what is made in it, so the app
// keeps working, and so does the share. Any other directory goes to the
// account, 0770, as it always has: root's, a share account's (an owner change
// re-owns its files), and one on a filesystem where the entry does not work
// (FAT, exFAT, NTFS, a mergerfs pool mounted without posix_acl).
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

	if keepsItsOwner(path) {
		// a guest share leaves its folder open to everyone: a protected one closes it, before the entry,
		// since a chmod after it would narrow the entry's mask
		if err := closeToOthers(path); err != nil {
			return err
		}

		if grantShareACL(path, account.Uid, account.Gid) {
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
// gone and whose owner is a share account's uid no account has now. A
// directory that kept its owner only loses the account's entries.
func ReleaseShareFromUser(path, username string) error {
	if _, err := ValidateSharePath(path); err != nil {
		return err
	}

	owner, err := folderOwner(path)
	if err != nil {
		return err
	}

	if account, err := user.Lookup(username); err == nil {
		if uid, err := strconv.Atoi(account.Uid); err == nil && uid != owner {
			revokeShareACL(path, account.Uid)

			return nil
		}
	} else if !GoneShareAccountID(owner) {
		// the account is gone and the folder is not a share account's: its entry cannot be named any more
		return nil
	}

	if err := os.Chown(path, 0, 0); err != nil {
		return err
	}

	return os.Chmod(path, 0o755)
}

// keepsItsOwner says whether path belongs to somebody other than root and the
// share accounts, live or gone. A variable for the tests, which cannot make a
// share account.
var keepsItsOwner = func(path string) bool {
	owner, err := folderOwner(path)
	if err != nil || owner == 0 || GoneShareAccountID(owner) {
		return false
	}

	account, err := user.LookupId(strconv.Itoa(owner))

	return err != nil || !IsSambaShareAccount(account.Username)
}

// GoneShareAccountID says whether uid is in the range share accounts take
// their ids from and no account has it now: a share account deleted from the
// shell. A container's uid outside that range is never taken for one.
func GoneShareAccountID(uid int) bool {
	if !InShareAccountRange(uid) {
		return false
	}

	_, err := user.LookupId(strconv.Itoa(uid))

	return errors.As(err, new(user.UnknownUserIdError))
}

// InShareAccountRange says whether uid is in the range share accounts take their ids from.
func InShareAccountRange(uid int) bool {
	low, _ := strconv.Atoi(shareAccountIDs.min)
	high, _ := strconv.Atoi(shareAccountIDs.max)

	return uid >= low && uid <= high
}

func folderOwner(path string) (int, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, err
	}

	return int(info.Sys().(*syscall.Stat_t).Uid), nil
}

// closeToOthers takes everyone's write off a folder, as a guest share leaves
// it, keeping its other bits.
func closeToOthers(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}

	if info.Mode().Perm()&0o002 == 0 {
		return nil
	}

	return os.Chmod(path, info.Mode()&(os.ModePerm|os.ModeSetuid|os.ModeSetgid|os.ModeSticky)&^0o002)
}
