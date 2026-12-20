package v1

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/ReCasaOS/CasaOS/pkg/utils/httper"
	"github.com/ReCasaOS/CasaOS/service"
)

func (s *cloudStorage) MountSharedWithMe(mountPoint, name string) error {
	if s.refuse {
		return errors.New("rclone refused")
	}
	s.mounted = append(s.mounted, mountPoint+"="+httper.SharedWithMe(name))
	return nil
}

func (s *cloudStorage) UpdateConfig(name string, parameters map[string]string) error {
	if s.remotes[name] == nil || s.noupdate {
		return errors.New("no such remote")
	}
	for k, v := range parameters {
		s.remotes[name][k] = v
	}
	return nil
}

func (s *cloudStorage) UnmountStorage(mountPoint string) error {
	if s.busy || mountPoint == s.busyAt {
		return errors.New("device or resource busy")
	}
	s.unmounted = append(s.unmounted, mountPoint)
	var kept []string
	for _, m := range s.mounted {
		if !strings.HasPrefix(m, mountPoint+"=") {
			kept = append(kept, m)
		}
	}
	s.mounted = kept
	return nil
}

// what is mounted: the mounts made, as rclone lists them (a remote changed on the fly under another name)
func (s *cloudStorage) GetStorages() (httper.MountList, error) {
	var list httper.MountList
	if s.nolist {
		return list, errors.New("rclone does not answer")
	}
	for _, m := range s.mounted {
		mountPoint, fs, ok := strings.Cut(m, "=")
		if !ok {
			continue
		}
		fs = strings.TrimSuffix(fs, ":")
		if name, _, shared := strings.Cut(fs, ","); shared {
			fs = name + "{x7Ab9}"
		}
		list.MountPoints = append(list.MountPoints, httper.MountPoints{MountPoint: mountPoint, Fs: fs})
	}
	return list, nil
}

const driveName = "jane.doe_google_drive_1764500000"

// a Google Drive added the way the dashboard adds it
func addedDrive(t *testing.T) *cloudStorage {
	t.Helper()
	storage, _ := cloudBox(t)
	if rec := call(t, PostCloudDrive, http.MethodPost, "/v1/cloud", map[string]any{"backend": "drive", "token": goodToken}); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	return storage
}

func TestTheSharedWithMeOfAGoogleDriveIsMountedReadOnlyFromTheSameRemote(t *testing.T) {
	storage := addedDrive(t)
	rec := call(t, PutCloudShared, http.MethodPut, "/v1/cloud/shared", map[string]any{"mount_point": "/mnt/" + driveName, "shown": true})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"mount_point":"/mnt/`+driveName+`_shared"`) {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	// one remote, one token: the view is the same remote with shared_with_me
	if len(storage.remotes) != 1 || storage.remotes[driveName]["shared_mount_point"] != "/mnt/"+driveName+"_shared" || storage.remotes[driveName]["token"] != goodToken {
		t.Fatalf("%+v", storage.remotes)
	}
	if got := storage.mounted[len(storage.mounted)-1]; got != "/mnt/"+driveName+"_shared="+driveName+",shared_with_me:" {
		t.Fatalf("%v", storage.mounted)
	}

	// listed under the drive's account, marked as the shared view
	rec = call(t, ListStorages, http.MethodGet, "/v1/cloud", nil)
	var listed struct {
		Data []httper.MountPoint `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listed); err != nil || len(listed.Data) != 2 {
		t.Fatalf("%v %s", err, rec.Body.String())
	}
	for _, m := range listed.Data {
		if m.Name != "jane.doe@gmail.com" || m.Backend != "drive" || m.Shared != strings.HasSuffix(m.MountPoint, "_shared") {
			t.Fatalf("%+v", listed.Data)
		}
	}

	// shown again: mounted again if it is not, nothing else changes
	rec = call(t, PutCloudShared, http.MethodPut, "/v1/cloud/shared", map[string]any{"mount_point": "/mnt/" + driveName, "shown": true})
	if rec.Code != http.StatusOK || storage.mounted[len(storage.mounted)-1] != "again:"+driveName {
		t.Fatalf("%d %s %v", rec.Code, rec.Body.String(), storage.mounted)
	}

	// hidden: unmounted, and the remote no longer asks for it
	rec = call(t, PutCloudShared, http.MethodPut, "/v1/cloud/shared", map[string]any{"mount_point": "/mnt/" + driveName, "shown": false})
	if rec.Code != http.StatusOK || strings.Join(storage.unmounted, ",") != "/mnt/"+driveName+"_shared" || storage.remotes[driveName]["shared_mount_point"] != "" {
		t.Fatalf("%d %s %v %+v", rec.Code, rec.Body.String(), storage.unmounted, storage.remotes)
	}
}

func TestOnlyAGoogleDriveOfFilesHasASharedWithMe(t *testing.T) {
	storage := addedDrive(t)
	storage.remotes["jane_dropbox_1"] = map[string]string{"type": "dropbox", "mount_point": "/mnt/jane_dropbox_1"}
	storage.remotes["moved"] = map[string]string{"type": "drive", "mount_point": "/mnt/elsewhere"}
	for _, mountPoint := range []string{"/mnt/jane_dropbox_1", "/mnt/nobody", "/mnt/moved", "/mnt/../etc", "/mnt/a/b", "/etc", "", "/mnt/" + driveName + "/"} {
		rec := call(t, PutCloudShared, http.MethodPut, "/v1/cloud/shared", map[string]any{"mount_point": mountPoint, "shown": true})
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%q: %d %s", mountPoint, rec.Code, rec.Body.String())
		}
	}
	if len(storage.mounted) != 1 || storage.remotes[driveName]["shared_mount_point"] != "" {
		t.Fatalf("%v %+v", storage.mounted, storage.remotes)
	}
}

func TestASharedWithMeThatDoesNotMountIsNotKept(t *testing.T) {
	storage := addedDrive(t)
	storage.refuse = true
	rec := call(t, PutCloudShared, http.MethodPut, "/v1/cloud/shared", map[string]any{"mount_point": "/mnt/" + driveName, "shown": true})
	if rec.Code != http.StatusInternalServerError || storage.remotes[driveName]["shared_mount_point"] != "" {
		t.Fatalf("%d %s %+v", rec.Code, rec.Body.String(), storage.remotes)
	}
}

func TestAFolderInUseIsNotTakenForSharedWithMe(t *testing.T) {
	storage := addedDrive(t)
	storage.mounted = append(storage.mounted, "/mnt/"+driveName+"_shared=other:")
	rec := call(t, PutCloudShared, http.MethodPut, "/v1/cloud/shared", map[string]any{"mount_point": "/mnt/" + driveName, "shown": true})
	if rec.Code != http.StatusBadRequest || storage.remotes[driveName]["shared_mount_point"] != "" {
		t.Fatalf("%d %s %+v", rec.Code, rec.Body.String(), storage.remotes)
	}
}

func TestADriveTakenAwayTakesItsSharedWithMe(t *testing.T) {
	storage := addedDrive(t)
	if rec := call(t, PutCloudShared, http.MethodPut, "/v1/cloud/shared", map[string]any{"mount_point": "/mnt/" + driveName, "shown": true}); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	rec := call(t, UmountStorage, http.MethodDelete, "/v1/cloud", map[string]any{"mount_point": "/mnt/" + driveName})
	if rec.Code != http.StatusOK || strings.Join(storage.unmounted, ",") != "/mnt/"+driveName+"_shared,/mnt/"+driveName || len(storage.remotes) != 0 {
		t.Fatalf("%d %s %v %+v", rec.Code, rec.Body.String(), storage.unmounted, storage.remotes)
	}
}

func TestASignInAgainKeepsTheSharedWithMeShown(t *testing.T) {
	storage := addedDrive(t)
	if rec := call(t, PutCloudShared, http.MethodPut, "/v1/cloud/shared", map[string]any{"mount_point": "/mnt/" + driveName, "shown": true}); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	newer := `{"access_token":"good","refresh_token":"r2","expiry":"2026-12-01T12:00:00Z"}`
	rec := call(t, PostCloudDrive, http.MethodPost, "/v1/cloud", map[string]any{"backend": "drive", "token": newer})
	if rec.Code != http.StatusOK || storage.remotes[driveName]["token"] != newer || storage.remotes[driveName][service.SharedMountPointKey] != "/mnt/"+driveName+"_shared" {
		t.Fatalf("%d %s %+v", rec.Code, rec.Body.String(), storage.remotes)
	}
}

// a file open in "Shared with me": it stays mounted, so the drive keeps it, known and to hide again
func TestASharedWithMeInUseIsNeitherForgottenNorLeftBehind(t *testing.T) {
	storage := addedDrive(t)
	if rec := call(t, PutCloudShared, http.MethodPut, "/v1/cloud/shared", map[string]any{"mount_point": "/mnt/" + driveName, "shown": true}); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	storage.busy = true
	rec := call(t, PutCloudShared, http.MethodPut, "/v1/cloud/shared", map[string]any{"mount_point": "/mnt/" + driveName, "shown": false})
	if rec.Code != http.StatusInternalServerError || storage.remotes[driveName]["shared_mount_point"] != "/mnt/"+driveName+"_shared" {
		t.Fatalf("hide: %d %s %+v", rec.Code, rec.Body.String(), storage.remotes)
	}
	rec = call(t, UmountStorage, http.MethodDelete, "/v1/cloud", map[string]any{"mount_point": "/mnt/" + driveName})
	if rec.Code == http.StatusOK || storage.remotes[driveName] == nil {
		t.Fatalf("delete: %d %s %+v", rec.Code, rec.Body.String(), storage.remotes)
	}
}

// ejected by itself, the "Shared with me" would come back at the next start: it is hidden instead
func TestASharedWithMeIsNotEjectedLikeADrive(t *testing.T) {
	storage := addedDrive(t)
	if rec := call(t, PutCloudShared, http.MethodPut, "/v1/cloud/shared", map[string]any{"mount_point": "/mnt/" + driveName, "shown": true}); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	rec := call(t, UmountStorage, http.MethodDelete, "/v1/cloud", map[string]any{"mount_point": "/mnt/" + driveName + "_shared"})
	if rec.Code == http.StatusOK || len(storage.unmounted) != 0 || storage.remotes[driveName] == nil {
		t.Fatalf("%d %s %v %+v", rec.Code, rec.Body.String(), storage.unmounted, storage.remotes)
	}
}

// a view that fails to hide, while rclone does not list its mounts, is not forgotten: it may still be mounted
func TestASharedWithMeIsNotForgottenWhenItsMountIsNotKnown(t *testing.T) {
	storage := addedDrive(t)
	if rec := call(t, PutCloudShared, http.MethodPut, "/v1/cloud/shared", map[string]any{"mount_point": "/mnt/" + driveName, "shown": true}); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	storage.busy, storage.nolist = true, true
	rec := call(t, PutCloudShared, http.MethodPut, "/v1/cloud/shared", map[string]any{"mount_point": "/mnt/" + driveName, "shown": false})
	if rec.Code != http.StatusInternalServerError || storage.remotes[driveName]["shared_mount_point"] != "/mnt/"+driveName+"_shared" {
		t.Fatalf("%d %s %+v", rec.Code, rec.Body.String(), storage.remotes)
	}
}

// a view that mounted but could not be saved is not left mounted, unknown to the list and the next start
func TestASharedWithMeThatIsNotSavedIsNotLeftMounted(t *testing.T) {
	storage := addedDrive(t)
	storage.noupdate = true
	rec := call(t, PutCloudShared, http.MethodPut, "/v1/cloud/shared", map[string]any{"mount_point": "/mnt/" + driveName, "shown": true})
	if rec.Code != http.StatusInternalServerError || strings.Join(storage.unmounted, ",") != "/mnt/"+driveName+"_shared" || storage.remotes[driveName]["shared_mount_point"] != "" {
		t.Fatalf("%d %s %v %+v", rec.Code, rec.Body.String(), storage.unmounted, storage.remotes)
	}
}

// the drive in use stays, and so does its view: it is mounted again after it was taken down first
func TestADriveInUseKeepsItsSharedWithMe(t *testing.T) {
	storage := addedDrive(t)
	if rec := call(t, PutCloudShared, http.MethodPut, "/v1/cloud/shared", map[string]any{"mount_point": "/mnt/" + driveName, "shown": true}); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	storage.busyAt = "/mnt/" + driveName
	rec := call(t, UmountStorage, http.MethodDelete, "/v1/cloud", map[string]any{"mount_point": "/mnt/" + driveName})
	if rec.Code == http.StatusOK || storage.remotes[driveName] == nil ||
		storage.mounted[len(storage.mounted)-1] != "/mnt/"+driveName+"_shared="+driveName+",shared_with_me:" {
		t.Fatalf("%d %s %v %+v", rec.Code, rec.Body.String(), storage.mounted, storage.remotes)
	}
}

// remotes that cannot be read do not say which folder is a view, nor whether the drive has one: nothing is ejected
func TestNothingIsEjectedWhenTheRemotesCannotBeRead(t *testing.T) {
	storage := addedDrive(t)
	if rec := call(t, PutCloudShared, http.MethodPut, "/v1/cloud/shared", map[string]any{"mount_point": "/mnt/" + driveName, "shown": true}); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	storage.noread = true
	for _, mountPoint := range []string{"/mnt/" + driveName, "/mnt/" + driveName + "_shared"} {
		rec := call(t, UmountStorage, http.MethodDelete, "/v1/cloud", map[string]any{"mount_point": mountPoint})
		if rec.Code == http.StatusOK || len(storage.unmounted) != 0 || storage.remotes[driveName] == nil {
			t.Fatalf("%s: %d %s %v", mountPoint, rec.Code, rec.Body.String(), storage.unmounted)
		}
	}
}

// a show that could neither save nor undo leaves the view mounted without its key: hide takes it down
func TestHideTakesDownAViewLeftMountedWithoutItsKey(t *testing.T) {
	storage := addedDrive(t)
	storage.noupdate, storage.busy = true, true
	if rec := call(t, PutCloudShared, http.MethodPut, "/v1/cloud/shared", map[string]any{"mount_point": "/mnt/" + driveName, "shown": true}); rec.Code != http.StatusInternalServerError {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	storage.noupdate, storage.busy = false, false
	rec := call(t, PutCloudShared, http.MethodPut, "/v1/cloud/shared", map[string]any{"mount_point": "/mnt/" + driveName, "shown": false})
	if rec.Code != http.StatusOK || strings.Join(storage.unmounted, ",") != "/mnt/"+driveName+"_shared" {
		t.Fatalf("%d %s %v", rec.Code, rec.Body.String(), storage.unmounted)
	}
	// another remote's folder of that name is not taken down
	storage.mounted = append(storage.mounted, "/mnt/"+driveName+"_shared=other:")
	if rec := call(t, PutCloudShared, http.MethodPut, "/v1/cloud/shared", map[string]any{"mount_point": "/mnt/" + driveName, "shown": false}); rec.Code != http.StatusOK || len(storage.unmounted) != 1 {
		t.Fatalf("%d %s %v", rec.Code, rec.Body.String(), storage.unmounted)
	}
}

// a drive in use whose view cannot be mounted again says so
func TestARefusedRemovalSaysTheViewWasNotMountedAgain(t *testing.T) {
	storage := addedDrive(t)
	if rec := call(t, PutCloudShared, http.MethodPut, "/v1/cloud/shared", map[string]any{"mount_point": "/mnt/" + driveName, "shown": true}); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	storage.busyAt, storage.refuse = "/mnt/"+driveName, true
	rec := call(t, UmountStorage, http.MethodDelete, "/v1/cloud", map[string]any{"mount_point": "/mnt/" + driveName})
	if rec.Code == http.StatusOK || !strings.Contains(rec.Body.String(), "show it again") || storage.remotes[driveName] == nil {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
}

// a view left mounted without its key goes with its drive; an unknown mount list stops both hide and removal
func TestAViewLeftWithoutItsKeyGoesWithItsDrive(t *testing.T) {
	storage := addedDrive(t)
	storage.noupdate, storage.busy = true, true
	if rec := call(t, PutCloudShared, http.MethodPut, "/v1/cloud/shared", map[string]any{"mount_point": "/mnt/" + driveName, "shown": true}); rec.Code != http.StatusInternalServerError {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	storage.noupdate, storage.busy, storage.nolist = false, false, true
	if rec := call(t, PutCloudShared, http.MethodPut, "/v1/cloud/shared", map[string]any{"mount_point": "/mnt/" + driveName, "shown": false}); rec.Code == http.StatusOK {
		t.Fatalf("hide with no list: %d %s", rec.Code, rec.Body.String())
	}
	if rec := call(t, UmountStorage, http.MethodDelete, "/v1/cloud", map[string]any{"mount_point": "/mnt/" + driveName}); rec.Code == http.StatusOK || len(storage.unmounted) != 0 {
		t.Fatalf("delete with no list: %d %s %v", rec.Code, rec.Body.String(), storage.unmounted)
	}
	storage.nolist = false
	rec := call(t, UmountStorage, http.MethodDelete, "/v1/cloud", map[string]any{"mount_point": "/mnt/" + driveName})
	if rec.Code != http.StatusOK || strings.Join(storage.unmounted, ",") != "/mnt/"+driveName+"_shared,/mnt/"+driveName || len(storage.remotes) != 0 {
		t.Fatalf("%d %s %v %+v", rec.Code, rec.Body.String(), storage.unmounted, storage.remotes)
	}
}

// shown again, a view left mounted without its key gets its key back: it is not refused as another's folder, nor mounted twice
func TestShowTakesBackAViewLeftMountedWithoutItsKey(t *testing.T) {
	storage := addedDrive(t)
	storage.noupdate, storage.busy = true, true
	if rec := call(t, PutCloudShared, http.MethodPut, "/v1/cloud/shared", map[string]any{"mount_point": "/mnt/" + driveName, "shown": true}); rec.Code != http.StatusInternalServerError {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	storage.noupdate, storage.busy = false, false
	before := len(storage.mounted)
	rec := call(t, PutCloudShared, http.MethodPut, "/v1/cloud/shared", map[string]any{"mount_point": "/mnt/" + driveName, "shown": true})
	if rec.Code != http.StatusOK || len(storage.mounted) != before || storage.remotes[driveName]["shared_mount_point"] != "/mnt/"+driveName+"_shared" {
		t.Fatalf("%d %s %v %+v", rec.Code, rec.Body.String(), storage.mounted, storage.remotes)
	}
}

// only a Google Drive has a view to look for: the others, and a folder whose remote is gone, go without the mount list
func TestOtherStoragesAreRemovedWithoutTheMountList(t *testing.T) {
	storage := addedDrive(t)
	storage.remotes["jane_dropbox_1"] = map[string]string{"type": "dropbox", "mount_point": "/mnt/jane_dropbox_1"}
	storage.nolist = true
	for _, mountPoint := range []string{"/mnt/jane_dropbox_1", "/mnt/gone"} {
		storage.unmounted = nil
		rec := call(t, UmountStorage, http.MethodDelete, "/v1/cloud", map[string]any{"mount_point": mountPoint})
		if rec.Code != http.StatusOK || strings.Join(storage.unmounted, ",") != mountPoint {
			t.Errorf("%s: %d %s %v", mountPoint, rec.Code, rec.Body.String(), storage.unmounted)
		}
	}
	if storage.remotes["jane_dropbox_1"] != nil || storage.remotes[driveName] == nil {
		t.Errorf("%+v", storage.remotes)
	}
}
