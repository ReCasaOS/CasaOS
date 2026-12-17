package service

import (
	"bytes"
	"errors"
	"math/rand"
	"mime/multipart"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"testing"
	"time"
)

// uploadChunk is a chunk as the route hands it over.
func uploadChunk(t *testing.T, content string) *multipart.FileHeader {
	t.Helper()
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	part, err := w.CreateFormFile("file", "blob")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	form, err := multipart.NewReader(&body, w.Boundary()).ReadForm(1 << 20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { form.RemoveAll() })
	return form.File["file"][0]
}

func openFileCount(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	return len(entries)
}

func TestAnUploadClosesTheFileAfterEveryChunk(t *testing.T) {
	defer debug.SetGCPercent(debug.SetGCPercent(-1)) // a forgotten *os.File is closed by the GC: keep it from hiding one
	dir := t.TempDir()
	uploads := NewFileUploadService()
	before := openFileCount(t)

	for chunk, content := range []string{"aaa", "bbb"} {
		if err := uploads.UploadFile(nil, dir, int64(chunk+1), 3, 3, 3, 9, "a-9", "a.txt", "a.txt", uploadChunk(t, content)); err != nil {
			t.Fatal(err)
		}
	}

	if after := openFileCount(t); after != before {
		t.Errorf("%d files open after two chunks of three, want %d", after, before)
	}
}

// The .tmp of an upload that did not end is still there when the same file is sent again, shorter.
func TestAnUploadDoesNotKeepTheTailOfAnOlderTmp(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, UploadTempName("a-5", "a.txt")), []byte("an older and longer upload"), 0o644); err != nil {
		t.Fatal(err)
	}
	uploads := NewFileUploadService()

	if err := uploads.UploadFile(nil, dir, 1, 3, 3, 2, 5, "a-5", "a.txt", "a.txt", uploadChunk(t, "new")); err != nil {
		t.Fatal(err)
	}
	if err := uploads.UploadFile(nil, dir, 2, 3, 2, 2, 5, "a-5", "a.txt", "a.txt", uploadChunk(t, "er")); err != nil {
		t.Fatal(err)
	}

	got, err := os.ReadFile(filepath.Join(dir, "a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "newer" {
		t.Errorf("the file holds %q, want %q", got, "newer")
	}
}

// A last chunk whose file cannot take its name must not leave the uploads locked, or unlock them twice.
func TestAnUploadThatCannotBeRenamedLeavesTheOthersWorking(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "a.txt", "taken"), 0o755); err != nil {
		t.Fatal(err)
	}
	uploads := NewFileUploadService()

	if err := uploads.UploadFile(nil, dir, 1, 3, 3, 1, 3, "a-3", "a.txt", "a.txt", uploadChunk(t, "abc")); err == nil {
		t.Error("an upload that could not take its name was answered as done")
	}

	if err := uploads.UploadFile(nil, dir, 1, 3, 3, 1, 3, "b-3", "b.txt", "b.txt", uploadChunk(t, "abc")); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "b.txt")); err != nil || string(got) != "abc" {
		t.Errorf("b.txt holds %q (%v), want abc", got, err)
	}
}

// The dashboard names an upload after the file's size and name: the same file sent to another
// folder (after an upload that was stopped, or from a second tab) carries the same identifier.
// The chunks one folder has must not count for the other, or its file takes its name with a hole.
func TestTheSameFileSentToTwoFoldersIsTwoUploads(t *testing.T) {
	first, second := t.TempDir(), t.TempDir()
	uploads := NewFileUploadService()

	if err := uploads.UploadFile(nil, first, 1, 3, 3, 2, 6, "a-6", "a.txt", "a.txt", uploadChunk(t, "abc")); err != nil {
		t.Fatal(err)
	}
	if err := uploads.TestChunk(nil, "a-6", second+"/a.txt", 1); err == nil {
		t.Error("chunk 1 is said to be in the second folder, which has none")
	}
	if err := uploads.UploadFile(nil, second, 2, 3, 3, 2, 6, "a-6", "a.txt", "a.txt", uploadChunk(t, "def")); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(second, "a.txt")); err == nil {
		t.Fatalf("the second folder's file took its name with one chunk of two: %q", got)
	}
	if err := uploads.UploadFile(nil, second, 1, 3, 3, 2, 6, "a-6", "a.txt", "a.txt", uploadChunk(t, "abc")); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(second, "a.txt")); err != nil || string(got) != "abcdef" {
		t.Errorf("the second folder's a.txt holds %q (%v), want abcdef", got, err)
	}
	if err := uploads.TestChunk(nil, "a-6", first+"/a.txt", 1); err != nil {
		t.Errorf("chunk 1 of the first folder's upload: %v", err)
	}
}

// A client that sends a chunk twice (a retry) may have its second copy land while the last chunk
// ends the upload: the file is in place, so neither answer is an error.
func TestAChunkSentTwiceAtTheEndOfAnUploadIsNotAnError(t *testing.T) {
	for round := 0; round < 300; round++ {
		dir := t.TempDir()
		uploads := NewFileUploadService()
		if err := uploads.UploadFile(nil, dir, 1, 3, 3, 2, 6, "a-6", "a.txt", "a.txt", uploadChunk(t, "abc")); err != nil {
			t.Fatal(err)
		}
		last, again := uploadChunk(t, "def"), uploadChunk(t, "abc")
		answers := make(chan error, 2)
		go func() { answers <- uploads.UploadFile(nil, dir, 2, 3, 3, 2, 6, "a-6", "a.txt", "a.txt", last) }()
		go func() { answers <- uploads.UploadFile(nil, dir, 1, 3, 3, 2, 6, "a-6", "a.txt", "a.txt", again) }()
		for i := 0; i < 2; i++ {
			if err := <-answers; err != nil {
				t.Fatalf("round %d: %v", round, err)
			}
		}
		if got, err := os.ReadFile(filepath.Join(dir, "a.txt")); err != nil || string(got) != "abcdef" {
			t.Fatalf("round %d: a.txt holds %q (%v), want abcdef", round, got, err)
		}
	}
}

// A chunk outside 1..totalChunks, or a chunk count unlike the first chunk's, is refused and leaves the other uploads working.
func TestAChunkOutsideItsUploadIsRefused(t *testing.T) {
	dir := t.TempDir()
	uploads := NewFileUploadService()

	if err := uploads.UploadFile(nil, dir, 1, 3, 3, 2, 6, "a-6", "a.txt", "a.txt", uploadChunk(t, "abc")); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ number, size, total, totalSize int64 }{
		{3, 3, 2, 6}, {0, 3, 2, 6}, {-1, 3, 2, 6}, {1, 3, 0, 6}, {1, 0, 2, 6}, {1, 3, 2, -1},
		{1, 1, 1 << 50, 1 << 60}, // more than the table may hold
		{1, 3, 4, 6},             // more chunks than the size has
	} {
		if err := uploads.UploadFile(nil, dir, c.number, c.size, 3, c.total, c.totalSize, "b-6", "b.txt", "b.txt", uploadChunk(t, "xyz")); !errors.Is(err, ErrInvalidChunk) {
			t.Errorf("chunk %d of %d (size %d, total %d): %v, want ErrInvalidChunk", c.number, c.total, c.size, c.totalSize, err)
		}
	}
	if err := uploads.UploadFile(nil, dir, 3, 3, 3, 3, 6, "a-6", "a.txt", "a.txt", uploadChunk(t, "xyz")); !errors.Is(err, ErrInvalidChunk) {
		t.Errorf("a chunk count unlike the first chunk's: %v, want ErrInvalidChunk", err)
	}
	if err := uploads.UploadFile(nil, dir, 1, 1<<20, 0, 1, 0, "e-0", "empty.txt", "empty.txt", uploadChunk(t, "")); err != nil {
		t.Errorf("an empty file, as the dashboard sends it: %v", err)
	}
	if err := uploads.TestChunk(nil, "a-6", dir+"/a.txt", 5); !errors.Is(err, ErrInvalidChunk) {
		t.Errorf("testing chunk 5 of 2: %v, want ErrInvalidChunk", err)
	}

	done := make(chan error, 1)
	go func() {
		done <- uploads.UploadFile(nil, dir, 2, 3, 3, 2, 6, "a-6", "a.txt", "a.txt", uploadChunk(t, "def"))
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the uploads stayed locked after a refused chunk")
	}
	if got, err := os.ReadFile(filepath.Join(dir, "a.txt")); err != nil || string(got) != "abcdef" {
		t.Errorf("a.txt holds %q (%v), want abcdef", got, err)
	}
}

// Two uploads of different files with the same name and size into one folder (two tabs, or an
// upload stopped and sent again by a dashboard that names each upload apart):
// each must land whole, never one file's chunks over the other's.
func TestTwoUploadsOfTheSameNameAndSizeDoNotMix(t *testing.T) {
	dir := t.TempDir()
	uploads := NewFileUploadService()
	send := func(n int64, id, content string) {
		t.Helper()
		if err := uploads.UploadFile(nil, dir, n, 3, 3, 2, 6, id, "a.txt", "a.txt", uploadChunk(t, content)); err != nil {
			t.Fatal(err)
		}
	}

	send(1, "first", "AAA")
	send(1, "second", "XXX")
	send(2, "second", "YYY")
	if got, err := os.ReadFile(filepath.Join(dir, "a.txt")); err != nil || string(got) != "XXXYYY" {
		t.Errorf("after the second upload a.txt holds %q (%v), want XXXYYY", got, err)
	}
	send(2, "first", "BBB")
	if got, err := os.ReadFile(filepath.Join(dir, "a.txt")); err != nil || string(got) != "AAABBB" {
		t.Errorf("after the first upload a.txt holds %q (%v), want AAABBB", got, err)
	}
}

// The file an upload is written to first is the upload's own: a file of the user's that
// happens to bear the uploaded file's name plus .tmp is left alone.
func TestAnUploadLeavesAFileNamedLikeItsTemporaryFileAlone(t *testing.T) {
	dir := t.TempDir()
	mine := filepath.Join(dir, "a.txt.tmp")
	if err := os.WriteFile(mine, []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	uploads := NewFileUploadService()

	for n, content := range []string{"abc", "def"} {
		if err := uploads.UploadFile(nil, dir, int64(n+1), 3, 3, 2, 6, "a-6", "a.txt", "a.txt", uploadChunk(t, content)); err != nil {
			t.Fatal(err)
		}
	}

	if got, err := os.ReadFile(mine); err != nil || string(got) != "mine" {
		t.Errorf("a.txt.tmp holds %q (%v), want it untouched", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "a.txt")); err != nil || string(got) != "abcdef" {
		t.Errorf("a.txt holds %q (%v), want abcdef", got, err)
	}
}

// Chunks sent out of order and at once, as the dashboard sends three at a time: the file takes
// its name only once every chunk is written.
func TestChunksSentOutOfOrderAndAtOnceMakeTheWholeFile(t *testing.T) {
	const chunks, size = 8, 4096
	want := make([]byte, chunks*size)
	for i := range want {
		want[i] = byte(i*7 + i/size) // each chunk its own bytes: one landing at another's place shows
	}
	for round := 0; round < 50; round++ {
		dir := t.TempDir()
		uploads := NewFileUploadService()
		parts := make([]*multipart.FileHeader, chunks)
		for n := range parts {
			parts[n] = uploadChunk(t, string(want[n*size:(n+1)*size]))
		}
		var wg sync.WaitGroup
		errs := make(chan error, chunks)
		for _, n := range rand.Perm(chunks) {
			wg.Add(1)
			go func(n int) {
				defer wg.Done()
				errs <- uploads.UploadFile(nil, dir, int64(n+1), size, size, chunks, int64(len(want)), "big", "big.bin", "big.bin", parts[n])
			}(n)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		if got, err := os.ReadFile(filepath.Join(dir, "big.bin")); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("round %d: big.bin is %d bytes (%v), not the file sent", round, len(got), err)
		}
	}
}

// The temporary file's name fits in a name of 255 bytes, whatever the uploaded file's.
func TestTheTemporaryNameOfALongFileNameFits(t *testing.T) {
	long := strings.Repeat("a", 250)
	for _, name := range []string{"a.txt", long} {
		if got := UploadTempName("id", name); len(got) > 255 {
			t.Errorf("%d bytes for a name of %d", len(got), len(name))
		}
	}
	if UploadTempName("one", "a.txt") == UploadTempName("two", "a.txt") {
		t.Error("two uploads of a.txt share their temporary file")
	}
}

// filesIn is the names dir holds.
func filesIn(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// A cancelled upload takes the file it was written to with it (CasaOS#364), and a chunk that
// was still on its way does not bring it back; the other uploads go on.
func TestACancelledUploadLeavesNothing(t *testing.T) {
	dir := t.TempDir()
	uploads := NewFileUploadService()
	send := func(n int64, id, content string) error {
		return uploads.UploadFile(nil, dir, n, 3, 3, 2, 6, id, "a.txt", "a.txt", uploadChunk(t, content))
	}
	if err := send(1, "one", "abc"); err != nil {
		t.Fatal(err)
	}
	if err := send(1, "two", "ABC"); err != nil {
		t.Fatal(err)
	}

	if err := uploads.CancelUpload(dir, "a.txt", "one"); err != nil {
		t.Fatal(err)
	}
	if got, other := filesIn(t, dir), UploadTempName("two", "a.txt"); len(got) != 1 || got[0] != other {
		t.Errorf("after the cancel the folder holds %v, want only %s", got, other)
	}
	for n := int64(1); n <= 2; n++ {
		if err := send(n, "one", "abc"); err == nil {
			t.Errorf("chunk %d of the cancelled upload was taken", n)
		}
	}
	if err := send(2, "two", "DEF"); err != nil {
		t.Fatal(err)
	}
	if got := filesIn(t, dir); len(got) != 1 || got[0] != "a.txt" {
		t.Errorf("at the end the folder holds %v, want only a.txt", got)
	}
	// cancelled again, or once done: nothing to remove, and the file stays
	for _, id := range []string{"one", "two"} {
		if err := uploads.CancelUpload(dir, "a.txt", id); err != nil {
			t.Errorf("cancel %s again: %v", id, err)
		}
	}
	if got, err := os.ReadFile(filepath.Join(dir, "a.txt")); err != nil || string(got) != "ABCDEF" {
		t.Errorf("a.txt holds %q (%v), want ABCDEF", got, err)
	}
}

// A cancel that comes before the first chunk is read, and one while a chunk is written.
func TestACancelRacingItsChunksLeavesNothing(t *testing.T) {
	for round := 0; round < 200; round++ {
		dir := t.TempDir()
		uploads := NewFileUploadService()
		parts := []*multipart.FileHeader{uploadChunk(t, "abc"), uploadChunk(t, "def"), uploadChunk(t, "ghi")}
		var wg sync.WaitGroup
		for n, part := range parts[:2] { // the third never comes: the upload cannot end
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = uploads.UploadFile(nil, dir, int64(n+1), 3, 3, 3, 9, "one", "a.txt", "a.txt", part)
			}()
		}
		if err := uploads.CancelUpload(dir, "a.txt", "one"); err != nil {
			t.Fatal(err)
		}
		wg.Wait()
		if got := filesIn(t, dir); len(got) != 0 {
			t.Fatalf("round %d: the cancelled upload left %v", round, got)
		}
	}
}

// Two spellings of one file are one upload: its temporary file is the same.
func TestACancelFindsItsUploadUnderAnotherSpelling(t *testing.T) {
	dir := t.TempDir()
	uploads := NewFileUploadService()
	send := func(n int64) error {
		return uploads.UploadFile(nil, dir, n, 3, 3, 2, 6, "one", "a.txt", "a.txt", uploadChunk(t, "abc"))
	}
	if err := send(1); err != nil {
		t.Fatal(err)
	}
	if err := uploads.TestChunk(nil, "one", dir+"//./a.txt", 1); err != nil {
		t.Errorf("the chunk sent is not found under another spelling: %v", err)
	}
	if err := uploads.CancelUpload(dir+"/", "./a.txt", "one"); err != nil {
		t.Fatal(err)
	}
	if got := filesIn(t, dir); len(got) != 0 {
		t.Errorf("the cancelled upload left %v", got)
	}
	if err := send(2); !errors.Is(err, ErrUploadCancelled) {
		t.Errorf("a late chunk: %v, want %v", err, ErrUploadCancelled)
	}
}

// What is kept of a cancel refuses a first chunk that comes late, and is gone after a while.
func TestWhatIsKeptOfACancelIsDropped(t *testing.T) {
	was := cancelledUploadKept
	t.Cleanup(func() { cancelledUploadKept = was })
	cancelledUploadKept = 300 * time.Millisecond
	dir := t.TempDir()
	uploads := NewFileUploadService()
	send := func(id string) error {
		return uploads.UploadFile(nil, dir, 1, 3, 3, 2, 6, id, "a.txt", "a.txt", uploadChunk(t, "abc"))
	}
	if err := send("begun"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"begun", "never begun"} {
		if err := uploads.CancelUpload(dir, "a.txt", id); err != nil {
			t.Fatal(err)
		}
		if err := send(id); !errors.Is(err, ErrUploadCancelled) {
			t.Errorf("%s: a late chunk: %v, want %v", id, err, ErrUploadCancelled)
		}
	}
	kept := func() (n int) {
		uploads.uploadStatus.Range(func(any, any) bool { n++; return true })
		return n
	}
	for end := time.Now().Add(5 * time.Second); kept() > 0 && time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
	}
	if n := kept(); n != 0 {
		t.Errorf("%d cancelled uploads are still kept", n)
	}
}

// An upload that cannot take its name is over: the file it was written to goes with it.
func TestAnUploadThatFailsAtItsEndLeavesNothing(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "a.txt", "taken"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := NewFileUploadService().UploadFile(nil, dir, 1, 3, 3, 1, 3, "a-3", "a.txt", "a.txt", uploadChunk(t, "abc")); err == nil {
		t.Error("an upload that could not take its name was answered as done")
	}
	if got := filesIn(t, dir); len(got) != 1 || got[0] != "a.txt" {
		t.Errorf("the folder holds %v, want only the folder a.txt", got)
	}
}
