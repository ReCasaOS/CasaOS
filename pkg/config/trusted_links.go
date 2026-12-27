package config

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// FillTrustedLinks sets [file] TrustedLinks once: the links found() returns are added to the
// list the file already holds, then marker is written. With marker there it does nothing, so
// a list emptied by hand stays empty. Only that line of the file is written.
func FillTrustedLinks(marker string, found func() []string) error {
	if _, err := os.Stat(marker); err == nil || !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	// before the file is changed, so the marker can be written after it
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		return err
	}
	merged := FileSettingInfo.TrustedLinks
	for _, link := range found() {
		if !strings.Contains(","+merged+",", ","+link+",") {
			merged = strings.TrimPrefix(merged+","+link, ",")
		}
	}
	if merged != FileSettingInfo.TrustedLinks {
		if err := setFileKey(ConfigFilePath, "TrustedLinks", merged); err != nil {
			return err
		}
		FileSettingInfo.TrustedLinks = merged
		if Cfg != nil {
			Cfg.Section("file").Key("TrustedLinks").SetValue(merged)
		}
	}
	return os.WriteFile(marker, nil, 0o644)
}

// setFileKey sets key in the [file] section of the ini file at path, every other line kept
// as it is: the key's line replaced, else one added under the section, else the section.
// A path that is a link keeps it: the file it points to is the one replaced.
func setFileKey(path, key, value string) error {
	path, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	line := key + " = " + value
	lines := strings.Split(string(data), "\n")
	section, header := "", -1
	done := false
	for i, l := range lines {
		t := strings.TrimSpace(l)
		if strings.HasPrefix(t, "[") {
			section = strings.TrimSpace(strings.Trim(t, "[]"))
			if section == "file" {
				header = i
			}
			continue
		}
		if k, _, ok := strings.Cut(t, "="); ok && section == "file" && strings.TrimSpace(k) == key {
			lines[i], done = line, true
			break
		}
	}
	switch {
	case done:
	case header >= 0:
		lines = append(lines[:header+1], append([]string{line}, lines[header+1:]...)...)
	default:
		lines = append(lines, "[file]", line, "")
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(strings.Join(lines, "\n")), info.Mode().Perm()); err != nil {
		return err
	}
	// WriteFile's mode is cut by the umask and left as is on a file already there
	if err := os.Chmod(tmp, info.Mode().Perm()); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
