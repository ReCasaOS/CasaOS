package v1

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ReCasaOS/CasaOS/pkg/utils/httper"
	"github.com/ReCasaOS/CasaOS/service"
)

// a storage that keeps the remotes it is given in memory, and mounts them unless told not to
type cloudStorage struct {
	service.StorageService
	remotes map[string]map[string]string
	mounted []string
	refuse  bool
}

func (s *cloudStorage) GetConfig() (httper.RemotesResult, error) {
	var r httper.RemotesResult
	for name := range s.remotes {
		r.Remotes = append(r.Remotes, name)
	}
	return r, nil
}

func (s *cloudStorage) GetConfigByName(name string) (map[string]string, error) {
	return s.remotes[name], nil
}

func (s *cloudStorage) CreateConfig(data map[string]string, name, kind string) error {
	saved := map[string]string{"type": kind}
	for k, v := range data {
		saved[k] = v
	}
	s.remotes[name] = saved
	return nil
}

func (s *cloudStorage) MountStorage(mountPoint, fs string) error {
	if s.refuse {
		return errors.New("rclone refused")
	}
	s.mounted = append(s.mounted, mountPoint+"="+fs)
	return nil
}

func (s *cloudStorage) CheckAndMountByName(name string) error {
	s.mounted = append(s.mounted, "again:"+name)
	return nil
}

func (s *cloudStorage) DeleteConfigByName(name string) error {
	delete(s.remotes, name)
	return nil
}

type cloudRepository struct {
	service.Repository
	storage *cloudStorage
}

func (r cloudRepository) Storage() service.StorageService { return r.storage }

// cloudBox puts a fake storage in place and the three providers behind one test server, which answers for the token "good" only.
func cloudBox(t *testing.T) (*cloudStorage, *[]string) {
	t.Helper()
	storage := &cloudStorage{remotes: map[string]map[string]string{}}
	previous, previousURLs, previousNow := service.MyService, cloudAccountURLs, cloudNow
	service.MyService = cloudRepository{storage: storage}
	var asked []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.Method+" "+r.URL.Path)
		if r.Header.Get("Authorization") != "Bearer good" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/google":
			_, _ = w.Write([]byte(`{"user":{"emailAddress":"jane.doe@gmail.com"}}`))
		case "/dropbox":
			_, _ = w.Write([]byte(`{"email":"jane/../x@example.com"}`))
		case "/microsoft":
			_, _ = w.Write([]byte(`{"mail":null,"userPrincipalName":"jane@contoso.onmicrosoft.com"}`))
		}
	}))
	cloudAccountURLs = map[string]string{"drive": server.URL + "/google", "dropbox": server.URL + "/dropbox", "onedrive": server.URL + "/microsoft"}
	cloudNow = func() time.Time { return time.Unix(1764500000, 0) }
	t.Cleanup(func() {
		server.Close()
		service.MyService, cloudAccountURLs, cloudNow = previous, previousURLs, previousNow
	})
	return storage, &asked
}

const goodToken = `{"access_token":"good","token_type":"Bearer","refresh_token":"r","expiry":"2026-11-30T12:00:00Z"}`

func TestAGoogleDriveSignedInWithRcloneIsSavedWithoutAClientAndMounted(t *testing.T) {
	storage, asked := cloudBox(t)
	rec := call(t, PostCloudDrive, http.MethodPost, "/v1/cloud", map[string]any{"backend": "drive", "token": goodToken})
	if rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	remote := storage.remotes["jane.doe_google_drive_1764500000"]
	if remote == nil || remote["type"] != "drive" || remote["scope"] != "drive" || remote["token"] != goodToken || remote["username"] != "jane.doe@gmail.com" ||
		remote["mount_point"] != "/mnt/jane.doe_google_drive_1764500000" {
		t.Fatalf("%+v", storage.remotes)
	}
	// rclone's own client made the token: none of ours may be named
	if _, ok := remote["client_id"]; ok {
		t.Fatalf("a client_id was saved: %+v", remote)
	}
	if strings.Join(storage.mounted, ",") != "/mnt/jane.doe_google_drive_1764500000=jane.doe_google_drive_1764500000:" {
		t.Fatalf("%v", storage.mounted)
	}
	if strings.Join(*asked, ",") != "GET /google" {
		t.Fatalf("%v", *asked)
	}

	// the same account again is mounted again, not added twice
	rec = call(t, PostCloudDrive, http.MethodPost, "/v1/cloud", map[string]any{"backend": "drive", "token": goodToken})
	if rec.Code != http.StatusOK || len(storage.remotes) != 1 || storage.mounted[1] != "again:jane.doe_google_drive_1764500000" {
		t.Fatalf("%d %v %v", rec.Code, storage.remotes, storage.mounted)
	}
}

func TestDropboxAndOneDriveAreAskedTheirOwnWay(t *testing.T) {
	storage, asked := cloudBox(t)
	if rec := call(t, PostCloudDrive, http.MethodPost, "/v1/cloud", map[string]any{"backend": "dropbox", "token": goodToken}); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	// a slash in the address never reaches the name, which is a folder under /mnt
	if storage.remotes["jane_.._x_dropbox_1764500000"] == nil {
		t.Fatalf("%v", storage.remotes)
	}
	params := map[string]string{"drive_id": "b!AbC-12_x", "drive_type": "business"}
	if rec := call(t, PostCloudDrive, http.MethodPost, "/v1/cloud", map[string]any{"backend": "onedrive", "token": goodToken, "parameters": params}); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	remote := storage.remotes["jane_onedrive_1764500000"]
	if remote == nil || remote["drive_id"] != "b!AbC-12_x" || remote["drive_type"] != "business" || remote["username"] != "jane@contoso.onmicrosoft.com" {
		t.Fatalf("%v", storage.remotes)
	}
	if strings.Join(*asked, ",") != "POST /dropbox,GET /microsoft" {
		t.Fatalf("%v", *asked)
	}
}

func TestWhatCannotBeAddedIsRefusedAndLeavesNothing(t *testing.T) {
	storage, _ := cloudBox(t)
	for name, body := range map[string]map[string]any{
		"another backend":          {"backend": "s3", "token": goodToken},
		"no token":                 {"backend": "drive"},
		"a token without access":   {"backend": "drive", "token": `{"refresh_token":"r"}`},
		"onedrive without a drive": {"backend": "onedrive", "token": goodToken},
		"a drive_id with a slash":  {"backend": "onedrive", "token": goodToken, "parameters": map[string]string{"drive_id": "../x", "drive_type": "personal"}},
	} {
		if rec := call(t, PostCloudDrive, http.MethodPost, "/v1/cloud", body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body.String())
		}
	}
	// a token the provider refuses
	if rec := call(t, PostCloudDrive, http.MethodPost, "/v1/cloud", map[string]any{"backend": "drive", "token": `{"access_token":"stale"}`}); rec.Code != http.StatusBadGateway {
		t.Errorf("a refused token: %d %s", rec.Code, rec.Body.String())
	}
	// a remote that does not mount is not kept
	storage.refuse = true
	if rec := call(t, PostCloudDrive, http.MethodPost, "/v1/cloud", map[string]any{"backend": "drive", "token": goodToken}); rec.Code != http.StatusInternalServerError {
		t.Errorf("not mounted: %d %s", rec.Code, rec.Body.String())
	}
	if len(storage.remotes) != 0 {
		t.Fatalf("left behind: %v", storage.remotes)
	}
}
