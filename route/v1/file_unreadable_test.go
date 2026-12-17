//go:build linux

package v1

import (
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/ReCasaOS/CasaOS/pkg/utils/common_err"
)

// listed is the names a listing holds and those it says cannot be read.
func listed(t *testing.T, rec *httptest.ResponseRecorder) (names, unreadable []string) {
	t.Helper()
	var answer struct {
		Data struct {
			Content []struct {
				Name string `json:"name"`
			} `json:"content"`
			Unreadable []string `json:"unreadable"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &answer); rec.Code != http.StatusOK || err != nil {
		t.Fatalf("list: %d %s (%v)", rec.Code, rec.Body.String(), err)
	}
	for _, e := range answer.Data.Content {
		names = append(names, e.Name)
	}
	return names, answer.Data.Unreadable
}

// What a listing cannot read is told to the owner and to an account alike (CasaOS#364), and a
// folder above the account's own names nothing that does not lead to them.
func TestAListingTellsWhatItCannotRead(t *testing.T) {
	logger.LogInitConsoleOnly()
	data := accountBox(t)

	fakeUnreadable = []string{"broken.mkv"}
	t.Cleanup(func() { fakeUnreadable = nil })
	names, unreadable := listed(t, callAs(t, "1", DirPath, http.MethodGet, "/v1/folder?path="+q(data+"/Kids"), nil))
	if !slices.Contains(names, "k.txt") || !slices.Equal(unreadable, []string{"broken.mkv"}) {
		t.Errorf("the owner's listing: %v, unreadable %v", names, unreadable)
	}
	if _, unreadable = listed(t, callAs(t, "4", DirPath, http.MethodGet, "/v1/folder?path="+q(data), nil)); len(unreadable) != 0 {
		t.Errorf("the way down to an account's folders names %v", unreadable)
	}

	was := accountLstat
	t.Cleanup(func() { accountLstat = was })
	accountLstat = func(root *os.Root, name string) (fs.FileInfo, error) {
		if filepath.Base(name) == "k.txt" {
			return nil, &fs.PathError{Op: "lstatat", Path: name, Err: syscall.EIO}
		}
		return was(root, name)
	}
	names, unreadable = listed(t, callAs(t, "4", DirPath, http.MethodGet, "/v1/folder?path="+q(data+"/Kids"), nil))
	if !slices.Contains(names, "out") || !slices.Equal(unreadable, []string{"k.txt"}) {
		t.Errorf("the account's listing: %v, unreadable %v", names, unreadable)
	}
}

// A delete refused because the entry cannot be looked at says so: not that a disk is mounted
// there, and never a success.
func TestDeletingWhatCannotBeReadSaysWhy(t *testing.T) {
	useFakeFileService(t)
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	// looked at, it answers ENOTDIR: an error other than "not there", as EIO is
	for _, how := range []string{"?as_task=true", "?to_trash=true", ""} {
		rec := callAs(t, "1", DeleteFile, http.MethodDelete, "/v1/batch"+how, []string{file + "/entry"})
		var answer struct {
			Success int    `json:"success"`
			Message string `json:"message"`
			Data    string `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil {
			t.Errorf("%q: %s: %v", how, rec.Body.String(), err)
		}
		if answer.Success != common_err.FILE_DELETE_ERROR || !strings.Contains(answer.Message, "not a directory") || answer.Data == "" {
			t.Errorf("%q: %s, want a delete error with its reason", how, rec.Body.String())
		}
	}
}
