package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-ini/ini"
)

func TestFillTrustedLinksOnce(t *testing.T) {
	dir := t.TempDir()
	conf, marker := filepath.Join(dir, "casaos.conf"), filepath.Join(dir, "filled")
	before := "[app]\nLogPath = /var/log ; kept\n\n[file]\n; a comment\nManagementRoots =\n"
	if err := os.WriteFile(conf, []byte(before), 0o640); err != nil {
		t.Fatal(err)
	}
	path, setting := ConfigFilePath, *FileSettingInfo
	t.Cleanup(func() { ConfigFilePath, *FileSettingInfo = path, setting })
	ConfigFilePath, FileSettingInfo.TrustedLinks = conf, ""

	calls := 0
	found := func() []string { calls++; return []string{"/DATA/AppData", "/DATA/Media"} }
	if err := FillTrustedLinks(marker, found); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(conf)
	if want := "[app]\nLogPath = /var/log ; kept\n\n[file]\nTrustedLinks = /DATA/AppData,/DATA/Media\n; a comment\nManagementRoots =\n"; string(data) != want {
		t.Errorf("casaos.conf:\n%s\nwant:\n%s", data, want)
	}
	if info, _ := os.Stat(conf); info.Mode().Perm() != 0o640 {
		t.Errorf("mode %v, want kept", info.Mode().Perm())
	}
	loaded, err := ini.Load(conf)
	if err != nil || loaded.Section("file").Key("TrustedLinks").String() != "/DATA/AppData,/DATA/Media" {
		t.Errorf("the file does not read back: %v", err)
	}
	if FileSettingInfo.TrustedLinks != "/DATA/AppData,/DATA/Media" {
		t.Errorf("setting = %q", FileSettingInfo.TrustedLinks)
	}

	// emptied by hand: stays empty, never filled again
	if err := setFileKey(conf, "TrustedLinks", ""); err != nil {
		t.Fatal(err)
	}
	FileSettingInfo.TrustedLinks = ""
	if err := FillTrustedLinks(marker, found); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Errorf("filled %d times, want once", calls)
	}
	data, _ = os.ReadFile(conf)
	if !strings.Contains(string(data), "TrustedLinks = \n") || FileSettingInfo.TrustedLinks != "" {
		t.Errorf("an emptied list was filled again:\n%s", data)
	}
}

func TestFillTrustedLinksKeepsAndAdds(t *testing.T) {
	dir := t.TempDir()
	conf, marker := filepath.Join(dir, "casaos.conf"), filepath.Join(dir, "filled")
	if err := os.WriteFile(conf, []byte("[app]\nX = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	path, setting := ConfigFilePath, *FileSettingInfo
	t.Cleanup(func() { ConfigFilePath, *FileSettingInfo = path, setting })
	ConfigFilePath, FileSettingInfo.TrustedLinks = conf, ""

	// nothing found: the file is not written, the marker is
	if err := FillTrustedLinks(marker, func() []string { return nil }); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(conf); string(data) != "[app]\nX = 1\n" {
		t.Errorf("the file was written: %q", data)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("no marker: %v", err)
	}

	// no [file] section, a link already declared by hand: kept, the new one added
	os.Remove(marker)
	FileSettingInfo.TrustedLinks = "/DATA"
	if err := FillTrustedLinks(marker, func() []string { return []string{"/DATA", "/DATA/AppData"} }); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(conf); string(data) != "[app]\nX = 1\n\n[file]\nTrustedLinks = /DATA,/DATA/AppData\n" {
		t.Errorf("casaos.conf: %q", data)
	}
}

// The marker's folder is made if missing, a conf that is a link stays one and its file is
// written, with its mode kept whatever the umask.
func TestFillTrustedLinksMarkerFolderAndLinkedConf(t *testing.T) {
	dir := t.TempDir()
	real, conf := filepath.Join(dir, "real.conf"), filepath.Join(dir, "casaos.conf")
	if err := os.WriteFile(real, []byte("[file]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(real, 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, conf); err != nil {
		t.Skip("no symlinks here:", err)
	}
	marker := filepath.Join(dir, "db", "sub", "filled")
	path, setting := ConfigFilePath, *FileSettingInfo
	t.Cleanup(func() { ConfigFilePath, *FileSettingInfo = path, setting })
	ConfigFilePath, FileSettingInfo.TrustedLinks = conf, ""

	if err := FillTrustedLinks(marker, func() []string { return []string{"/DATA/AppData"} }); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("no marker: %v", err)
	}
	if info, err := os.Lstat(conf); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the conf is no longer a link: %v", err)
	}
	if data, _ := os.ReadFile(real); string(data) != "[file]\nTrustedLinks = /DATA/AppData\n" {
		t.Errorf("the linked file: %q", data)
	}
	if info, _ := os.Stat(real); info.Mode().Perm() != 0o666 {
		t.Errorf("mode %v, want 0666 kept", info.Mode().Perm())
	}
}
