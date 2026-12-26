package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"

	"github.com/ReCasaOS/CasaOS-Common/utils/appdata"
	"github.com/ReCasaOS/CasaOS/pkg/config"
	model2 "github.com/ReCasaOS/CasaOS/service/model"
)

const (
	sambaConfigDir       = "/etc/samba"
	sambaConfigFile      = "/etc/samba/smb.conf"
	sambaShareConfigName = "smb.casa.conf"
	sambaShareConfigFile = "/etc/samba/smb.casa.conf"
)

// sambaSection renders one share as an smb.conf section.
//
// A share with no Username is written exactly as CasaOS has always written it,
// field for field and line for line. Every row predating authenticated shares
// carries an empty Username, so an upgrade regenerates their sections unchanged.
//
// A protected share lets in its members only, writing for those allowed to,
// and runs every session as the account that owns the directory.
//
// An authenticated share drops the guest access, the world-writable masks and
// the root ownership together. Leaving any single one behind would make the
// authentication decorative: "guest ok" alone re-opens the share, and
// "force user = root" alone hands every file back to root no matter who
// connected.
func sambaSection(share model2.SharesDBModel) string {
	name := filepath.Base(share.Path)

	// "vfs objects" is a per-share setting, which is why the global template
	// leaves its module line commented out: a share without the flag loads no
	// module at all, and putting one in [global] instead is what takes every
	// share down on a host missing vfs_fruit. "fruit:time machine" already
	// implies durable handles and no kernel oplocks, kernel share modes or posix
	// locking for this share, and smbd advertises it as _adisk._tcp over mDNS by
	// itself, so those lines are not repeated here.
	timeMachine := ""
	if share.TimeMachine {
		timeMachine = "vfs objects = catia fruit streams_xattr\n" +
			"fruit:time machine = yes\n"
	}

	if share.Username == "" {
		return "\n[" + name + "]\n" +
			"comment = CasaOS share " + name + "\n" +
			"public = Yes\n" +
			"path = " + share.Path + "\n" +
			"browseable = Yes\n" +
			"read only = No\n" +
			"guest ok = Yes\n" +
			"create mask = 0777\n" +
			"directory mask = 0777\n" +
			"force user = root\n" + timeMachine + "\n"
	}

	// Samba decides who may write from the account that connected, before
	// "force user" swaps in the owner for the file operations themselves. So the
	// share is read-only by default and "write list" opens it to the members
	// allowed to write, while every file on disk still belongs to one account and
	// stays readable and writable for all of them.
	valid, writers := []string{}, []string{}

	for _, member := range share.MemberList() {
		valid = append(valid, member.Username)

		if !member.ReadOnly {
			writers = append(writers, member.Username)
		}
	}

	// A folder that kept its owner (an app's, see RestrictShareToUser) gets what
	// the share makes in it under that owner, so the app can read and delete it;
	// the account reaches it through the folder's default ACL. A folder handed
	// to the account keeps its section as it was.
	inheritOwner := ""
	if shareKeptOwner(share) {
		inheritOwner = "inherit owner = unix only\n"
	}

	writeList := ""
	if len(writers) > 0 {
		writeList = "write list = " + strings.Join(writers, " ") + "\n"
	}

	return "\n[" + name + "]\n" +
		"comment = CasaOS share " + name + "\n" +
		"public = No\n" +
		"path = " + share.Path + "\n" +
		"browseable = Yes\n" +
		"read only = Yes\n" +
		writeList +
		"guest ok = No\n" +
		"valid users = " + strings.Join(valid, " ") + "\n" +
		"create mask = 0660\n" +
		"directory mask = 0770\n" +
		"force user = " + share.Username + "\n" +
		inheritOwner + timeMachine + "\n"
}

// validateSambaConfig asks Samba's own parser whether the generated file is
// usable.
//
// smb.casa.conf is included by smb.conf, and casaos-wsdd.service declares
// PartOf=smbd.service (smb.service where that is Samba's unit): a configuration smbd refuses does not merely break
// sharing, it takes network discovery down with it, and neither failure is
// reported anywhere. Checking first is what stops one bad share from silently
// disabling both.
//
// A host without Samba's tooling installed has nothing to validate against,
// which is not an error.
func validateSambaConfig() error {
	if _, err := exec.LookPath("testparm"); err != nil {
		return nil
	}

	output, err := exec.Command("testparm", "--suppress-prompt", sambaConfigFile).CombinedOutput()
	if err != nil {
		return fmt.Errorf("samba rejected the generated share configuration: %s", strings.TrimSpace(string(output)))
	}

	return nil
}

// SambaMainConfigExternal: the host owns smb.conf ([server] SambaMainConfig =
// external), e.g. an image-built system where it is read-only. CasaOS then
// never writes it (no first-share template, no guest-mapping flip) and manages
// only smb.casa.conf, which the host's smb.conf has to include.
func SambaMainConfigExternal() bool {
	return strings.EqualFold(strings.TrimSpace(config.ServerInfo.SambaMainConfig), "external")
}

var ErrSambaIncludeMissing = errors.New("smb.conf is owned by the host ([server] SambaMainConfig = external) but does not include " + sambaShareConfigFile)

// includesShareConfig: smb.conf has an `include = /etc/samba/smb.casa.conf` line.
func includesShareConfig(mainConfig []byte) bool {
	for _, line := range strings.Split(string(mainConfig), "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if ok && strings.EqualFold(strings.TrimSpace(key), "include") && strings.TrimSpace(value) == sambaShareConfigFile {
			return true
		}
	}
	return false
}

// checkExternalMainConfig: in external mode, the host's smb.conf must include
// smb.casa.conf, or every share CasaOS writes is silently ignored.
func checkExternalMainConfig() error {
	if !SambaMainConfigExternal() {
		return nil
	}
	content, err := os.ReadFile(sambaConfigFile)
	if err != nil {
		return fmt.Errorf("read the host's smb.conf: %w", err)
	}
	if !includesShareConfig(content) {
		return ErrSambaIncludeMissing
	}
	return nil
}

var ErrTimeMachineUnsupported = errors.New("Time Machine needs Samba's vfs_fruit module (package samba-vfs-modules on Debian and Ubuntu)")

// ValidateTimeMachineSupport checks that smbd can load the module a Time
// Machine share names.
//
// testparm parses the configuration without loading VFS modules, so a missing
// one sails through validateSambaConfig and only surfaces as that single share
// refusing every connection. A host without smbd has nothing to check against,
// which is not an error, and neither is a build that lays its modules out
// somewhere unexpected: the guard never turns into a false refusal.
func ValidateTimeMachineSupport() error {
	output, err := exec.Command("smbd", "-b").Output()
	if err != nil {
		return nil
	}

	for _, line := range strings.Split(string(output), "\n") {
		key, dir, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok || key != "MODULESDIR" {
			continue
		}

		if _, err := os.Stat(filepath.Join(strings.TrimSpace(dir), "vfs", "fruit.so")); err != nil {
			return ErrTimeMachineUnsupported
		}

		return nil
	}

	return nil
}

// refusesGuests says whether the global guest mapping can be "never": only when
// some share is protected and none is a guest share.
//
// Under "never" a client that sends a user name Samba does not know, as macOS,
// Time Machine, Windows and smbclient do for a guest share, is refused at login, before
// any share is looked at: every guest share stops working. Under "bad user"
// that client falls back to the guest account, and a protected share still
// refuses it ("guest ok = No" with "valid users"), so the two kinds of share
// work side by side.
//
// With no guest share left, "never" is what makes a client whose user name is
// unknown get asked for a password on a protected share, instead of being let
// in as guest and then refused it.
func refusesGuests(shares []model2.SharesDBModel) bool {
	protected, guest := false, false

	for _, share := range shares {
		if share.Username == "" {
			guest = true
		} else {
			protected = true
		}
	}

	return protected && !guest
}

// syncGuestMapping sets the global guest mapping to "never" when refuseGuests
// is true, otherwise back to "bad user" (see refusesGuests).
//
// Only that one line is rewritten, on an smb.conf CasaOS has already written.
// InitSambaConfig returns early on such hosts, so this is the only route by
// which the setting can reach an existing installation, and regenerating the
// whole file would discard the hand edits the upstream issue thread is full of.
// SyncGuestMapping runs this at every start, so a host left on "never" with
// guest shares is put back on "bad user" by an update alone.
func syncGuestMapping(refuseGuests bool) (bool, error) {
	// external: the host's smb.conf, the host's guest mapping
	if SambaMainConfigExternal() {
		return false, nil
	}

	content, err := os.ReadFile(sambaConfigFile)
	if err != nil {
		return false, err
	}

	updated := withGuestMapping(string(content), refuseGuests)
	if updated == string(content) {
		return false, nil
	}

	return true, os.WriteFile(sambaConfigFile, []byte(updated), 0o644)
}

var (
	guestMappingNever   = regexp.MustCompile(`(?m)^([ \t]*)map to guest = never([ \t]*)$`)
	guestMappingBadUser = regexp.MustCompile(`(?m)^([ \t]*)map to guest = bad user([ \t]*)$`)
)

// withGuestMapping rewrites the guest mapping line CasaOS' smb.conf template
// writes, as a whole line only: the same words inside another setting's value
// are left alone.
func withGuestMapping(conf string, refuseGuests bool) string {
	if refuseGuests {
		return guestMappingBadUser.ReplaceAllString(conf, "${1}map to guest = never${2}")
	}

	return guestMappingNever.ReplaceAllString(conf, "${1}map to guest = bad user${2}")
}

// shareKeptOwner says whether a protected share's folder belongs to somebody
// other than its account, as a share that let it in by an ACL leaves it. A
// variable for the tests.
var shareKeptOwner = func(share model2.SharesDBModel) bool {
	owner, err := folderOwner(share.Path)
	if err != nil {
		return false
	}

	account, err := user.Lookup(share.Username)

	return err == nil && account.Uid != strconv.Itoa(owner)
}

// shareRoots are the directories a share may live under.
//
// Sharing a folder changes its ownership and permissions as root, on a path the
// caller supplies. Without a boundary that is a primitive for handing any
// directory on the host to an arbitrary account, so the API is confined to the
// places a network share plausibly belongs: CasaOS storage and the usual mount
// points for external media.
var shareRoots = []string{
	"/DATA",
	"/var/lib/casaos/files",
	"/mnt",
	"/media",
	"/srv",
}

// removableRoots hold mounted disks, but on a desktop also the per-user
// folders udisks mounts USB drives into (/media/<user>), which belong to that
// user's session and must not be handed to a share account.
var removableRoots = []string{"/mnt", "/media"}

var ErrSharePathNotOnDisk = errors.New("under /media and /mnt only a folder on a mounted disk can be shared")

// ValidateNewSharePath is ValidateSharePath for a folder about to be shared:
// under /media and /mnt the folder must be on a mounted disk, not on the
// system disk (the one / is on). Existing shares are only
// checked with ValidateSharePath, so one made before this rule can still be
// changed or removed.
func ValidateNewSharePath(path string) (string, error) {
	resolved, err := ValidateSharePath(path)
	if err != nil {
		return "", err
	}
	if err := appdata.CheckExport(context.Background(), resolved); err != nil {
		return "", err
	}

	for _, root := range removableRoots {
		if resolved != root && !strings.HasPrefix(resolved, root+string(os.PathSeparator)) {
			continue
		}

		// the system disk is the one / is on: a disk mounted on /mnt or /media
		// itself is a disk, and every folder on it may be shared
		if sameFilesystem(resolved, "/") {
			return "", ErrSharePathNotOnDisk
		}
	}

	return resolved, nil
}

var (
	ErrSharePathNotDirectory = errors.New("only a directory can be shared")
	ErrSharePathOutsideRoots = errors.New("a share must live under /DATA, /mnt, /media or /srv")
)

// ValidateSharePath resolves path and reports whether it is a real directory
// inside one of the permitted roots.
//
// Symlinks are resolved before the check rather than after, so a link planted
// inside a share cannot be used to reach a target outside it.
func ValidateSharePath(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}

	resolved, err = filepath.Abs(resolved)
	if err != nil {
		return "", err
	}

	info, err := os.Lstat(resolved)
	if err != nil {
		return "", err
	}

	if !info.IsDir() {
		return "", ErrSharePathNotDirectory
	}

	for _, root := range shareRoots {
		if resolved == root || strings.HasPrefix(resolved, root+string(os.PathSeparator)) {
			return resolved, nil
		}
	}

	return "", ErrSharePathOutsideRoots
}

// sameFilesystem reports whether a and b live on the same device. When either
// cannot be read it says yes, which refuses the share rather than risk one.
func sameFilesystem(a, b string) bool {
	var sa, sb syscall.Stat_t

	if syscall.Stat(a, &sa) != nil || syscall.Stat(b, &sb) != nil {
		return true
	}

	return sa.Dev == sb.Dev
}
