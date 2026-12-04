package service

import (
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"syscall"
)

// grantShareACL gives uid an entry on path, for the folder and for what will be made in it, and says whether
// it works. setfacl succeeds on a mergerfs pool mounted without posix_acl and the entry does nothing there, so
// the account is made to try the folder; when it cannot get in, the entry is taken away again.
func grantShareACL(path, uid, gid string) bool {
	if _, err := exec.LookPath("setfacl"); err != nil {
		return false
	}

	if exec.Command("setfacl", "-P", "-m", "u:"+uid+":rwx,d:u:"+uid+":rwx", path).Run() != nil {
		return false
	}

	if accountCanWrite(path, uid, gid) {
		return true
	}

	revokeShareACL(path, uid)

	return false
}

// revokeShareACL takes uid's entries off path, by number, which works once its account is gone. An entry that
// is not there, or a filesystem without ACLs, is no error. When no named entry is left, the mask and the
// default ACL the grant brought go too: a default ACL left behind would overrule the app's umask in the folder.
func revokeShareACL(path, uid string) {
	if exec.Command("setfacl", "-P", "-x", "u:"+uid+",d:u:"+uid, path).Run() != nil {
		return
	}

	if acl := FolderACL(path); acl != "" && !namedEntry.MatchString(acl) {
		_ = exec.Command("setfacl", "-P", "-b", path).Run()
	}
}

// namedEntry is an entry for a given user or group, by number, in what getfacl -n writes.
var namedEntry = regexp.MustCompile(`(?m)^(default:)?(user|group):[0-9]+:`)

// FolderHasEntry says whether path's ACL names uid.
func FolderHasEntry(path string, uid int) bool {
	for _, line := range strings.Split(FolderACL(path), "\n") {
		if strings.HasPrefix(line, "user:"+strconv.Itoa(uid)+":") {
			return true
		}
	}

	return false
}

// accountCanWrite says whether uid:gid, as an account's ids read, may enter path and make files in it, as the
// kernel decides it.
var accountCanWrite = func(path, uid, gid string) bool {
	u, err := strconv.ParseUint(uid, 10, 32)
	if err != nil {
		return false
	}

	g, err := strconv.ParseUint(gid, 10, 32)
	if err != nil {
		return false
	}

	cmd := exec.Command("test", "-w", path, "-a", "-x", path)
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(u), Gid: uint32(g), Groups: []uint32{}}}

	return cmd.Run() == nil
}

// FolderACL is path's ACL, defaults included, by number, for PutFolderACL to put back; "" when it cannot be read.
func FolderACL(path string) string {
	out, err := exec.Command("getfacl", "-cn", path).Output()
	if err != nil {
		return ""
	}

	return string(out)
}

// PutFolderACL puts back an ACL FolderACL read. Every entry is taken off first, so the defaults added since go
// too. A folder that had no entry only loses the ones added since, and a filesystem without ACLs is no error then.
func PutFolderACL(path, acl string) error {
	if acl == "" {
		return nil
	}

	cleared := exec.Command("setfacl", "-P", "-b", path).Run()
	if !hasEntries(acl) {
		return nil
	}

	if cleared != nil {
		return cleared
	}

	cmd := exec.Command("setfacl", "-P", "--set-file=-", path)
	cmd.Stdin = strings.NewReader(acl)

	return cmd.Run()
}

// hasEntries says whether an ACL holds more than the owner, group and others the mode already says.
func hasEntries(acl string) bool {
	for _, line := range strings.Split(acl, "\n") {
		if strings.HasPrefix(line, "mask::") || strings.HasPrefix(line, "default:") {
			return true
		}
	}

	return false
}
