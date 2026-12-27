package service

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/ReCasaOS/CasaOS/model"
	"github.com/ReCasaOS/CasaOS/pkg/fileroots"
	"github.com/ReCasaOS/CasaOS/pkg/utils/file"
)

// operated runs one owner task and gives its failure code ("" when it went through).
func operated(t *testing.T, kind, style, from, to string) string {
	t.Helper()
	runOperation(t, model.FileOperate{Type: kind, Style: style, To: to, Item: []model.FileItem{{From: from}}})
	_, code := taskOutcome(t.Name())
	return code
}

func readOr(p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		return "<" + err.Error() + ">"
	}
	return string(b)
}

// The owner's copy and move write in a folder opened without following a link that is not
// declared; a copy reads its source as before, a move (which removes it) opens its folder the
// same way as the destination.
func TestTheOwnersCopyAndMoveOpenTheirFolders(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, map[string]string{dir + "/Data/Photos/a.jpg": "a", dir + "/Backup/keep.txt": "k"})
	for link, target := range map[string]string{dir + "/ToBackup": "Backup", dir + "/ToData": "Data"} {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	if code := operated(t, "copy", "overwrite", dir+"/Data/Photos", dir+"/ToBackup"); code != "link_in_path" {
		t.Errorf("copy into a link: %q, want link_in_path", code)
	}
	if code := operated(t, "move", "overwrite", dir+"/ToData/Photos", dir+"/Backup"); code != "link_in_path" {
		t.Errorf("move out of a link: %q, want link_in_path", code)
	}
	if _, err := os.Stat(dir + "/Backup/Photos"); err == nil {
		t.Error("something landed in Backup")
	}
	if code := operated(t, "copy", "overwrite", dir+"/ToData/Photos", dir+"/Backup"); code != "" {
		t.Errorf("copy out of a link: %q, want it read as before", code)
	}
	if got := readOr(dir + "/Backup/Photos/a.jpg"); got != "a" {
		t.Errorf("the copy holds %q", got)
	}
}

// Inside the copied item's folder: a link that stays in it is followed, one written from / or
// leaving it is skipped and said; a copy keeps permission bits only.
func TestTheOwnersCopyFollowsLinksInTheItemsFolderOnly(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, map[string]string{dir + "/Data/Album/a.jpg": "a", dir + "/Data/beside.jpg": "b", dir + "/other.jpg": "o", dir + "/Backup/.keep": ""})
	for link, target := range map[string]string{"in": "../beside.jpg", "out": "../../other.jpg", "abs": dir + "/Data/beside.jpg"} {
		if err := os.Symlink(target, dir+"/Data/Album/"+link); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(dir+"/Data/Album/a.jpg", 0o755|os.ModeSetgid); err != nil {
		t.Fatal(err)
	}
	if code := operated(t, "copy", "overwrite", dir+"/Data/Album", dir+"/Backup"); code != "outside_roots" {
		t.Errorf("copy: %q, want the skipped links said", code)
	}
	if got := readOr(dir + "/Backup/Album/in"); got != "b" {
		t.Errorf("in: %q", got)
	}
	for _, name := range []string{"out", "abs"} {
		if _, err := os.Lstat(dir + "/Backup/Album/" + name); err == nil {
			t.Errorf("%s was copied", name)
		}
	}
	if info, err := os.Stat(dir + "/Backup/Album/a.jpg"); err != nil || info.Mode() != 0o755 {
		t.Errorf("a.jpg: %v %v, want its permission bits only", info.Mode(), err)
	}
}

// A move to another disk removes its source as the owner's delete does: never into a folder
// on another disk than the folder it is in; what is there stays.
func TestAMoveAcrossDisksDoesNotRemoveAnotherDisk(t *testing.T) {
	acrossDisks(t)
	dir := t.TempDir()
	writeFiles(t, map[string]string{dir + "/Photos/a.jpg": "a", dir + "/Photos/usb/keep.jpg": "k", dir + "/to/.keep": ""})
	disk, err := os.Stat(dir + "/Photos/usb")
	if err != nil {
		t.Fatal(err)
	}
	previous := file.OtherDevice
	file.OtherDevice = func(_, b os.FileInfo) bool { return os.SameFile(b, disk) }
	t.Cleanup(func() { file.OtherDevice = previous })

	if code := operated(t, "move", "overwrite", dir+"/Photos", dir+"/to"); code != "mount_point" {
		t.Errorf("move: %q, want mount_point", code)
	}
	if got := readOr(dir + "/Photos/usb/keep.jpg"); got != "k" {
		t.Errorf("the other disk lost keep.jpg: %q", got)
	}
	if got := readOr(dir + "/to/Photos/usb/keep.jpg"); got != "k" {
		t.Errorf("the copy holds %q", got)
	}
}

// The owner's progress is measured in the folder the copy writes in, links not followed.
func TestTheOwnersProgressIsMeasuredInItsFolder(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, map[string]string{dir + "/to/Album/a.jpg": "abc", dir + "/to/Album/b.jpg": "de", dir + "/big": "0123456789"})
	if err := os.Symlink(dir+"/big", dir+"/to/Album/link"); err != nil {
		t.Fatal(err)
	}
	link, _ := os.Lstat(dir + "/to/Album/link")
	if got, err := progressOf(model.FileOperate{To: dir + "/to"}, "/elsewhere/Album"); err != nil || got != 5+link.Size() {
		t.Errorf("progress: %d %v, want %d", got, err, 5+link.Size())
	}
	if err := os.Symlink("to", dir+"/link"); err != nil {
		t.Fatal(err)
	}
	if _, err := progressOf(model.FileOperate{To: dir + "/link"}, "/elsewhere/Album"); err == nil {
		t.Error("progress measured through a link")
	}
}

// [file] ManagementRoots: a link that leaves the roots is skipped, one inside is copied; the
// links of a root copied whole are followed inside it only. Unconfined, a link to the item's
// folder is followed as before.
func TestTheOwnersCopyKeepsLinksInsideTheRoots(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	data, secret := base+"/data", base+"/secret"
	writeFiles(t, map[string]string{data + "/Photos/a.jpg": "a", data + "/Backup/.keep": "", data + "/other.jpg": "o", secret + "/shadow": "s", base + "/outside": "x"})
	for link, target := range map[string]string{
		data + "/Photos/shadow": "../../secret/shadow", data + "/Photos/same": "a.jpg", data + "/Photos/beside": "../other.jpg",
		data + "/top": "../secret/shadow",
	} {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	if code := operated(t, "copy", "overwrite", data+"/Photos", base+"/unconfined"); code != "outside_roots" {
		t.Errorf("unconfined copy: %q", code)
	}
	if got := readOr(base + "/unconfined/Photos/beside"); got != "o" {
		t.Errorf("unconfined, a link in the item's folder: %q", got)
	}

	roots, err := fileroots.Open([]string{data})
	if err != nil {
		t.Fatal(err)
	}
	previous := fileroots.Default
	fileroots.Default = roots
	t.Cleanup(func() { fileroots.Default = previous })

	if code := operated(t, "copy", "overwrite", data+"/Photos", data+"/Backup"); code != "outside_roots" {
		t.Errorf("copy: %q, want the link out said", code)
	}
	for name, want := range map[string]string{"same": "a", "beside": "o"} {
		if got := readOr(data + "/Backup/Photos/" + name); got != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
	if _, err := os.Lstat(data + "/Backup/Photos/shadow"); err == nil {
		t.Error("a link out of the roots was copied")
	}
	if code := operated(t, "copy", "overwrite", data, base+"/whole"); code != "outside_roots" {
		t.Errorf("copy of the root: %q, want the link out said", code)
	}
	if _, err := os.Lstat(base + "/whole/data/top"); err == nil {
		t.Error("the root's link out of it was copied")
	}
	if got := readOr(base + "/whole/data/Photos/a.jpg"); got != "a" {
		t.Errorf("the root's copy: %q", got)
	}
}

// A move to another disk removes its source only once the copy is synced.
func TestAMoveAcrossDisksRemovesItsSourceAfterTheSync(t *testing.T) {
	acrossDisks(t)
	dir := t.TempDir()
	writeFiles(t, map[string]string{dir + "/Photos/a.jpg": "a", dir + "/to/.keep": ""})
	var sourceAtSync []bool
	previous := file.SyncFolder
	file.SyncFolder = func(*os.Root) error {
		_, err := os.Stat(dir + "/Photos/a.jpg")
		sourceAtSync = append(sourceAtSync, err == nil)
		return nil
	}
	t.Cleanup(func() { file.SyncFolder = previous })

	if code := operated(t, "move", "overwrite", dir+"/Photos", dir+"/to"); code != "" {
		t.Fatalf("move: %q", code)
	}
	if len(sourceAtSync) != 1 || !sourceAtSync[0] {
		t.Errorf("syncs %v, want one, the source still there", sourceAtSync)
	}
	if _, err := os.Stat(dir + "/Photos"); err == nil {
		t.Error("the source is still there")
	}
}

// A move with "skip" to another disk: what appears at the destination once it was looked at
// is copied over, and the source goes only once copied.
func TestAMoveAcrossDisksNeverSkipsWhatAppearsMeanwhile(t *testing.T) {
	acrossDisks(t)
	dir := t.TempDir()
	writeFiles(t, map[string]string{dir + "/Photos/a.jpg": "a", dir + "/to/.keep": ""})
	was := fileCopyIn
	fileCopyIn = func(ctx context.Context, from *os.Root, fromRel string, to *os.Root, toRel, style string) error {
		writeFiles(t, map[string]string{dir + "/to/Photos/a.jpg": "meanwhile"})
		return was(ctx, from, fromRel, to, toRel, style)
	}
	t.Cleanup(func() { fileCopyIn = was })

	if code := operated(t, "move", "skip", dir+"/Photos", dir+"/to"); code != "" {
		t.Fatalf("move: %q", code)
	}
	if got := readOr(dir + "/to/Photos/a.jpg"); got != "a" {
		t.Errorf("the destination holds %q, want the moved file", got)
	}
}
