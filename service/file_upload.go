package service

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime/multipart"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	ufile "github.com/ReCasaOS/CasaOS/pkg/utils/file"
	"github.com/labstack/echo/v4"
	"go.uber.org/zap"
)

type FileInfo struct {
	init             bool
	uploaded         []bool
	uploadedChunkNum int64
	cancelled        bool // kept in the table for cancelledUploadKept: a chunk still on its way is refused, not begun again
}

// ErrInvalidChunk is a chunk number outside 1..totalChunks, a chunk count the file's size cannot have, or one that differs from the upload's first chunk.
var ErrInvalidChunk = errors.New("invalid chunk number")

// ErrUploadCancelled is a chunk of an upload that was cancelled.
var ErrUploadCancelled = errors.New("the upload was cancelled")

// cancelledUploadKept is how long a cancelled upload is remembered. The client stops sending before
// it cancels: a chunk that comes after this one is not expected. A var for the tests.
var cancelledUploadKept = 5 * time.Minute

// maxChunks bounds the chunk table: 16 TiB in the dashboard's 1 MiB chunks.
const maxChunks = 1 << 24

// uploadKey names an upload in progress. The dashboard gives every upload its own identifier; an
// older one gave the file's size and name, so the same file sent to two folders carried it twice:
// the file it lands in tells them apart.
type uploadKey struct{ identifier, target string }

// newUploadKey cleans target as the path of the temporary file is: every spelling of one file is one upload.
func newUploadKey(identifier, target string) uploadKey {
	return uploadKey{identifier, filepath.Clean(target)}
}

// UploadTempName is the name of the file an upload is written to, beside the file name it then
// takes: one per upload (its identifier) and file, so two uploads of the same name never write
// one file. It shows the file's name, so an upload that was left can be told and deleted,
// unless that would pass the 255 bytes a name may have.
func UploadTempName(identifier, name string) string {
	sum := sha256.Sum256([]byte(identifier + "\x00" + name))
	suffix := "." + hex.EncodeToString(sum[:12]) + ".tmp"
	if len(name)+len(suffix) > 255 {
		name = "upload"
	}
	return name + suffix
}

// uploadTemp is the path of the file the upload of relativePath below base is written to.
func uploadTemp(base, relativePath, identifier string) string {
	target := filepath.Join(base, relativePath)
	return filepath.Join(filepath.Dir(target), UploadTempName(identifier, filepath.Base(target)))
}

type FileUploadService struct {
	uploadStatus sync.Map
	lock         sync.RWMutex
}

func NewFileUploadService() *FileUploadService {
	return &FileUploadService{
		uploadStatus: sync.Map{},
		lock:         sync.RWMutex{},
	}
}

func (s *FileUploadService) TestChunk(
	c echo.Context,
	identifier string,
	target string,
	chunkNumber int64,
) error {
	fileInfoTemp, ok := s.uploadStatus.Load(newUploadKey(identifier, target))

	if !ok {
		return fmt.Errorf("file not found")
	}

	fileInfo := fileInfoTemp.(*FileInfo)

	if !fileInfo.init {
		return fmt.Errorf("file not init")
	}

	s.lock.RLock()
	defer s.lock.RUnlock()
	if chunkNumber < 1 || chunkNumber > int64(len(fileInfo.uploaded)) {
		return ErrInvalidChunk
	}
	// return StatusNoContent instead of 404
	// the is require by frontend
	if !fileInfo.uploaded[chunkNumber-1] {
		return fmt.Errorf("file not found")
	}

	return nil
}

// uploadFS is where an upload writes: the host's paths for the owner, the os.Root of an
// account's folder for an account (CasaOS#168), whose every name the kernel resolves
// relative to that folder.
type uploadFS interface {
	Stat(name string) (fs.FileInfo, error)
	MkdirAll(name string, perm fs.FileMode) error
	OpenFile(name string, flag int, perm fs.FileMode) (*os.File, error)
	Rename(oldname, newname string) error
	Remove(name string) error
	Lstat(name string) (fs.FileInfo, error)
	Lchown(name string, uid, gid int) error
}

type hostFS struct{}

func (hostFS) Stat(name string) (fs.FileInfo, error)        { return os.Stat(name) }
func (hostFS) MkdirAll(name string, perm fs.FileMode) error { return os.MkdirAll(name, perm) }
func (hostFS) Rename(oldname, newname string) error         { return os.Rename(oldname, newname) }
func (hostFS) Remove(name string) error                     { return os.Remove(name) }
func (hostFS) Lstat(name string) (fs.FileInfo, error)       { return os.Lstat(name) }
func (hostFS) Lchown(name string, uid, gid int) error       { return os.Lchown(name, uid, gid) }
func (hostFS) OpenFile(name string, flag int, perm fs.FileMode) (*os.File, error) {
	return os.OpenFile(name, flag, perm)
}

// UploadFile writes a chunk of an upload into the folder path, by the host's paths.
func (s *FileUploadService) UploadFile(c echo.Context, path string, chunkNumber, chunkSize, currentChunkSize, totalChunks, totalSize int64, identifier, relativePath, fileName string, bin *multipart.FileHeader) error {
	return s.upload(c, hostFS{}, path, path, chunkNumber, chunkSize, currentChunkSize, totalChunks, totalSize, identifier, relativePath, fileName, bin)
}

// UploadFileIn is UploadFile for an account: the folder path is rel below root, and every
// file of the upload is made through root.
func (s *FileUploadService) UploadFileIn(c echo.Context, root *os.Root, rel, path string, chunkNumber, chunkSize, currentChunkSize, totalChunks, totalSize int64, identifier, relativePath, fileName string, bin *multipart.FileHeader) error {
	return s.upload(c, root, rel, path, chunkNumber, chunkSize, currentChunkSize, totalChunks, totalSize, identifier, relativePath, fileName, bin)
}

// CancelUpload ends an upload into the folder path that will not go on, by the host's paths, and
// removes the file it was written to.
func (s *FileUploadService) CancelUpload(path, relativePath, identifier string) error {
	return s.cancel(hostFS{}, path, path, relativePath, identifier)
}

// CancelUploadIn is CancelUpload for an account: the folder path is rel below root.
func (s *FileUploadService) CancelUploadIn(root *os.Root, rel, path, relativePath, identifier string) error {
	return s.cancel(root, rel, path, relativePath, identifier)
}

// cancel removes the temporary file only of an upload this core has begun and not ended: one it
// does not know is only marked, so that a first chunk that comes late does not begin it.
func (s *FileUploadService) cancel(fsys uploadFS, base, path, relativePath, identifier string) error {
	s.lock.Lock()
	defer s.lock.Unlock()
	key := newUploadKey(identifier, path+"/"+relativePath)
	known, begun := s.uploadStatus.LoadOrStore(key, &FileInfo{init: true, cancelled: true})
	fileInfo := known.(*FileInfo)
	if !begun {
		s.forgetLater(key, fileInfo)
		return nil
	}
	if fileInfo.cancelled {
		return nil
	}
	if err := fsys.Remove(uploadTemp(base, relativePath, identifier)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err // still there: it can be cancelled again
	}
	fileInfo.cancelled, fileInfo.uploaded = true, nil
	s.forgetLater(key, fileInfo)
	return nil
}

// forgetLater drops a cancelled upload from the table after cancelledUploadKept.
func (s *FileUploadService) forgetLater(key uploadKey, cancelled *FileInfo) {
	time.AfterFunc(cancelledUploadKept, func() { s.uploadStatus.CompareAndDelete(key, cancelled) })
}

func (s *FileUploadService) upload(
	c echo.Context,
	fsys uploadFS,
	base string,
	path string,
	chunkNumber int64,
	chunkSize int64,
	currentChunkSize int64,
	totalChunks int64,
	totalSize int64,
	identifier string,
	relativePath string,
	fileName string,
	bin *multipart.FileHeader,
) error {
	// a client never sends more chunks than the size holds (its last chunk takes the remainder): more would size the table from nothing
	if totalChunks < 1 || totalChunks > maxChunks || chunkNumber < 1 || chunkNumber > totalChunks || chunkSize < 1 || totalSize < 0 || totalChunks > totalSize/chunkSize+1 {
		return ErrInvalidChunk
	}
	key := newUploadKey(identifier, path+"/"+relativePath)
	s.lock.Lock()
	fileInfoTemp, ok := s.uploadStatus.Load(key)
	var fileInfo *FileInfo
	if ok && fileInfoTemp.(*FileInfo).cancelled {
		s.lock.Unlock()
		return ErrUploadCancelled
	}
	// a chunk count unlike the first chunk's would index past what is recorded and leave the uploads locked
	if ok && int64(len(fileInfoTemp.(*FileInfo).uploaded)) != totalChunks {
		s.lock.Unlock()
		return ErrInvalidChunk
	}

	if relativePath != fileName {
		// uploaded file is folder
		folderPath := filepath.Dir(filepath.Join(base, relativePath))
		if _, err := fsys.Stat(folderPath); os.IsNotExist(err) {
			made := ufile.FirstMissing(fsys.Lstat, folderPath)
			err := fsys.MkdirAll(folderPath, os.ModePerm)
			if err != nil {
				s.lock.Unlock()
				return err
			}
			ufile.NewChown().ApplyDown(fsys, made, folderPath)
		}
	}

	temp := uploadTemp(base, relativePath, identifier)
	file, err := fsys.OpenFile(temp, os.O_WRONLY|os.O_CREATE, 0644)
	if err != nil {
		s.lock.Unlock()
		return err
	}
	defer file.Close()

	if !ok {
		// pre allocate file size, and drop what an older upload left in the .tmp
		if err := file.Truncate(totalSize); err != nil {
			file.Close()
			_ = fsys.Remove(temp) // not begun: nothing would remove it later
			s.lock.Unlock()
			return err
		}

		// file info init
		fileInfo = &FileInfo{
			init:             true,
			uploaded:         make([]bool, totalChunks),
			uploadedChunkNum: 0,
		}
		s.uploadStatus.Store(key, fileInfo)
	} else {
		fileInfo = fileInfoTemp.(*FileInfo)
	}
	s.lock.Unlock()

	_, err = file.Seek((chunkNumber-1)*chunkSize, io.SeekStart)
	if err != nil {
		return err
	}

	src, err := bin.Open()
	if err != nil {
		return err
	}
	defer src.Close()

	_, err = io.Copy(file, src)

	if err != nil {
		fmt.Println(err)
		return err
	}

	s.lock.Lock()
	defer s.lock.Unlock()
	if fileInfo.cancelled { // while this chunk was written
		return ErrUploadCancelled
	}
	// handle file after write a chunk
	// a chunk sent twice counts once, and ends nothing: its first copy did, or will
	if fileInfo.uploaded[chunkNumber-1] {
		return nil
	}
	fileInfo.uploadedChunkNum++
	fileInfo.uploaded[chunkNumber-1] = true

	// handle file after write all chunk
	if fileInfo.uploadedChunkNum == totalChunks {
		// the upload is over, done or not: a file that could not take its name is sent again from its first chunk
		s.uploadStatus.Delete(key)

		// the answer to the last chunk is the answer to the upload: it says when the file is not there
		err := file.Sync() // on disk before it takes the name: a power cut leaves no empty file there
		final := filepath.Join(base, relativePath)
		if _, before := fsys.Lstat(final); err == nil && before != nil { // a new file only: the owner set for Files' new files, by its descriptor
			ufile.NewChown().ApplyFile(file)
		}
		if closeErr := file.Close(); err == nil {
			err = closeErr
		}
		if err == nil {
			err = fsys.Rename(temp, final)
		}
		if err != nil {
			logger.Error("an upload could not take its name", zap.Error(err))
			_ = fsys.Remove(temp) // sent again, it is written whole again
			return err
		}
	}

	return nil
}
