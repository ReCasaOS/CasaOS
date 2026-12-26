//go:build linux

package service

import (
	"archive/tar"
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/ReCasaOS/CasaOS-Common/external"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/ReCasaOS/CasaOS/model"
	"github.com/ReCasaOS/CasaOS/pkg/fileaccess"
	"github.com/ReCasaOS/CasaOS/pkg/fileroots"
	ufile "github.com/ReCasaOS/CasaOS/pkg/utils/file"
)

const chosenUID, chosenGID = 4321, 8765

// chooseOwner sets the owner of Files' new files for the test.
func chooseOwner(t *testing.T) {
	t.Helper()
	logger.LogInitConsoleOnly()
	previous := ufile.OwnerFile
	ufile.OwnerFile = filepath.Join(t.TempDir(), "files-owner.json")
	t.Cleanup(func() { _ = ufile.SaveOwner(nil); ufile.OwnerFile = previous }) // the fixture's file, never the box's
	if err := ufile.SaveOwner(&ufile.Owner{UID: chosenUID, GID: chosenGID}); err != nil {
		t.Fatal(err)
	}
}

func copyTask(from, to string) model.FileOperate {
	return model.FileOperate{Type: "copy", Item: []model.FileItem{{From: from}}, To: to, Style: "overwrite"}
}

func needRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("chown needs root: run in a throwaway root container")
	}
}

func wantOwner(t *testing.T, name string, uid, gid uint32) {
	t.Helper()
	info, err := os.Lstat(name)
	if err != nil {
		t.Fatal(err)
	}
	if st := info.Sys().(*syscall.Stat_t); st.Uid != uid || st.Gid != gid {
		t.Errorf("%s is %d:%d, want %d:%d", name, st.Uid, st.Gid, uid, gid)
	}
}

// With an owner chosen, what an extraction makes and the archive a compression makes are that
// owner's, not the folder's.
func TestArchivesGiveTheChosenOwner(t *testing.T) {
	needRoot(t)
	chooseOwner(t)
	dir := t.TempDir()
	out := dir + "/out"
	if err := os.Mkdir(out, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(out, 1234, 2345); err != nil {
		t.Fatal(err)
	}
	writeTarGz(t, dir+"/a.tar.gz", []tarEntry{{name: "d/e/f.txt", typeflag: tar.TypeReg, body: "f"}, {name: "g/", typeflag: tar.TypeDir}})
	if _, err := extractInto(t, context.Background(), dir+"/a.tar.gz", out); err != nil {
		t.Fatal(err)
	}
	wantOwner(t, out, 1234, 2345)
	for _, p := range []string{"a", "a/d", "a/d/e", "a/d/e/f.txt", "a/g"} {
		wantOwner(t, filepath.Join(out, p), chosenUID, chosenGID)
	}

	writeFiles(t, map[string]string{dir + "/Photos/a.jpg": "a"})
	if err := (&compression{task: "t"}).run(context.Background(), nil, compressTask("zip", "Photos", out, dir+"/Photos")); err != nil {
		t.Fatal(err)
	}
	wantOwner(t, out+"/Photos.zip", chosenUID, chosenGID)
}

// Uploads and copies over a file give it the chosen owner like a new one; with none chosen it
// stays root's.
func TestAFileReplacedByAnUploadOrACopyGetsTheChosenOwner(t *testing.T) {
	needRoot(t)
	dir := t.TempDir()
	writeOperateFile(t, dir+"/old.txt", "old")
	writeOperateFile(t, dir+"/src/old.txt", "copied")
	uploads := NewFileUploadService()
	if err := uploads.UploadFile(nil, dir, 1, 3, 3, 1, 3, "n-3", "old.txt", "old.txt", uploadChunk(t, "new")); err != nil {
		t.Fatal(err)
	}
	wantOwner(t, dir+"/old.txt", 0, 0) // no owner chosen: as before

	chooseOwner(t)
	if err := uploads.UploadFile(nil, dir, 1, 3, 3, 1, 3, "o-3", "old.txt", "old.txt", uploadChunk(t, "new")); err != nil {
		t.Fatal(err)
	}
	wantOwner(t, dir+"/old.txt", chosenUID, chosenGID)
	if err := os.Chown(dir+"/old.txt", 0, 0); err != nil {
		t.Fatal(err)
	}
	runOperation(t, copyTask(dir+"/src/old.txt", dir))
	wantOwner(t, dir+"/old.txt", chosenUID, chosenGID)
	if b, _ := os.ReadFile(dir + "/old.txt"); string(b) != "copied" {
		t.Errorf("old.txt holds %q", b)
	}
}

// two folders an account may write, on one disk: a move between them is a copy, a move inside
// one a rename
func twoAccountFolders(t *testing.T) (base string) {
	t.Helper()
	base = accountFolders(t)
	if err := os.Mkdir(base+"/w2", 0o755); err != nil {
		t.Fatal(err)
	}
	folders := []external.Folder{{Path: base + "/w", Write: true}, {Path: base + "/w2", Write: true}}
	fileaccess.FoldersOf = func(string, string) []external.Folder { return folders }
	return base
}

func TestAMoveThatCopiesGetsTheChosenOwnerAndARenameKeepsItsOwner(t *testing.T) {
	needRoot(t)
	chooseOwner(t)
	base := twoAccountFolders(t)
	for _, p := range []string{"/w/Album/a.jpg", "/w/b.jpg"} {
		writeOperateFile(t, base+p, "x")
		if err := os.Chown(base+p, 1000, 1000); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(base+"/w/in", 0o755); err != nil {
		t.Fatal(err)
	}

	runOperation(t, accountTask("move", base+"/w/Album", base+"/w2"))
	wantOwner(t, base+"/w2/Album", chosenUID, chosenGID)
	wantOwner(t, base+"/w2/Album/a.jpg", chosenUID, chosenGID)
	if exists(base + "/w/Album") {
		t.Error("the moved folder is still in w")
	}

	runOperation(t, accountTask("move", base+"/w/b.jpg", base+"/w/in"))
	wantOwner(t, base+"/w/in/b.jpg", 1000, 1000) // a rename: the same file, its owner kept

	// the owner's move to another disk is a copy too
	acrossDisks(t)
	writeOperateFile(t, base+"/outside/Photos/c.jpg", "c")
	runOperation(t, move(base+"/outside/Photos", base+"/w"))
	wantOwner(t, base+"/w/Photos", chosenUID, chosenGID)
	wantOwner(t, base+"/w/Photos/c.jpg", chosenUID, chosenGID)
}

func TestAnAccountsUploadGetsTheChosenOwner(t *testing.T) {
	needRoot(t)
	chooseOwner(t)
	dir := t.TempDir()
	root, err := fileroots.OpenFolder(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	writeOperateFile(t, dir+"/old.txt", "old")
	uploads := NewFileUploadService()
	if err := uploads.UploadFileIn(nil, root, ".", dir, 1, 3, 3, 1, 3, "a-3", "Album/a.txt", "a.txt", uploadChunk(t, "new")); err != nil {
		t.Fatal(err)
	}
	if err := uploads.UploadFileIn(nil, root, ".", dir, 1, 3, 3, 1, 3, "o-3", "old.txt", "old.txt", uploadChunk(t, "new")); err != nil {
		t.Fatal(err)
	}
	wantOwner(t, dir, 0, 0)
	for _, p := range []string{"Album", "Album/a.txt", "old.txt"} {
		wantOwner(t, filepath.Join(dir, p), chosenUID, chosenGID)
	}
}

// A disk that keeps no owners refuses the chown: the write is done all the same. Not root, a
// chown to another uid is refused just so.
func TestARefusedChownNeverFailsTheWrite(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may chown: run as another user")
	}
	chooseOwner(t)
	me := uint32(os.Getuid())
	dir := t.TempDir()
	writeOperateFile(t, dir+"/old.txt", "old")
	uploads := NewFileUploadService()
	if err := uploads.UploadFile(nil, dir, 1, 3, 3, 1, 3, "a-3", "Album/a.txt", "a.txt", uploadChunk(t, "new")); err != nil {
		t.Fatal(err)
	}
	if err := uploads.UploadFile(nil, dir, 1, 3, 3, 1, 3, "o-3", "old.txt", "old.txt", uploadChunk(t, "new")); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(dir + "/old.txt"); string(b) != "new" {
		t.Errorf("old.txt holds %q", b)
	}
	writeOperateFile(t, dir+"/src/Photos/b.jpg", "b")
	runOperation(t, copyTask(dir+"/src/Photos", dir))
	if _, code := taskOutcome(t.Name()); code != "" {
		t.Errorf("the copy failed: %s", code)
	}
	writeTarGz(t, dir+"/a.tar.gz", []tarEntry{{name: "d/f.txt", typeflag: tar.TypeReg, body: "f"}})
	if _, err := extractInto(t, context.Background(), dir+"/a.tar.gz", dir); err != nil {
		t.Fatal(err)
	}
	if err := (&compression{task: "t"}).run(context.Background(), nil, compressTask("zip", "Photos", dir, dir+"/Photos")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"Album/a.txt", "old.txt", "Photos/b.jpg", "a/d/f.txt", "Photos.zip"} {
		wantOwner(t, filepath.Join(dir, p), me, uint32(os.Getgid()))
	}
}
