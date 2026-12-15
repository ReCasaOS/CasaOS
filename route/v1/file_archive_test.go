//go:build linux

package v1

import (
	"archive/zip"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/ReCasaOS/CasaOS-Common/utils/common_err"
)

func writeTestZip(t *testing.T, file string) {
	t.Helper()
	f, err := os.Create(file)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zw := zip.NewWriter(f)
	w, _ := zw.Create("inside.txt")
	w.Write([]byte("inside"))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
}

// An extraction is a task of the copy queue, into a new folder (CasaOS#335).
func TestAnExtractionRunsInTheQueue(t *testing.T) {
	data := accountBox(t)
	useFakeFileService(t)
	writeTestZip(t, data+"/Media/pics.zip")

	rec := callAs(t, "1", PostExtractArchive, http.MethodPost, "/v1/batch/extract", map[string]string{"path": data + "/Media/pics.zip", "to": data + "/Kids"})
	task := waitTask(t, queuedID(t, rec.Body.Bytes()))

	if task.Type != "extract" || task.Error != "" || task.TotalSize == 0 || task.ProcessedSize != task.TotalSize || !task.Item[0].Finished {
		t.Errorf("the task ended as %+v", task)
	}
	if b, err := os.ReadFile(data + "/Kids/pics/inside.txt"); err != nil || string(b) != "inside" {
		t.Errorf("Kids/pics/inside.txt: %q %v", b, err)
	}
	for _, body := range []map[string]string{{"path": "", "to": data + "/Kids"}, {"path": "pics.zip", "to": data + "/Kids"}, {"path": data + "/Media/pics.zip", "to": "Kids"}} {
		if rec := callAs(t, "1", PostExtractArchive, http.MethodPost, "/v1/batch/extract", body); resultCode(t, rec) != common_err.INVALID_PARAMS {
			t.Errorf("%v: %s", body, rec.Body.String())
		}
	}
}

// An account extracts an archive it may read, only into a folder it may write.
func TestAnAccountsExtractionStaysInItsFolders(t *testing.T) {
	data := accountBox(t)
	useFakeFileService(t)
	writeTestZip(t, data+"/Media/pics.zip")
	writeTestZip(t, data+"/Other/other.zip")

	for name, body := range map[string]map[string]string{
		"into Media, which it only reads": {"path": data + "/Media/pics.zip", "to": data + "/Media"},
		"from Other":                      {"path": data + "/Other/other.zip", "to": data + "/Kids"},
		"through the link out":            {"path": data + "/Kids/out/other.zip", "to": data + "/Kids"},
	} {
		if rec := callAs(t, "4", PostExtractArchive, http.MethodPost, "/v1/batch/extract", body); rec.Code != http.StatusForbidden {
			t.Errorf("%s: %d %s, want 403", name, rec.Code, rec.Body.String())
		}
	}
	rec := callAs(t, "4", PostExtractArchive, http.MethodPost, "/v1/batch/extract", map[string]string{"path": data + "/Media/pics.zip", "to": data + "/Kids"})
	task := waitTask(t, queuedID(t, rec.Body.Bytes()))
	if task.Account != "4" || task.Error != "" {
		t.Errorf("the task ended as %+v", task)
	}
	if _, err := os.Stat(data + "/Kids/pics/inside.txt"); err != nil {
		t.Errorf("not extracted: %v", err)
	}
}

func TestTheArchiveFormatsAreListed(t *testing.T) {
	rec := callAs(t, "1", GetArchiveFormats, http.MethodGet, "/v1/batch/archive", nil)
	if got := resultCode(t, rec); got != common_err.SUCCESS || !strings.Contains(rec.Body.String(), `"rar"`) || strings.Contains(rec.Body.String(), "compress") {
		t.Errorf("answer %s", rec.Body.String())
	}
}
