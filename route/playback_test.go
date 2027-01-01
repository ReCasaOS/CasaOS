//go:build linux

package route

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/ReCasaOS/CasaOS-Common/external"
)

// The converted video is behind the same checks as the file itself.
func TestThePlaybackOfV3StaysInTheFoldersOfAnAccount(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("nobody cannot run the programs of a test's folder")
	}
	access, _, _ := theTokensOfTheTests(t, &fakeUpdateSystem{})
	base, _ := filepath.EvalSymlinks(t.TempDir())
	kids, other, bin := filepath.Join(base, "Kids"), filepath.Join(base, "Other"), filepath.Join(base, "bin")
	for _, dir := range []string{kids, other, bin} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "v.mp4"), []byte("hello"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	asAccount(t, "user", external.Folder{Path: kids})
	ask := func(token, path, segment string) *httptest.ResponseRecorder {
		query := url.Values{"token": {token}, "path": {path}}
		if segment != "" {
			query.Set("segment", segment)
		}
		recorder := httptest.NewRecorder()
		InitFile().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, V3PlaybackPath+"?"+query.Encode(), nil))
		return recorder
	}

	t.Setenv("PATH", bin)
	if got := ask(access, kids+"/v.mp4", "").Code; got != http.StatusNotImplemented {
		t.Errorf("without ffmpeg: %d", got)
	}

	for name, script := range map[string]string{
		"ffprobe": "#!/bin/sh\necho '{\"streams\":[{}],\"format\":{\"duration\":\"9.2\"}}'\n",
		"ffmpeg":  "#!/bin/sh\necho converted fd\n",
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		token, path, segment string
		want                 int
		contentType          string
	}{
		{access, kids + "/v.mp4", "", http.StatusOK, "application/vnd.apple.mpegurl"},
		{access, kids + "/v.mp4", "1", http.StatusOK, "video/mp2t"},
		{access, kids + "/v.mp4", "2", http.StatusNotFound, "application/json"},
		{access, kids + "/v.mp4", "x", http.StatusNotFound, "application/json"},
		{access, kids, "", http.StatusBadRequest, "application/json"},
		{access, other + "/v.mp4", "", http.StatusForbidden, "application/json"},
		{access, other + "/v.mp4", "0", http.StatusForbidden, "application/json"},
		{"", kids + "/v.mp4", "0", http.StatusUnauthorized, "application/json"},
	} {
		got := ask(c.token, c.path, c.segment)
		if got.Code != c.want || got.Header().Get("Content-Type") != c.contentType {
			t.Errorf("%s segment %q: %d %s, want %d %s", c.path, c.segment, got.Code, got.Header().Get("Content-Type"), c.want, c.contentType)
		}
	}
}

// The owner of the box has no folders of its own: its files are opened by their path.
func TestThePlaybackOfV3IsOpenToTheOwner(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("nobody cannot run the programs of a test's folder")
	}
	access, _, _ := theTokensOfTheTests(t, &fakeUpdateSystem{})
	asAccount(t, "admin")
	dir := t.TempDir()
	for name, content := range map[string]string{
		"ffprobe": "#!/bin/sh\necho '{\"streams\":[{}],\"format\":{\"duration\":\"9.2\"}}'\n",
		"ffmpeg":  "#!/bin/sh\necho converted fd\n",
		"v.mp4":   "hello",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)

	for _, c := range []struct {
		path, segment string
		want          int
	}{{"/v.mp4", "", http.StatusOK}, {"/v.mp4", "0", http.StatusOK}, {"", "", http.StatusBadRequest}, {"/none.mp4", "", http.StatusNotFound}} {
		query := url.Values{"token": {access}, "path": {dir + c.path}}
		if c.segment != "" {
			query.Set("segment", c.segment)
		}
		recorder := httptest.NewRecorder()
		InitFile().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, V3PlaybackPath+"?"+query.Encode(), nil))
		if recorder.Code != c.want {
			t.Errorf("%q segment %q: %d, want %d: %s", c.path, c.segment, recorder.Code, c.want, recorder.Body)
		}
	}
}
