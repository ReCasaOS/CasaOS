package service

import (
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// aclFolder is a folder on a filesystem that enforces POSIX ACLs, for a test run as root with setfacl.
// CI sets SHARE_ACL_REQUIRED, so there these tests fail instead of skipping.
func aclFolder(t *testing.T, mode os.FileMode) string {
	t.Helper()

	skip := t.Skip
	if os.Getenv("SHARE_ACL_REQUIRED") != "" {
		skip = t.Fatal
	}

	if os.Geteuid() != 0 {
		skip("needs root, to act as another account")
	}

	if _, err := exec.LookPath("setfacl"); err != nil {
		skip("needs setfacl (package acl)")
	}

	// the account walks down to the folder, and a share lives under one of the share roots
	dir := t.TempDir()
	for _, d := range []string{filepath.Dir(dir), dir} {
		if err := os.Chmod(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	roots := shareRoots
	shareRoots = append(append([]string{}, shareRoots...), dir)
	t.Cleanup(func() { shareRoots = roots })

	path := dir + "/share"
	if err := os.Mkdir(path, mode); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}

	if exec.Command("setfacl", "-m", "u:4242:r", path).Run() != nil || exec.Command("setfacl", "-b", path).Run() != nil {
		skip("the temporary folder's filesystem takes no ACLs")
	}

	return path
}

func aclOf(t *testing.T, path string) string {
	t.Helper()

	out, err := exec.Command("getfacl", "-cn", path).Output()
	if err != nil {
		t.Fatal(err)
	}

	return string(out)
}

func ownerAndMode(t *testing.T, path string) (int, os.FileMode) {
	t.Helper()

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	return int(info.Sys().(*syscall.Stat_t).Uid), info.Mode().Perm()
}

func nobody(t *testing.T) (string, int) {
	t.Helper()

	account, err := user.Lookup("nobody")
	if err != nil {
		t.Skip("no account nobody")
	}

	uid, _ := strconv.Atoi(account.Uid)

	return account.Username, uid
}

// A folder an app owns keeps its owner and mode: the account gets in by an entry, for the folder and what is made in it.
func TestShareACLKeepsTheFolderAsItIs(t *testing.T) {
	path := aclFolder(t, 0o770)
	if err := os.Chown(path, 4343, 4343); err != nil {
		t.Fatal(err)
	}

	name, uid := nobody(t)
	if err := RestrictShareToUser(path, name); err != nil {
		t.Fatal(err)
	}

	if owner, mode := ownerAndMode(t, path); owner != 4343 || mode != 0o770 {
		t.Fatalf("owner %d mode %o", owner, mode)
	}

	acl := aclOf(t, path)
	if !strings.Contains(acl, "user:"+strconv.Itoa(uid)+":rwx") || !strings.Contains(acl, "default:user:"+strconv.Itoa(uid)+":rwx") {
		t.Fatalf("no entry for the account:\n%s", acl)
	}

	if !accountCanWrite(path, strconv.Itoa(uid), strconv.Itoa(uid)) {
		t.Fatal("the account cannot write the folder")
	}

	// the share goes: the entries go, and the mask and default ACL they brought, the app keeps its folder
	if err := ReleaseShareFromUser(path, name); err != nil {
		t.Fatal(err)
	}

	if owner, mode := ownerAndMode(t, path); owner != 4343 || mode != 0o770 {
		t.Fatalf("after: owner %d mode %o", owner, mode)
	}

	if acl := aclOf(t, path); strings.Contains(acl, ":"+strconv.Itoa(uid)+":") || strings.Contains(acl, "default:") || strings.Contains(acl, "mask::") {
		t.Fatalf("something is left:\n%s", acl)
	}
}

// Root's folder has no app to keep it: it goes to the account, as it always has.
func TestShareACLHandsRootsFolderToTheAccount(t *testing.T) {
	path := aclFolder(t, 0o755)
	name, uid := nobody(t)

	if err := RestrictShareToUser(path, name); err != nil {
		t.Fatal(err)
	}

	if owner, mode := ownerAndMode(t, path); owner != uid || mode != 0o770 {
		t.Fatalf("owner %d mode %o", owner, mode)
	}

	if acl := aclOf(t, path); strings.Contains(acl, ":"+strconv.Itoa(uid)+":") {
		t.Fatalf("an entry was added:\n%s", acl)
	}
}

// A folder a guest share left open to everyone is closed when an account protects it, its other bits kept.
func TestShareACLClosesAGuestFolder(t *testing.T) {
	path := aclFolder(t, 0o777)
	if err := os.Chown(path, 4343, 4343); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(path, 0o777|os.ModeSetgid); err != nil {
		t.Fatal(err)
	}

	name, uid := nobody(t)
	if err := RestrictShareToUser(path, name); err != nil {
		t.Fatal(err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	if owner, mode := ownerAndMode(t, path); owner != 4343 || mode&0o002 != 0 || info.Mode()&os.ModeSetgid == 0 {
		t.Fatalf("owner %d mode %v", owner, info.Mode())
	}

	if !accountCanWrite(path, strconv.Itoa(uid), strconv.Itoa(uid)) {
		t.Fatal("the account cannot write the folder")
	}
}

// Where the entry does nothing (a mergerfs pool mounted without posix_acl takes it and ignores it), the folder
// goes to the account as before, and nothing is left behind.
func TestShareACLFallsBackToTheOwnerWhereItDoesNotWork(t *testing.T) {
	path := aclFolder(t, 0o755)
	if err := os.Chown(path, 4343, 4343); err != nil {
		t.Fatal(err)
	}

	name, uid := nobody(t)

	previous := accountCanWrite
	accountCanWrite = func(string, string, string) bool { return false }
	t.Cleanup(func() { accountCanWrite = previous })

	if err := RestrictShareToUser(path, name); err != nil {
		t.Fatal(err)
	}

	if owner, mode := ownerAndMode(t, path); owner != uid || mode != 0o770 {
		t.Fatalf("owner %d mode %o", owner, mode)
	}

	if acl := aclOf(t, path); strings.Contains(acl, ":"+strconv.Itoa(uid)+":") || strings.Contains(acl, "default:") {
		t.Fatalf("something is left:\n%s", acl)
	}

	// handed to the account, it goes back to root as before
	if err := ReleaseShareFromUser(path, name); err != nil {
		t.Fatal(err)
	}

	if owner, mode := ownerAndMode(t, path); owner != 0 || mode != 0o755 {
		t.Fatalf("after: owner %d mode %o", owner, mode)
	}
}

// A folder a share account was given keeps being handed over: an owner change re-owns its files.
func TestShareACLLeavesAShareAccountsFolderToTheOwner(t *testing.T) {
	path := aclFolder(t, 0o770)
	if err := os.Chown(path, 4343, 4343); err != nil {
		t.Fatal(err)
	}

	name, uid := nobody(t)

	previous := keepsItsOwner
	keepsItsOwner = func(string) bool { return false }
	t.Cleanup(func() { keepsItsOwner = previous })

	if err := RestrictShareToUser(path, name); err != nil {
		t.Fatal(err)
	}

	if owner, _ := ownerAndMode(t, path); owner != uid {
		t.Fatalf("owner %d", owner)
	}

	if acl := aclOf(t, path); strings.Contains(acl, ":"+strconv.Itoa(uid)+":") {
		t.Fatalf("an entry was added:\n%s", acl)
	}
}

// A share account deleted from the shell leaves its uid; a container's uid outside the range is never one.
func TestGoneShareAccountIDIsInTheRangeOnly(t *testing.T) {
	if GoneShareAccountID(911) || GoneShareAccountID(0) {
		t.Fatal("a uid outside the range")
	}

	for uid := 800; uid <= 899; uid++ {
		if _, err := user.LookupId(strconv.Itoa(uid)); err != nil {
			if !GoneShareAccountID(uid) {
				t.Fatalf("%d has no account and is in the range", uid)
			}

			return
		}
	}
}

// An undo puts the entries back exactly, defaults included.
func TestFolderACLPutsTheEntriesBack(t *testing.T) {
	path := aclFolder(t, 0o770)

	if err := exec.Command("setfacl", "-m", "u:4242:rwx,d:u:4242:rwx", path).Run(); err != nil {
		t.Fatal(err)
	}

	before := FolderACL(path)

	if err := exec.Command("setfacl", "-x", "u:4242,d:u:4242", path).Run(); err != nil {
		t.Fatal(err)
	}

	if err := exec.Command("setfacl", "-m", "u:4343:rwx,d:u:4343:rwx", path).Run(); err != nil {
		t.Fatal(err)
	}

	if err := PutFolderACL(path, before); err != nil {
		t.Fatal(err)
	}

	if after := aclOf(t, path); after != before {
		t.Fatalf("after:\n%s\nbefore:\n%s", after, before)
	}

	// a folder that had no entry loses the ones added since, defaults included
	plain := aclFolder(t, 0o770)
	none := FolderACL(plain)

	if err := exec.Command("setfacl", "-m", "u:4343:rwx,d:u:4343:rwx", plain).Run(); err != nil {
		t.Fatal(err)
	}

	if err := PutFolderACL(plain, none); err != nil {
		t.Fatal(err)
	}

	if after := aclOf(t, plain); strings.Contains(after, "4343") {
		t.Fatalf("an entry is left:\n%s", after)
	}
}
