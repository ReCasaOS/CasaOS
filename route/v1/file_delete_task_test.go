//go:build linux

package v1

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ReCasaOS/CasaOS-Common/utils/common_err"
	"github.com/ReCasaOS/CasaOS/model"
	"github.com/ReCasaOS/CasaOS/service"
)

// waitTask waits for the queued task id to end, and gives it as it ended; then it takes it out
// of the queue, as the notifier does, so the next task can start.
func waitTask(t *testing.T, id string) model.FileOperate {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		service.FileQueueLock.Lock()
		task, ok := service.FileQueue.Load(id)
		if ok && task.(model.FileOperate).Finished {
			service.FileQueue.Delete(id)
			service.OpStrArr = nil
			service.FileQueueLock.Unlock()
			return task.(model.FileOperate)
		}
		service.FileQueueLock.Unlock()
	}
	t.Fatal("the task did not end")
	return model.FileOperate{}
}

func queuedID(t *testing.T, body []byte) string {
	t.Helper()
	var res struct {
		Success int    `json:"success"`
		Data    string `json:"data"`
	}
	if err := json.Unmarshal(body, &res); err != nil || res.Success != common_err.SUCCESS || res.Data == "" {
		t.Fatalf("answer %s, want a task id", body)
	}
	return res.Data
}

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
