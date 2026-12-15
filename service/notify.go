package service

import (
	"context"
	"encoding/json"
	json2 "encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/ReCasaOS/CasaOS/common"
	model2 "github.com/ReCasaOS/CasaOS/model"
	"github.com/ReCasaOS/CasaOS/model/notify"
	"github.com/ReCasaOS/CasaOS/service/model"
	"github.com/ReCasaOS/CasaOS/types"
	"go.uber.org/zap"
	"golang.org/x/sync/syncmap"

	socketio "github.com/googollee/go-socket.io"
	"github.com/gorilla/websocket"
	"gorm.io/gorm"
)

type NotifyServer interface {
	GetLog(id string) model.AppNotify
	AddLog(log model.AppNotify)
	UpdateLog(log model.AppNotify)
	UpdateLogByCustomID(log model.AppNotify)
	DelLog(id string)
	GetList(c int) (list []model.AppNotify)
	MarkRead(id string, state int)
	//	SendText(m model.AppNotify)
	//	SendUninstallAppBySocket(app notifyCommon.Application)

	SendFileOperateNotify(nowSend bool)
	//SendInstallAppBySocket(app notifyCommon.Application)
	SendNotify(name string, message map[string]interface{})
	SettingSystemTempData(message map[string]interface{})
	GetSystemTempMap() *syncmap.Map
}

type notifyServer struct {
	db            *gorm.DB
	SystemTempMap syncmap.Map //[string]interface{}
}

func (i *notifyServer) SettingSystemTempData(message map[string]interface{}) {
	for k, v := range message {
		i.SystemTempMap.Store(k, v)
		//i.SystemTempMap[k] = v
	}
}

func (i *notifyServer) SendNotify(name string, message map[string]interface{}) {
	msg := make(map[string]string)
	for k, v := range message {
		bt, _ := json.Marshal(v)
		msg[k] = string(bt)
	}
	response, err := MyService.MessageBus().PublishEventWithResponse(context.Background(), common.SERVICENAME, name, msg)
	if err != nil {
		logger.Error("failed to publish event to message bus", zap.Error(err), zap.Any("event", msg))
		return
	}
	if response.StatusCode() != http.StatusOK {
		logger.Error("failed to publish event to message bus", zap.String("status", response.Status()), zap.Any("response", response))
	}
	// SocketServer.BroadcastToRoom("/", "public", path, message)
}

// Send periodic broadcast messages
func (i *notifyServer) SendFileOperateNotify(nowSend bool) {
	for {
		list, queued := fileOperateTasks()
		if !queued && !nowSend {
			return
		}
		model := notify.NotifyModel{Data: []string{}}
		if queued {
			model.State = "NORMAL"
			model.Data = list
		}
		publishFileOperate(model)
		if nowSend {
			return
		}
		time.Sleep(time.Second * 3)
	}
}

// fileOperateTasks reports the copy and move tasks, takes the finished ones out of the queue and starts the next one when the running one is done.
func fileOperateTasks() (list []notify.File, queued bool) {
	FileQueueLock.Lock()
	defer FileQueueLock.Unlock()
	FileQueue.Range(func(k, v interface{}) bool {
		queued = true
		return false
	})
	if !queued {
		return nil, false
	}
	running := ""
	if len(OpStrArr) > 0 {
		running = OpStrArr[0]
	}
	list = []notify.File{}
	waiting := []string{}
	for _, v := range OpStrArr {
		tempItem, ok := FileQueue.Load(v)
		if !ok {
			continue
		}
		temp := tempItem.(model2.FileOperate)
		task := notify.File{}
		task.Id = v
		task.ProcessedSize = temp.ProcessedSize
		task.TotalSize = temp.TotalSize
		task.To = temp.To
		task.Type = temp.Type
		task.ItemsTotal = max(len(temp.Item), temp.Selected)
		for _, item := range temp.Item {
			if item.Finished {
				task.ItemsDone++
			}
		}
		if task.ProcessedSize == 0 {
			task.Status = "STARTING"
		} else {
			task.Status = "PROCESSING"
		}
		if temp.Finished { // its operation ended: what is already at the destination says nothing of that
			task.Finished = true
			task.Status = "FINISHED"
			task.Skipped = temp.Skipped
			if temp.Error != "" {
				task.Status = "FAILED"
				task.Error = temp.Error
			}
			FileQueue.Delete(v)
			list = append(list, task)
			continue
		}
		for _, v := range temp.Item {
			if v.Size != v.ProcessedSize {
				task.ProcessingPath = v.From
				break
			}
		}
		waiting = append(waiting, v)
		list = append(list, task)
	}
	OpStrArr = waiting
	if len(OpStrArr) > 0 && OpStrArr[0] != running {
		go ExecOpFile()
	}
	return list, true
}

func publishFileOperate(model notify.NotifyModel) {
	bt, _ := json.Marshal(model)
	msg := map[string]string{"file_operate": string(bt)}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	response, err := MyService.MessageBus().PublishEventWithResponse(ctx, common.SERVICENAME, "casaos:file:operate", msg)
	if err != nil {
		logger.Error("failed to publish event to message bus", zap.Error(err), zap.Any("event", msg))
		return
	}
	if response.StatusCode() != http.StatusOK {
		logger.Error("failed to publish event to message bus", zap.String("status", response.Status()), zap.Any("response", response))
	}
}

// func (i *notifyServer) SendInstallAppBySocket(app notifyCommon.Application) {
// 	SocketServer.BroadcastToRoom("/", "public", "app_install", app)
// }

// func (i *notifyServer) SendUninstallAppBySocket(app notifyCommon.Application) {
// 	SocketServer.BroadcastToRoom("/", "public", "app_uninstall", app)
// }

func (i *notifyServer) SSR() {
	server := socketio.NewServer(nil)
	fmt.Println(server)
}

func (i *notifyServer) GetList(c int) (list []model.AppNotify) {
	i.db.Where("class = ?", c).Where(i.db.Where("state = ?", types.NOTIFY_DYNAMICE).Or("state = ?", types.NOTIFY_UNREAD)).Find(&list)
	return
}

func (i *notifyServer) AddLog(log model.AppNotify) {
	i.db.Create(&log)
}

func (i *notifyServer) UpdateLog(log model.AppNotify) {
	i.db.Save(&log)
}

func (i *notifyServer) UpdateLogByCustomID(log model.AppNotify) {
	if len(log.CustomId) == 0 {
		return
	}
	i.db.Model(&model.AppNotify{}).Select("*").Where("custom_id = ? ", log.CustomId).Updates(log)
}

func (i *notifyServer) GetLog(id string) model.AppNotify {
	var log model.AppNotify
	i.db.Where("custom_id = ? ", id).First(&log)
	return log
}

func (i *notifyServer) MarkRead(id string, state int) {
	if id == "0" {
		i.db.Model(&model.AppNotify{}).Where("1 = ?", 1).Update("state", state)
		return
	}
	i.db.Model(&model.AppNotify{}).Where("id = ? ", id).Update("state", state)
}

func (i *notifyServer) DelLog(id string) {
	var log model.AppNotify
	i.db.Where("custom_id = ?", id).Delete(&log)
}

func SendMeg() {
	// for {
	// 	mt, message, err := ws.ReadMessage()
	// 	if err != nil {
	// 		break
	// 	}
	// 	notify := model.NotifyMssage{}
	// 	json2.Unmarshal(message, &notify)
	// 	if notify.Type == "read" {
	// 		service.MyService.Notify().MarkRead(notify.Data, types.NOTIFY_READ)
	// 	}
	// 	if notify.Type == "app" {
	//		go func(ws *websocket.Conn) {

	for {
		list := MyService.Notify().GetList(types.NOTIFY_APP)
		json, _ := json2.Marshal(list)

		if len(list) > 0 {
			var temp []*websocket.Conn
			for _, v := range WebSocketConns {

				err := v.WriteMessage(1, json)
				if err == nil {
					temp = append(temp, v)
				}
			}
			WebSocketConns = temp
			for _, v := range list {
				MyService.Notify().MarkRead(v.Id, types.NOTIFY_READ)
			}
		}

		if len(WebSocketConns) == 0 {
			SocketRun = false
		}
		time.Sleep(time.Second * 2)
	}
	// 	}(ws)
	// }
	//	}
}

// func (i notifyServer) SendText(m model.AppNotify) {
// 	list := []model.AppNotify{}
// 	list = append(list, m)
// 	json, _ := json2.Marshal(list)
// 	var temp []*websocket.Conn
// 	for _, v := range WebSocketConns {

// 		err := v.WriteMessage(1, json)
// 		if err == nil {
// 			temp = append(temp, v)
// 		}
// 	}
// 	WebSocketConns = temp

// 	if len(WebSocketConns) == 0 {
// 		SocketRun = false
// 	}

// }
func (i *notifyServer) GetSystemTempMap() *syncmap.Map {
	return &i.SystemTempMap
}

func NewNotifyService(db *gorm.DB) NotifyServer {
	return &notifyServer{db: db, SystemTempMap: syncmap.Map{}}
}
