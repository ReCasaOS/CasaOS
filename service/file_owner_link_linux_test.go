//go:build linux

package service

import (
	"context"
	"os"
	"syscall"
	"testing"

	model2 "github.com/ReCasaOS/CasaOS/service/model"
)

type noConnections struct{ ConnectionsService }

func (noConnections) GetConnectionsList() []model2.ConnectionsDBModel { return nil }

// The owner's extract, compress and delete do not go through a link that is not declared
// ([file] TrustedLinks): refused as link_in_path, nothing made or removed where it points.
func TestTheOwnersWritesRefuseALinkInThePath(t *testing.T) {
	previous := MyService
	MyService = &store{connections: noConnections{}} // the owner's delete looks for mounted shares
	t.Cleanup(func() { MyService = previous })
	dir := t.TempDir()
	elsewhere := dir + "/elsewhere"
	writeFiles(t, map[string]string{dir + "/Photos/a.jpg": "a", elsewhere + "/keep/b.txt": "b"})
	writeZip(t, dir+"/Photos.zip", []zipEntry{{name: "a.txt", body: "a"}})
	if err := os.Symlink(elsewhere, dir+"/link"); err != nil {
		t.Fatal(err)
	}

	before, err := os.Stat(elsewhere + "/keep")
	if err != nil {
		t.Fatal(err)
	}
	_, err = extractInto(t, context.Background(), dir+"/Photos.zip", dir+"/link")
	if code := failureCode("extract", err); code != "link_in_path" {
		t.Errorf("extract through a link: %v (%s), want link_in_path", err, code)
	}
	err = (&compression{task: "t"}).run(context.Background(), nil, compressTask("zip", "Photos", dir+"/link/keep", dir+"/Photos"))
	if code := failureCode("compress", err); code != "link_in_path" {
		t.Errorf("compress through a link: %v (%s), want link_in_path", err, code)
	}
	err = deleteOne(context.Background(), nil, dir+"/link/keep")
	if code := failureCode("delete", err); code != "link_in_path" {
		t.Errorf("delete through a link: %v (%s), want link_in_path", err, code)
	}
	if got := entries(t, elsewhere); len(got) != 2 || got[0] != "keep" || got[1] != "keep/b.txt" {
		t.Errorf("the link's target changed: %v", got)
	}
	if after, err := os.Stat(elsewhere + "/keep"); err != nil || after.Mode() != before.Mode() || !after.ModTime().Equal(before.ModTime()) ||
		after.Sys().(*syscall.Stat_t).Uid != before.Sys().(*syscall.Stat_t).Uid || after.Sys().(*syscall.Stat_t).Gid != before.Sys().(*syscall.Stat_t).Gid {
		t.Errorf("the link's target folder changed owner, mode or time: %v", err)
	}

	// the link itself is deleted as a link, its target kept
	if err := deleteOne(context.Background(), nil, dir+"/link"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(dir + "/link"); !os.IsNotExist(err) {
		t.Errorf("the link is still there: %v", err)
	}
	if _, err := os.Stat(elsewhere + "/keep/b.txt"); err != nil {
		t.Errorf("the link's target lost b.txt: %v", err)
	}
}
