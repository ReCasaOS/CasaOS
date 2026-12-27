//go:build linux

package v1

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ReCasaOS/CasaOS/model"
	"github.com/ReCasaOS/CasaOS/pkg/utils/common_err"
	"github.com/labstack/echo/v4"
)

// ownerBox: a folder of the owner with a subfolder Up that is a link to another folder,
// which holds kept.txt; every change through Up is refused and leaves that folder as it is.
func ownerBox(t *testing.T) (data, other string) {
	t.Helper()
	useFakeFileService(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	data, other = filepath.Join(base, "data"), filepath.Join(base, "other")
	for _, dir := range []string{data + "/Media", other + "/sub"} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{data + "/Media/a.txt", other + "/kept.txt"} {
		if err := os.WriteFile(f, []byte("old"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(other, data+"/Media/Up"); err != nil {
		t.Fatal(err)
	}
	return data, other
}

// untouchedOther fails when the other folder holds anything but kept.txt and sub, or kept.txt changed.
func untouchedOther(t *testing.T, other string) {
	t.Helper()
	entries, _ := os.ReadDir(other)
	if len(entries) != 2 {
		t.Errorf("the link's target holds %d entries, want kept.txt and sub", len(entries))
	}
	if b, _ := os.ReadFile(other + "/kept.txt"); string(b) != "old" {
		t.Errorf("kept.txt holds %q", b)
	}
	if entries, _ := os.ReadDir(other + "/sub"); len(entries) != 0 {
		t.Errorf("sub holds %d entries", len(entries))
	}
}

func TestTheOwnersChangesDoNotGoThroughALink(t *testing.T) {
	data, other := ownerBox(t)
	up := data + "/Media/Up"
	refused := func(what string, rec *httptest.ResponseRecorder) {
		t.Helper()
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "link") {
			t.Errorf("%s: HTTP %d %s, want refused", what, rec.Code, rec.Body.String())
		}
	}
	refused("mkdir", call(t, MkdirAll, http.MethodPost, "/v1/file/mkdir", map[string]string{"path": up + "/new/deeper"}))
	refused("create", call(t, PostCreateFile, http.MethodPost, "/v1/file/create", map[string]string{"path": up + "/new.txt"}))
	refused("rename into", call(t, RenamePath, http.MethodPut, "/v1/file/rename", map[string]string{"old_path": data + "/Media/a.txt", "new_path": up + "/a.txt"}))
	refused("rename inside", call(t, RenamePath, http.MethodPut, "/v1/file/rename", map[string]string{"old_path": up + "/kept.txt", "new_path": up + "/moved.txt"}))
	refused("save", call(t, PutFileContent, http.MethodPut, "/v1/file", model.FileUpdate{FilePath: up + "/kept.txt", FileContent: "new"}))
	refused("upload", postChunk(t, up, "b.txt", "new"))
	refused("upload into a subfolder", postChunk(t, up+"/sub", "b.txt", "new"))
	refused("octet", postOctet(t, up, "b.txt", "new"))
	if err := os.Symlink(other+"/kept.txt", data+"/Media/out.conf"); err != nil {
		t.Fatal(err)
	}
	refused("upload onto a link out", postChunk(t, data+"/Media", "out.conf", "new"))

	body, _ := json.Marshal([]string{up + "/kept.txt"})
	req := httptest.NewRequest(http.MethodDelete, "/v1/file/delete", bytes.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	if err := DeleteFile(echo.New().NewContext(req, rec)); err != nil {
		t.Fatal(err)
	}
	refused("delete", rec)
	untouchedOther(t, other)
	if _, err := os.Stat(data + "/Media/a.txt"); err != nil {
		t.Errorf("a.txt was moved: %v", err)
	}
}

// What is not behind a link works as it did: a new folder with its parents, a file, a rename
// to another folder, a save, an upload, a direct delete; a name taken is refused.
func TestTheOwnersChangesInRealFolders(t *testing.T) {
	data, _ := ownerBox(t)
	media := data + "/Media"
	ok := func(what string, rec *httptest.ResponseRecorder, want int) {
		t.Helper()
		if got := resultCode(t, rec); got != want {
			t.Errorf("%s: %d %s, want %d", what, got, rec.Body.String(), want)
		}
	}
	ok("mkdir", call(t, MkdirAll, http.MethodPost, "/v1/file/mkdir", map[string]string{"path": media + "/New/Deeper"}), common_err.SUCCESS)
	ok("mkdir again", call(t, MkdirAll, http.MethodPost, "/v1/file/mkdir", map[string]string{"path": media + "/New/Deeper"}), common_err.DIR_ALREADY_EXISTS)
	ok("mkdir under a file", call(t, MkdirAll, http.MethodPost, "/v1/file/mkdir", map[string]string{"path": media + "/a.txt/x"}), common_err.FILE_OR_DIR_EXISTS)
	ok("create", call(t, PostCreateFile, http.MethodPost, "/v1/file/create", map[string]string{"path": media + "/New/b.txt"}), common_err.SUCCESS)
	ok("create again", call(t, PostCreateFile, http.MethodPost, "/v1/file/create", map[string]string{"path": media + "/New/b.txt"}), common_err.FILE_OR_DIR_EXISTS)
	ok("rename to another folder", call(t, RenamePath, http.MethodPut, "/v1/file/rename", map[string]string{"old_path": media + "/a.txt", "new_path": media + "/New/a.txt"}), common_err.SUCCESS)
	ok("rename onto a name taken", call(t, RenamePath, http.MethodPut, "/v1/file/rename", map[string]string{"old_path": media + "/New/a.txt", "new_path": media + "/New/b.txt"}), common_err.DIR_ALREADY_EXISTS)
	ok("rename in its folder", call(t, RenamePath, http.MethodPut, "/v1/file/rename", map[string]string{"old_path": media + "/New/a.txt", "new_path": media + "/New/c.txt"}), common_err.SUCCESS)
	putFileContent(t, media+"/New/c.txt", "saved")
	if rec := postChunk(t, media+"/Sent", "d.txt", "sent"); rec.Code != http.StatusOK {
		t.Errorf("upload into a new folder: HTTP %d %s", rec.Code, rec.Body.String())
	}
	if rec := postOctet(t, media+"/New", "e.txt", "octet"); rec.Code != http.StatusOK {
		t.Errorf("octet: HTTP %d %s", rec.Code, rec.Body.String())
	}
	for name, want := range map[string]string{"New/c.txt": "saved", "Sent/d.txt": "sent", "New/e.txt": "octet"} {
		if b, err := os.ReadFile(media + "/" + name); err != nil || !strings.HasPrefix(string(b), want) { // the octet route keeps the multipart tail
			t.Errorf("%s holds %q (%v), want %q", name, b, err, want)
		}
	}

	body, _ := json.Marshal([]string{media + "/New", media + "/Up"})
	req := httptest.NewRequest(http.MethodDelete, "/v1/file/delete", bytes.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	if err := DeleteFile(echo.New().NewContext(req, rec)); err != nil {
		t.Fatal(err)
	}
	ok("delete", rec, common_err.SUCCESS)
	if _, err := os.Lstat(media + "/New"); !os.IsNotExist(err) {
		t.Errorf("New is still there: %v", err)
	}
	if _, err := os.Lstat(media + "/Up"); !os.IsNotExist(err) {
		t.Errorf("the link Up is still there: %v", err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(data), "other", "kept.txt")); err != nil {
		t.Errorf("the link's target lost kept.txt: %v", err)
	}
}

// D3: the editor follows a link to a file of the same folder only.
func TestTheOwnersSaveFollowsALinkInItsFolderOnly(t *testing.T) {
	data, other := ownerBox(t)
	media := data + "/Media"
	for link, target := range map[string]string{"in.conf": "a.txt", "abs.conf": media + "/a.txt", "out.conf": other + "/kept.txt", "down.conf": "Up/kept.txt"} {
		if err := os.Symlink(target, media+"/"+link); err != nil {
			t.Fatal(err)
		}
	}
	putFileContent(t, media+"/in.conf", "one")
	putFileContent(t, media+"/abs.conf", "two")
	if b, _ := os.ReadFile(media + "/a.txt"); string(b) != "two" {
		t.Errorf("a.txt holds %q, want two", b)
	}
	for _, link := range []string{"out.conf", "down.conf"} {
		rec := call(t, PutFileContent, http.MethodPut, "/v1/file", model.FileUpdate{FilePath: media + "/" + link, FileContent: "new"})
		if rec.Code != http.StatusForbidden {
			t.Errorf("save through %s: HTTP %d %s, want refused", link, rec.Code, rec.Body.String())
		}
		if info, err := os.Lstat(media + "/" + link); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Errorf("%s is no longer a link (%v)", link, err)
		}
	}
	untouchedOther(t, other)
}

func postChunk(t *testing.T, dir, name, content string) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	for field, value := range map[string]string{"path": dir, "relativePath": name, "filename": name, "totalChunks": "1", "chunkNumber": "1"} {
		form.WriteField(field, value)
	}
	part, _ := form.CreateFormFile("file", name)
	part.Write([]byte(content))
	form.Close()
	req := httptest.NewRequest(http.MethodPost, "/v1/file/upload", &body)
	req.Header.Set(echo.HeaderContentType, form.FormDataContentType())
	rec := httptest.NewRecorder()
	if err := PostFileUpload(echo.New().NewContext(req, rec)); err != nil {
		t.Fatal(err)
	}
	return rec
}

func postOctet(t *testing.T, dir, name, content string) *httptest.ResponseRecorder {
	t.Helper()
	field := func(k, v string) string {
		return "--B\r\nContent-Disposition: form-data; name=\"" + k + "\"\r\n\r\n" + v + "\r\n"
	}
	body := field("path", dir) + field("filename", name) + "--B\r\nContent-Disposition: form-data; name=\"file\"; filename=\"" + name + "\"\r\n\r\n" + content + "\r\n--B--\r\n"
	req := httptest.NewRequest(http.MethodPost, "/v1/file/octet", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, "multipart/form-data; boundary=B")
	rec := httptest.NewRecorder()
	if err := PostFileOctet(echo.New().NewContext(req, rec)); err != nil {
		t.Fatal(err)
	}
	return rec
}
