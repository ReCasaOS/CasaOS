package v1

import (
	"bytes"
	"io/fs"
	"math/rand"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/ReCasaOS/CasaOS/pkg/utils/file"
	"github.com/labstack/echo/v4"
)

// chunkUpload is one upload as a chunking client sends it: identifier may be empty (a client that sends none).
type chunkUpload struct {
	dir, name, identifier string
	chunkSize, totalSize  int
	totalChunks           int
}

// post sends chunk n and answers the HTTP status.
func (u chunkUpload) post(t *testing.T, n int, content string) int {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	fields := map[string]string{
		"path": u.dir, "relativePath": u.name, "filename": u.name,
		"totalChunks": strconv.Itoa(u.totalChunks), "chunkNumber": strconv.Itoa(n),
		"chunkSize": strconv.Itoa(u.chunkSize), "currentChunkSize": strconv.Itoa(len(content)), "totalSize": strconv.Itoa(u.totalSize),
	}
	if u.identifier != "" {
		fields["identifier"] = u.identifier
	}
	for field, value := range fields {
		form.WriteField(field, value)
	}
	part, _ := form.CreateFormFile("file", u.name)
	part.Write([]byte(content))
	form.Close()
	req := httptest.NewRequest(http.MethodPost, "/v1/file/upload", &body)
	req.Header.Set(echo.HeaderContentType, form.FormDataContentType())
	rec := httptest.NewRecorder()
	if err := PostFileUpload(echo.New().NewContext(req, rec)); err != nil {
		t.Fatal(err)
	}
	return rec.Code
}

// chunkFiles lists the chunk files the uploads left under dir/.temp.
func chunkFiles(t *testing.T, dir string) []string {
	t.Helper()
	var found []string
	filepath.WalkDir(filepath.Join(dir, ".temp"), func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			found = append(found, p)
		}
		return nil
	})
	return found
}

// A chunk still being written when the last one arrives is not read short: the file takes its
// name only from chunks that are whole.
func TestAChunkStillBeingWrittenIsNotAssembled(t *testing.T) {
	dir := t.TempDir()
	u := chunkUpload{dir: dir, name: "a.txt", chunkSize: 3, totalSize: 6, totalChunks: 2}
	// chunk 1 as a chunk in flight leaves it: its file made, one byte of three written
	temp := filepath.Join(dir, ".temp", file.GetHashByContent([]byte("a.txt"))+"2")
	if err := os.MkdirAll(temp, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(temp, "1"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}

	u.post(t, 2, "def")

	if got, err := os.ReadFile(filepath.Join(dir, "a.txt")); err == nil && len(got) != 6 {
		t.Errorf("a.txt was assembled with a chunk in flight: %q", got)
	}
}

// Chunks an upload left behind (stopped, the tab closed) are not stitched into another file
// sent later under the same name and chunk count.
func TestChunksOfAnAbandonedUploadAreNotStitchedIntoANewOne(t *testing.T) {
	dir := t.TempDir()
	old := chunkUpload{dir: dir, name: "a.txt", chunkSize: 3, totalSize: 6, totalChunks: 2}
	old.post(t, 1, "OLD")
	hourAgo := time.Now().Add(-2 * time.Hour)
	filepath.WalkDir(filepath.Join(dir, ".temp"), func(p string, d fs.DirEntry, err error) error {
		if err == nil {
			os.Chtimes(p, hourAgo, hourAgo)
		}
		return nil
	})

	fresh := old
	fresh.post(t, 2, "def")
	if got, err := os.ReadFile(filepath.Join(dir, "a.txt")); err == nil {
		t.Fatalf("a.txt was assembled with a chunk of the abandoned upload: %q", got)
	}
	fresh.post(t, 1, "abc")
	if got, err := os.ReadFile(filepath.Join(dir, "a.txt")); err != nil || string(got) != "abcdef" {
		t.Errorf("a.txt holds %q (%v), want abcdef", got, err)
	}
}

// Two uploads a client names apart (its identifier) do not share their chunks, even at once.
func TestTwoUploadsWithTheirOwnIdentifiersDoNotShareChunks(t *testing.T) {
	dir := t.TempDir()
	first := chunkUpload{dir: dir, name: "a.txt", identifier: "first", chunkSize: 3, totalSize: 6, totalChunks: 2}
	second := first
	second.identifier = "second"

	first.post(t, 1, "AAA")
	second.post(t, 2, "YYY")
	if got, err := os.ReadFile(filepath.Join(dir, "a.txt")); err == nil {
		t.Fatalf("a.txt was assembled from two uploads: %q", got)
	}
	second.post(t, 1, "XXX")
	if got, err := os.ReadFile(filepath.Join(dir, "a.txt")); err != nil || string(got) != "XXXYYY" {
		t.Errorf("a.txt holds %q (%v), want XXXYYY", got, err)
	}
}

// An assembly that fails leaves the file already at the destination whole.
func TestAFailedAssemblyLeavesTheFileInPlace(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(dest, []byte("precious"), 0o644); err != nil {
		t.Fatal(err)
	}
	u := chunkUpload{dir: dir, name: "a.txt", chunkSize: 3, totalSize: 6, totalChunks: 2}
	u.post(t, 1, "abc")
	chunks := chunkFiles(t, dir)
	if len(chunks) != 1 {
		t.Fatalf("chunk files after chunk 1: %v", chunks)
	}
	// a chunk the assembly cannot read (it refuses links)
	if err := os.Remove(chunks[0]); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(t.TempDir(), "other")
	os.WriteFile(other, []byte("abc"), 0o644)
	if err := os.Symlink(other, chunks[0]); err != nil {
		t.Fatal(err)
	}

	u.post(t, 2, "def")

	if got, err := os.ReadFile(dest); err != nil || string(got) != "precious" {
		t.Errorf("a.txt holds %q (%v), want it untouched", got, err)
	}
}

// Chunks sent out of order and at once make the whole file, assembled once.
func TestChunksSentOutOfOrderAndAtOnceAreAssembledWhole(t *testing.T) {
	const chunks, size = 8, 4096
	want := make([]byte, chunks*size)
	for i := range want {
		want[i] = byte(i * 7)
	}
	for round := 0; round < 30; round++ {
		dir := t.TempDir()
		u := chunkUpload{dir: dir, name: "big.bin", identifier: "big", chunkSize: size, totalSize: len(want), totalChunks: chunks}
		var wg sync.WaitGroup
		for _, n := range rand.Perm(chunks) {
			wg.Add(1)
			go func(n int) {
				defer wg.Done()
				if code := u.post(t, n+1, string(want[n*size:(n+1)*size])); code != http.StatusOK {
					t.Errorf("chunk %d: HTTP %d", n+1, code)
				}
			}(n)
		}
		wg.Wait()
		if got, err := os.ReadFile(filepath.Join(dir, "big.bin")); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("round %d: big.bin is %d bytes (%v), not the file sent", round, len(got), err)
		}
	}
}
