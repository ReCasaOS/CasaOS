package v1

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ReCasaOS/CasaOS/pkg/fileaccess"
	"github.com/ReCasaOS/CasaOS/pkg/utils/file"
	"github.com/labstack/echo/v4"
)

// useFilesOwnerFixture puts files-owner.json in a temporary folder, with no setting; account
// "1" is the owner, any other one an account of role user.
func useFilesOwnerFixture(t *testing.T) {
	t.Helper()
	previous := file.OwnerFile
	file.OwnerFile = filepath.Join(t.TempDir(), "files-owner.json")
	if err := file.SaveOwner(nil); err != nil {
		t.Fatal(err)
	}
	wasAccount := fileaccess.AccountOf
	fileaccess.AccountOf = func(_, id string) (string, bool, bool) {
		if id == "1" {
			return "admin", false, true
		}
		return "user", false, true
	}
	t.Cleanup(func() {
		fileaccess.AccountOf = wasAccount
		_ = file.SaveOwner(nil) // the fixture's file, never the box's
		file.OwnerFile = previous
	})
}

func callFilesOwner(t *testing.T, id string, handler echo.HandlerFunc, method, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "/v1/file/owner", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	req.Header.Set("user_id", id)
	rec := httptest.NewRecorder()
	if err := handler(echo.New().NewContext(req, rec)); err != nil {
		t.Fatal(err)
	}
	return rec
}

func TestPutFilesOwnerSetsAndClearsTheSetting(t *testing.T) {
	useFilesOwnerFixture(t)
	if rec := callFilesOwner(t, "1", PutFilesOwner, http.MethodPut, `{"uid":1000,"gid":100}`); rec.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s", rec.Code, rec.Body)
	}
	rec := callFilesOwner(t, "4", GetFilesOwner, http.MethodGet, "")
	var got struct {
		Data *file.Owner `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.Data == nil || *got.Data != (file.Owner{UID: 1000, GID: 100}) {
		t.Fatalf("GET = %s", rec.Body)
	}
	if rec := callFilesOwner(t, "1", PutFilesOwner, http.MethodPut, `{}`); rec.Code != http.StatusOK {
		t.Fatalf("PUT {} = %d %s", rec.Code, rec.Body)
	}
	if file.LoadOwner() != nil {
		t.Error("PUT {} left a setting")
	}
}

func TestPutFilesOwnerIsTheOwnerAccounts(t *testing.T) {
	useFilesOwnerFixture(t)
	if rec := callFilesOwner(t, "4", PutFilesOwner, http.MethodPut, `{"uid":1000,"gid":1000}`); rec.Code != http.StatusForbidden {
		t.Errorf("PUT by an account of role user = %d, want 403", rec.Code)
	}
	if file.LoadOwner() != nil {
		t.Error("an account of role user set the owner")
	}
	if rec := callFilesOwner(t, "4", GetFilesOwnerUsers, http.MethodGet, ""); rec.Code != http.StatusForbidden {
		t.Errorf("GET users by an account of role user = %d, want 403", rec.Code)
	}
}

func TestPutFilesOwnerRefusesBadValues(t *testing.T) {
	useFilesOwnerFixture(t)
	for _, body := range []string{
		`{"uid":-1,"gid":1000}`,
		`{"uid":1000,"gid":2147483648}`,
		`{"uid":1.5,"gid":1000}`,
		`{"uid":1e3,"gid":1000}`,
		`{"uid":"1000","gid":1000}`,
		`{"uid":1000}`,
		`{"uid":1000,"gid":null}`,
		`[1000,1000]`,
		`not json`,
	} {
		if rec := callFilesOwner(t, "1", PutFilesOwner, http.MethodPut, body); rec.Code != http.StatusBadRequest {
			t.Errorf("PUT %s = %d, want 400", body, rec.Code)
		}
	}
	if file.LoadOwner() != nil {
		t.Error("a bad value was saved")
	}
	if rec := callFilesOwner(t, "1", PutFilesOwner, http.MethodPut, `{"uid":2147483647,"gid":0}`); rec.Code != http.StatusOK {
		t.Errorf("PUT of the highest uid = %d", rec.Code)
	}
}

func TestBoxAccountsAreRootAndPeople(t *testing.T) {
	out := []byte(`root:x:0:0:root:/root:/bin/bash
daemon:x:1:1:daemon:/usr/sbin:/usr/sbin/nologin
casaos:x:999:999::/home/casaos:/bin/sh
gary:x:1000:1000:Gary,,,:/home/gary:/bin/bash
nobody:x:65534:65534:nobody:/nonexistent:/usr/sbin/nologin
media:x:1001:100::/home/media:/bin/bash
broken:x:abc:1
`)
	want := []BoxAccount{{"root", 0, 0}, {"gary", 1000, 1000}, {"media", 1001, 100}}
	if got := boxAccounts(out); !reflect.DeepEqual(got, want) {
		t.Errorf("boxAccounts = %+v, want %+v", got, want)
	}
}

func TestGetFilesOwnerUsersListsTheBoxAccounts(t *testing.T) {
	useFilesOwnerFixture(t)
	was := passwd
	passwd = func() ([]byte, error) { return []byte("root:x:0:0::/root:/bin/sh\n"), nil }
	t.Cleanup(func() { passwd = was })
	rec := callFilesOwner(t, "1", GetFilesOwnerUsers, http.MethodGet, "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"name":"root"`) {
		t.Errorf("GET users = %d %s", rec.Code, rec.Body)
	}
}
