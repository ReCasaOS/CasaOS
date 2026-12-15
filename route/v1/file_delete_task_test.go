//go:build linux

package v1

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/ReCasaOS/CasaOS-Common/utils/common_err"
	"github.com/ReCasaOS/CasaOS/model"
)

// A delete for good asked as a task runs in the queue, item by item (CasaOS#335).
func TestADeleteAsATaskRunsInTheQueue(t *testing.T) {
	data := accountBox(t)
	useFakeFileService(t)
	for _, p := range []string{"Kids/a/b/c.txt", "Kids/d.txt"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(data, p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(data, p), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	rec := callAs(t, "1", DeleteFile, http.MethodDelete, "/v1/batch?as_task=true", []string{data + "/Kids/a", data + "/Kids/d.txt"})
	task := waitTask(t, queuedID(t, rec.Body.Bytes()))

	if task.Type != "delete" || task.To != data+"/Kids" || task.Error != "" || !task.Item[0].Finished || !task.Item[1].Finished {
		t.Errorf("the task ended as %+v", task)
	}
	for _, p := range []string{"Kids/a", "Kids/d.txt"} {
		if _, err := os.Lstat(filepath.Join(data, p)); err == nil {
			t.Errorf("%s is still there", p)
		}
	}
	// the link in Kids leads to Other: removed as a link, Other untouched
	rec = callAs(t, "1", DeleteFile, http.MethodDelete, "/v1/batch?as_task=true", []string{data + "/Kids/out"})
	waitTask(t, queuedID(t, rec.Body.Bytes()))
	if _, err := os.Stat(data + "/Other/o.txt"); err != nil {
		t.Errorf("deleting the link reached Other: %v", err)
	}
	// already gone is deleted
	rec = callAs(t, "1", DeleteFile, http.MethodDelete, "/v1/batch?as_task=true", []string{data + "/Kids/gone"})
	if task := waitTask(t, queuedID(t, rec.Body.Bytes())); task.Error != "" || !task.Item[0].Finished {
		t.Errorf("deleting what is gone ended as %+v", task)
	}
	// a path that is not absolute is refused before anything is queued (here by the managed roots first)
	for _, p := range []string{"", "Kids", "/"} {
		rec = callAs(t, "1", DeleteFile, http.MethodDelete, "/v1/batch?as_task=true", []string{p})
		if resultCode(t, rec) == common_err.SUCCESS {
			t.Errorf("deleting %q: %s", p, rec.Body.String())
		}
	}
}

// An account's delete as a task stays in the folders it may write, checked when asked and again when it runs.
func TestAnAccountsDeleteAsATaskStaysInItsFolders(t *testing.T) {
	data := accountBox(t)
	useFakeFileService(t)

	if rec := callAs(t, "4", DeleteFile, http.MethodDelete, "/v1/batch?as_task=true", []string{data + "/Media/a.txt"}); rec.Code != http.StatusForbidden {
		t.Errorf("a delete in Media, which it only reads: %d %s, want 403", rec.Code, rec.Body.String())
	}
	rec := callAs(t, "4", DeleteFile, http.MethodDelete, "/v1/batch?as_task=true", []string{data + "/Kids/k.txt"})
	task := waitTask(t, queuedID(t, rec.Body.Bytes()))
	if task.Account != "4" || task.Error != "" {
		t.Errorf("the task ended as %+v", task)
	}
	if _, err := os.Lstat(data + "/Kids/k.txt"); err == nil {
		t.Error("k.txt is still there")
	}
}

// The copy and move route queues only copies and moves: a delete has its own checks.
func TestTheCopyRouteQueuesOnlyCopiesAndMoves(t *testing.T) {
	useFakeFileService(t)
	root := t.TempDir()
	rec := postOperate(t, model.FileOperate{Type: "delete", To: root, Item: []model.FileItem{{From: root + "/x"}}})
	if got := resultCode(t, rec); got != common_err.INVALID_PARAMS {
		t.Errorf("answer %d, want %d", got, common_err.INVALID_PARAMS)
	}
}
