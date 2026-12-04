package service

import (
	"os"
	"path/filepath"
)

// Where systemd keeps unit files; a variable so a test can point it elsewhere.
var sambaUnitDirs = []string{"/usr/lib/systemd/system", "/lib/systemd/system", "/etc/systemd/system"}

// SambaUnitName is the Samba unit of this system: smbd on Debian and Ubuntu,
// smb on Rocky Linux and AlmaLinux. It defaults to smbd.
func SambaUnitName() string {
	for _, unit := range []string{"smbd", "smb"} {
		for _, dir := range sambaUnitDirs {
			if _, err := os.Stat(filepath.Join(dir, unit+".service")); err == nil {
				return unit
			}
		}
	}
	return "smbd"
}
