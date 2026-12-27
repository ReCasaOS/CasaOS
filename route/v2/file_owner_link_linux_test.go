//go:build linux

package v2

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/ReCasaOS/CasaOS/codegen"
	"github.com/labstack/echo/v4"
)

// The owner's upload and its cancel through a folder that is a link are refused with 403,
// the reason in data, as a path outside the roots is.
func TestTheOwnersV2UploadThroughALinkIsRefused(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(base+"/other", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(base+"/other", base+"/link"); err != nil {
		t.Fatal(err)
	}
	c := NewCasaOS().(*CasaOS)
	reason := func(what string, rec *httptest.ResponseRecorder) {
		t.Helper()
		var answer map[string]string
		if rec.Code != http.StatusForbidden || json.Unmarshal(rec.Body.Bytes(), &answer) != nil || answer["data"] == "" {
			t.Errorf("%s: %d %s, want 403 with the reason in data", what, rec.Code, rec.Body.String())
		}
	}

	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	for k, v := range map[string]string{"path": base + "/link", "relativePath": "a.txt", "filename": "a.txt", "identifier": "a",
		"chunkNumber": "1", "totalChunks": "1", "chunkSize": "3", "currentChunkSize": "3", "totalSize": "3"} {
		_ = w.WriteField(k, v)
	}
	part, _ := w.CreateFormFile("file", "a.txt")
	_, _ = part.Write([]byte("abc"))
	_ = w.Close()
	req := httptest.NewRequest(http.MethodPost, "/v2/casaos/file/upload", &body)
	req.Header.Set(echo.HeaderContentType, w.FormDataContentType())
	rec := httptest.NewRecorder()
	if err := c.PostUploadFile(echo.New().NewContext(req, rec)); err != nil {
		t.Fatal(err)
	}
	reason("upload", rec)

	query := url.Values{"path": {base + "/link"}, "relativePath": {"a.txt"}, "identifier": {"a"}}
	rec = httptest.NewRecorder()
	ctx := echo.New().NewContext(httptest.NewRequest(http.MethodDelete, "/v2/casaos/file/upload?"+query.Encode(), nil), rec)
	if err := c.CancelUpload(ctx, codegen.CancelUploadParams{Path: base + "/link", RelativePath: "a.txt", Identifier: "a"}); err != nil {
		t.Fatal(err)
	}
	reason("cancel", rec)
	if entries, _ := os.ReadDir(base + "/other"); len(entries) != 0 {
		t.Errorf("the link's target holds %d entries", len(entries))
	}
}
