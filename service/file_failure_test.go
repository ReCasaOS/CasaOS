package service

import (
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ReCasaOS/CasaOS/model"
	"github.com/ReCasaOS/CasaOS/pkg/utils/file"
)

// A failed task tells the dashboard a short code, never the error's text (CasaOS#335).
func TestAFailedTaskIsToldByAShortCode(t *testing.T) {
	wrapped := func(err error) error {
		return fmt.Errorf("copying /DATA/secret/a: %w", &os.PathError{Op: "write", Path: "/DATA/secret/a", Err: err})
	}
	for _, c := range []struct {
		err  error
		want string
	}{
		{wrapped(syscall.ENOSPC), "no_space"},
		{wrapped(syscall.EDQUOT), "no_space"},
		{wrapped(syscall.EACCES), "permission_denied"},
		{wrapped(syscall.EPERM), "permission_denied"},
		{wrapped(syscall.EROFS), "permission_denied"},
		{wrapped(syscall.ENOENT), "not_found"},
		{fmt.Errorf("x: %w", errSamePath), "same_path"},
		{fmt.Errorf("x: %w", file.ErrHoldsMountPoint), "mount_point"},
		{fmt.Errorf("/DATA/backups/02/latest: %w", file.ErrLinkBroken), "broken_link"},
		{wrapped(syscall.EIO), "io_error"}, // the disk itself (CasaOS#364)
		{wrapped(syscall.ENOTEMPTY), "move_failed"},
	} {
		if got := failureCode("move", c.err); got != c.want {
			t.Errorf("failureCode(%v) = %q, want %q", c.err, got, c.want)
		}
	}
}

// The event says how many of the task's items are done (CasaOS#335).
func TestTheNotifierCountsTheItemsOfATask(t *testing.T) {
	events := useMessageBus(t, true)
	useFileQueue(t, []string{"running"}, map[string]model.FileOperate{
		"running": {Type: "copy", TotalSize: 30, ProcessedSize: 10, Item: []model.FileItem{
			{From: "/DATA/a", Size: 10, ProcessedSize: 10, Finished: true}, {From: "/DATA/b", Size: 10}, {From: "/DATA/c", Size: 10},
		}},
	})

	NewNotifyService(nil).SendFileOperateNotify(true)

	select {
	case event := <-events:
		if !strings.Contains(event, `\"items_done\":1`) || !strings.Contains(event, `\"items_total\":3`) {
			t.Errorf("published %s, want 1 of 3 items done", event)
		}
	case <-time.After(5 * time.Second):
		t.Error("nothing was published")
	}
}

// An item is counted done when its operation ends well, not only when the progress poll sees it;
// an account's task that cannot run still counts its items.
func TestTheItemsOfAnEndedTaskAreCounted(t *testing.T) {
	useMessageBus(t, false) // a runtime folder with no account
	root := t.TempDir()
	writeOperateFile(t, root+"/a.txt", "a")
	to := t.TempDir()

	runOperation(t, model.FileOperate{Type: "copy", Style: "overwrite", To: to, Item: []model.FileItem{{From: root + "/a.txt", Size: 1}, {From: root + "/gone.txt", Size: 1}}})
	task, _ := FileQueue.Load(t.Name())
	items := task.(model.FileOperate).Item
	if !items[0].Finished || items[0].ProcessedSize != 1 || items[1].Finished || task.(model.FileOperate).ProcessedSize != 1 {
		t.Errorf("items ended as %+v, want the first done only", items)
	}

	runOperation(t, model.FileOperate{Type: "copy", Style: "overwrite", To: to, Account: "99", Item: []model.FileItem{{From: root + "/a.txt"}, {From: root + "/b.txt"}}})
	task, _ = FileQueue.Load(t.Name())
	if got := task.(model.FileOperate); len(got.Item) != 0 || got.Selected != 2 || got.Error == "" {
		t.Errorf("the account's task ended as %+v, want no item run, 2 selected and an error", got)
	}
}
