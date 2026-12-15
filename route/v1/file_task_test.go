//go:build linux

package v1

import (
	"encoding/json"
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
