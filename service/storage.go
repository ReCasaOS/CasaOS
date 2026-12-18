package service

import (
	"sync"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/ReCasaOS/CasaOS/pkg/utils/file"
	"github.com/ReCasaOS/CasaOS/pkg/utils/httper"
	"go.uber.org/zap"
)

type StorageService interface {
	MountStorage(mountPoint, fs string) error
	// MountSharedWithMe mounts the "Shared with me" of the Google Drive remote name, read only (CasaOS#372).
	MountSharedWithMe(mountPoint, name string) error
	UnmountStorage(mountPoint string) error
	GetStorages() (httper.MountList, error)
	CreateConfig(data map[string]string, name string, t string) error
	UpdateConfig(name string, parameters map[string]string) error
	CheckAndMountByName(name string) error
	CheckAndMountAll() error
	GetConfigByName(name string) (map[string]string, error)
	DeleteConfigByName(name string) error
	GetConfig() (httper.RemotesResult, error)
}

type storageStruct struct {
}

func (s *storageStruct) MountStorage(mountPoint, fs string) error {
	file.IsNotExistMkDir(mountPoint)
	return httper.Mount(mountPoint, fs)
}
func (s *storageStruct) MountSharedWithMe(mountPoint, name string) error {
	file.IsNotExistMkDir(mountPoint)
	return httper.MountSharedWithMe(mountPoint, name)
}
func (s *storageStruct) UnmountStorage(mountPoint string) error {
	err := httper.Unmount(mountPoint)
	if err == nil {
		if err := RemoveMountPoint(mountPoint); err != nil {
			logger.Info("the folder of an unmounted storage is kept", zap.Error(err), zap.String("path", mountPoint))
		}
		return nil
	}
	return err
}
func (s *storageStruct) GetStorages() (httper.MountList, error) {
	return httper.GetMountList()
}
func (s *storageStruct) CreateConfig(data map[string]string, name string, t string) error {
	return httper.CreateConfig(data, name, t)
}
func (s *storageStruct) UpdateConfig(name string, parameters map[string]string) error {
	return httper.UpdateConfig(name, parameters)
}

// SharedMountPointKey is the key of a Google Drive's remote that says where its "Shared with
// me" is mounted (CasaOS#372); absent or empty, it is not.
const SharedMountPointKey = "shared_mount_point"

// CloudSharedMu keeps the reads and changes of a "Shared with me" apart (show, hide, sign-in again,
// removal, start): a stale copy of the key would mount again, or forget, a view. CheckAndMountByName
// does not take it: its callers do.
var CloudSharedMu sync.Mutex

// SharedMountPointOf is where the "Shared with me" of the remote name is mounted when it is shown: the
// folder is always this one, so a key edited by hand in rclone.conf cannot point elsewhere.
func SharedMountPointOf(name string, remote map[string]string) string {
	if remote["type"] != "drive" || remote[SharedMountPointKey] != "/mnt/"+name+"_shared" {
		return ""
	}
	return remote[SharedMountPointKey]
}

// IsCloudMounted says whether something is mounted at mountPoint; an error when rclone does not answer.
func IsCloudMounted(mountPoint string) (bool, error) {
	storages, err := MyService.Storage().GetStorages()
	if err != nil {
		return false, err
	}
	for _, v := range storages.MountPoints {
		if v.MountPoint == mountPoint {
			return true, nil
		}
	}
	return false, nil
}

// mountSharedIfAsked mounts the "Shared with me" of the remote name when its section asks for it
// and nothing is mounted there yet.
func mountSharedIfAsked(name string, remote map[string]string, storages httper.MountList) error {
	sharedMountPoint := SharedMountPointOf(name, remote)
	if sharedMountPoint == "" {
		return nil
	}
	for _, v := range storages.MountPoints {
		if v.MountPoint == sharedMountPoint {
			return nil
		}
	}
	return MyService.Storage().MountSharedWithMe(sharedMountPoint, name)
}

func (s *storageStruct) CheckAndMountByName(name string) error {
	storages, _ := MyService.Storage().GetStorages()
	currentRemote, _ := httper.GetConfigByName(name)
	mountPoint := currentRemote["mount_point"]
	isMount := false
	for _, v := range storages.MountPoints {
		if v.MountPoint == mountPoint {
			isMount = true
			break
		}
	}
	if !isMount {
		if err := MyService.Storage().MountStorage(mountPoint, name+":"); err != nil {
			return err
		}
	}
	return mountSharedIfAsked(name, currentRemote, storages)
}
func (s *storageStruct) CheckAndMountAll() error {
	CloudSharedMu.Lock()
	defer CloudSharedMu.Unlock()
	storages, err := MyService.Storage().GetStorages()
	if err != nil {
		return err
	}
	logger.Info("when CheckAndMountAll storages", zap.Any("storages", storages))
	section, err := httper.GetAllConfigName()
	if err != nil {
		return err
	}
	logger.Info("when CheckAndMountAll section", zap.Any("section", section))
	for _, v := range section.Remotes {
		currentRemote, _ := httper.GetConfigByName(v)
		mountPoint := currentRemote["mount_point"]
		if len(mountPoint) == 0 {
			continue
		}
		isMount := false
		for _, v := range storages.MountPoints {
			if v.MountPoint == mountPoint {
				isMount = true
				break
			}
		}
		if !isMount {
			logger.Info("when CheckAndMountAll MountStorage", zap.String("mountPoint", mountPoint), zap.String("fs", v))
			err := MyService.Storage().MountStorage(mountPoint, v+":")
			if err != nil {
				logger.Error("when CheckAndMountAll then", zap.String("mountPoint", mountPoint), zap.String("fs", v), zap.Error(err))
			}
		}
		if err := mountSharedIfAsked(v, currentRemote, storages); err != nil {
			logger.Error("the \"Shared with me\" of a Google Drive was not mounted", zap.String("name", v), zap.Error(err))
		}
	}
	return nil
}

func (s *storageStruct) GetConfigByName(name string) (map[string]string, error) {
	return httper.GetConfigByName(name)
}
func (s *storageStruct) DeleteConfigByName(name string) error {
	return httper.DeleteConfigByName(name)
}
func (s *storageStruct) GetConfig() (httper.RemotesResult, error) {
	section, err := httper.GetAllConfigName()
	if err != nil {
		return httper.RemotesResult{}, err
	}
	return section, nil
}
func NewStorageService() StorageService {
	return &storageStruct{}
}
