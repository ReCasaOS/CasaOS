package v1

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"io/ioutil"
	"log"
	"net/http"
	"net/url"
	url2 "net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	cfile "github.com/ReCasaOS/CasaOS-Common/utils/file"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/ReCasaOS/CasaOS/model"
	"github.com/ReCasaOS/CasaOS/pkg/fileaccess"
	"github.com/ReCasaOS/CasaOS/pkg/fileroots"
	"github.com/gorilla/websocket"
	"github.com/labstack/echo/v4"
	"github.com/robfig/cron/v3"
	"github.com/tidwall/gjson"

	"github.com/ReCasaOS/CasaOS/pkg/utils"
	"github.com/ReCasaOS/CasaOS/pkg/utils/common_err"
	"github.com/ReCasaOS/CasaOS/pkg/utils/file"
	"github.com/ReCasaOS/CasaOS/service"
	model2 "github.com/ReCasaOS/CasaOS/service/model"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/h2non/filetype"
)

type ListReq struct {
	model.PageReq
	Path string `json:"path" form:"path"`
	// Refresh bool   `json:"refresh"`
}

type ObjResp struct {
	Name       string                 `json:"name"`
	Size       int64                  `json:"size"`
	IsDir      bool                   `json:"is_dir"`
	Modified   time.Time              `json:"modified"`
	Sign       string                 `json:"sign"`
	Thumb      string                 `json:"thumb"`
	Type       int                    `json:"type"`
	Path       string                 `json:"path"`
	Date       time.Time              `json:"date"`
	Extensions map[string]interface{} `json:"extensions"`
}
type FsListResp struct {
	Content  []ObjResp `json:"content"`
	Total    int64     `json:"total"`
	Readme   string    `json:"readme,omitempty"`
	Write    bool      `json:"write,omitempty"`
	Provider string    `json:"provider,omitempty"`
	Index    int       `json:"index"`
	Size     int       `json:"size"`
	// the names of the folder's entries that are there but cannot be read: not in content, nor in total
	Unreadable []string `json:"unreadable,omitempty"`
}

var (
	// 升级成 WebSocket 协议
	upgraderFile = websocket.Upgrader{
		// 允许CORS跨域请求
		CheckOrigin: func(r *http.Request) bool {
			return true
		},
	}
)

// @Summary 读取文件
// @Produce  application/json
// @Accept application/json
// @Tags file
// @Security ApiKeyAuth
// @Param path query string true "路径"
// @Success 200 {string} string "ok"
// @Router /file/read [get]
func GetFilerContent(ctx echo.Context) error {
	filePath := ctx.QueryParam("path")
	if len(filePath) == 0 {
		return ctx.JSON(common_err.CLIENT_ERROR, model.Result{
			Success: common_err.INVALID_PARAMS,
			Message: common_err.GetMsg(common_err.INVALID_PARAMS),
		})
	}
	done, err := pinned(ctx, &filePath)
	defer done()
	if err != nil {
		return outsideRoots(ctx, err)
	}
	if !file.Exists(filePath) {
		return ctx.JSON(common_err.SERVICE_ERROR, model.Result{
			Success: common_err.FILE_DOES_NOT_EXIST,
			Message: common_err.GetMsg(common_err.FILE_DOES_NOT_EXIST),
		})
	}
	// 文件读取任务是将文件内容读取到内存中。
	info, err := ioutil.ReadFile(filePath)
	if err != nil {
		return ctx.JSON(common_err.SERVICE_ERROR, model.Result{
			Success: common_err.FILE_READ_ERROR,
			Message: common_err.GetMsg(common_err.FILE_READ_ERROR),
			Data:    err.Error(),
		})
	}
	result := string(info)

	return ctx.JSON(common_err.SUCCESS, model.Result{
		Success: common_err.SUCCESS,
		Message: common_err.GetMsg(common_err.SUCCESS),
		Data:    result,
	})
}

func GetLocalFile(ctx echo.Context) error {
	path := ctx.QueryParam("path")
	if len(path) == 0 {
		return ctx.JSON(http.StatusOK, model.Result{
			Success: common_err.INVALID_PARAMS,
			Message: common_err.GetMsg(common_err.INVALID_PARAMS),
		})
	}
	if err := managed(ctx, fileaccess.Read, &path); err != nil {
		return outsideRoots(ctx, err)
	}
	if !file.Exists(path) {
		return ctx.JSON(http.StatusOK, model.Result{
			Success: common_err.FILE_DOES_NOT_EXIST,
			Message: common_err.GetMsg(common_err.FILE_DOES_NOT_EXIST),
		})
	}
	return ctx.File(path)
}

// @Summary download
// @Produce  application/json
// @Accept application/json
// @Tags file
// @Security ApiKeyAuth
// @Param format query string false "Compression format" Enums(zip,tar,targz)
// @Param files query string true "file list eg: filename1,filename2,filename3 "
// @Success 200 {string} string "ok"
// @Router /file/download [get]
func GetDownloadFile(ctx echo.Context) error {
	t := ctx.QueryParam("format")

	files := ctx.QueryParam("files")

	if len(files) == 0 {
		return ctx.JSON(common_err.CLIENT_ERROR, model.Result{
			Success: common_err.INVALID_PARAMS,
			Message: common_err.GetMsg(common_err.INVALID_PARAMS),
		})
	}
	list := strings.Split(files, ",")
	if access, err := scope(ctx); err != nil {
		return outsideRoots(ctx, err)
	} else if access.User() {
		return accountDownload(ctx, access, t, list)
	}
	for i := range list {
		if err := managed(ctx, fileaccess.Read, &list[i]); err != nil {
			return outsideRoots(ctx, err)
		}
	}
	for _, v := range list {
		if !file.Exists(v) {
			return ctx.JSON(common_err.SERVICE_ERROR, model.Result{
				Success: common_err.FILE_DOES_NOT_EXIST,
				Message: common_err.GetMsg(common_err.FILE_DOES_NOT_EXIST),
			})
		}
	}
	// handles only single files not folders and multiple files
	if len(list) == 1 {

		filePath := list[0]
		info, err := os.Stat(filePath)
		if err != nil {
			return ctx.JSON(http.StatusOK, model.Result{
				Success: common_err.FILE_DOES_NOT_EXIST,
				Message: common_err.GetMsg(common_err.FILE_DOES_NOT_EXIST),
			})
		}
		if !info.IsDir() {
			ctx.Response().Header().Set(echo.HeaderContentDisposition, "attachment; filename*=utf-8''"+url2.PathEscape(path.Base(filePath)))
			return ctx.File(filePath)
		}
	}

	extension, format, err := cfile.GetCompressionAlgorithm(t)
	if err != nil {
		return ctx.JSON(common_err.CLIENT_ERROR, model.Result{
			Success: common_err.INVALID_PARAMS,
			Message: common_err.GetMsg(common_err.INVALID_PARAMS),
		})
	}
	commonDir := file.CommonPrefix(filepath.Separator, list...)

	h := ctx.Response().Header()
	h.Set(echo.HeaderContentType, "application/octet-stream")
	h.Set(echo.HeaderContentDisposition, "attachment; filename*=utf-8''"+url.PathEscape("_"+filepath.Base(commonDir)+extension))
	h.Set("Cache-Control", "no-cache")

	// The request context ends when the client goes away, which stops the walk and the copy.
	err = cfile.WriteArchive(ctx.Request().Context(), ctx.Response(), format, commonDir, list)
	if err == nil {
		return nil
	}
	if !ctx.Response().Committed {
		// Nothing sent yet: answer with a JSON error, not a file to save.
		h.Del(echo.HeaderContentType)
		h.Del(echo.HeaderContentDisposition)
		h.Del("Cache-Control")
		return ctx.JSON(common_err.SERVICE_ERROR, model.Result{
			Success: common_err.SERVICE_ERROR,
			Message: common_err.GetMsg(common_err.SERVICE_ERROR),
			Data:    err.Error(),
		})
	}
	log.Printf("Failed to archive %v: %v", list, err)
	// Part of the archive is out: abort the connection so the browser reports a
	// failed download instead of saving a truncated file.
	panic(http.ErrAbortHandler)
}

func GetDownloadSingleFile(ctx echo.Context) error {
	filePath := ctx.QueryParam("path")
	if len(filePath) == 0 {
		return ctx.JSON(common_err.CLIENT_ERROR, model.Result{
			Success: common_err.INVALID_PARAMS,
			Message: common_err.GetMsg(common_err.INVALID_PARAMS),
		})
	}
	fileName := path.Base(filePath)
	done, err := pinned(ctx, &filePath)
	defer done()
	if err != nil {
		return outsideRoots(ctx, err)
	}
	// c.Header("Content-Disposition", "inline")
	ctx.Request().Header.Add("Content-Disposition", "attachment; filename*=utf-8''"+url2.PathEscape(fileName))

	fi, err := os.Open(filePath)
	if err != nil {
		panic(err)
	}

	// We only have to pass the file header = first 261 bytes
	buffer := make([]byte, 261)

	_, _ = fi.Read(buffer)

	kind, _ := filetype.Match(buffer)
	if kind != filetype.Unknown {
		ctx.Request().Header.Add("Content-Type", kind.MIME.Value)
	}
	node, err := os.Stat(filePath)
	// Set the Last-Modified header to the timestamp
	ctx.Request().Header.Add("Last-Modified", node.ModTime().UTC().Format(http.TimeFormat))

	knownSize := node.Size() >= 0
	if knownSize {
		ctx.Request().Header.Add("Content-Length", strconv.FormatInt(node.Size(), 10))
	}
	http.ServeContent(ctx.Response().Writer, ctx.Request(), fileName, node.ModTime(), fi)
	defer fi.Close()
	fileTmp, err := os.Open(filePath)
	if err != nil {
		return ctx.JSON(common_err.SERVICE_ERROR, model.Result{
			Success: common_err.FILE_DOES_NOT_EXIST,
			Message: common_err.GetMsg(common_err.FILE_DOES_NOT_EXIST),
		})
	}
	defer fileTmp.Close()

	return nil
}

// @Summary 获取目录列表
// @Produce  application/json
// @Accept application/json
// @Tags file
// @Security ApiKeyAuth
// @Param path query string false "路径"
// @Success 200 {string} string "ok"
// @Router /file/dirpath [get]
func DirPath(ctx echo.Context) error {
	var req ListReq
	path := ctx.QueryParam("path")
	req.Path = path
	req.Validate()
	// a directory above the roots ("/" for the dashboard's Root) lists only the way down to
	// them: the box's roots, or an account's folders
	access, err := scope(ctx)
	if err != nil {
		return outsideRoots(ctx, err)
	}
	roots := access.Listing()
	ancestor := roots.IsAncestor(req.Path)
	var info []model.Path
	var unreadable []string
	if !ancestor && access.User() {
		// an account's folder is read through its root
		if info, unreadable, err = accountListing(access, req.Path); err != nil {
			return outsideRoots(ctx, err)
		}
	} else {
		if !ancestor {
			if err := managed(ctx, fileaccess.Read, &req.Path); err != nil {
				return outsideRoots(ctx, err)
			}
		}
		if info, unreadable, err = service.MyService.System().GetDirPath(req.Path); err != nil {
			return ctx.JSON(common_err.SERVICE_ERROR, model.Result{Success: common_err.SERVICE_ERROR, Message: common_err.GetMsg(common_err.SERVICE_ERROR), Data: err.Error()})
		}
	}
	if ancestor {
		way := info[:0]
		for _, entry := range info {
			if roots.Leads(req.Path, filepath.Base(entry.Path)) {
				way = append(way, entry)
			}
		}
		info = way
		unreadable = slices.DeleteFunc(unreadable, func(name string) bool { return !roots.Leads(req.Path, name) })
	}
	shares := service.MyService.Shares().GetSharesList()
	sharesMap := make(map[string]string)
	for _, v := range shares {
		sharesMap[v.Path] = fmt.Sprint(v.ID)
	}
	// if len(info) <= (req.Page-1)*req.Size {
	// 	return ctx.JSON(common_err.CLIENT_ERROR, model.Result{Success: common_err.CLIENT_ERROR, Message: common_err.GetMsg(common_err.INVALID_PARAMS), Data: "page out of range"})
	// 	return
	// }
	forEnd := req.Index * req.Size
	if forEnd > len(info) {
		forEnd = len(info)
	}
	for i := (req.Index - 1) * req.Size; i < forEnd; i++ {
		if v, ok := sharesMap[info[i].Path]; ok {
			ex := make(map[string]interface{})
			shareEx := make(map[string]string)
			shareEx["shared"] = "true"
			shareEx["id"] = v
			ex["share"] = shareEx
			ex["mounted"] = false
			info[i].Extensions = ex
		}
	}
	if strings.HasPrefix(req.Path, "/mnt") || strings.HasPrefix(req.Path, "/media") {
		for i := (req.Index - 1) * req.Size; i < forEnd; i++ {
			ex := info[i].Extensions
			if ex == nil {
				ex = make(map[string]interface{})
			}
			mounted := service.IsMounted(info[i].Path)
			ex["mounted"] = mounted
			info[i].Extensions = ex
		}
	}
	// Hide the files or folders in operation
	fileQueue := make(map[string]string)
	service.FileQueueLock.Lock()
	for _, v := range service.OpStrArr {
		v, ok := service.FileQueue.Load(v)
		if !ok {
			continue
		}
		vt := v.(model.FileOperate)
		for _, i := range vt.Item {
			lastPath := i.From[strings.LastIndex(i.From, "/")+1:]
			fileQueue[vt.To+"/"+lastPath] = i.From
		}
	}
	service.FileQueueLock.Unlock()

	pathList := []ObjResp{}
	for i := (req.Index - 1) * req.Size; i < forEnd; i++ {
		if info[i].Name == ".temp" && info[i].IsDir {
			continue
		}
		if _, ok := fileQueue[info[i].Path]; !ok {
			t := ObjResp{}
			t.IsDir = info[i].IsDir
			t.Name = info[i].Name
			t.Modified = info[i].Date
			t.Date = info[i].Date
			t.Size = info[i].Size
			t.Path = info[i].Path
			t.Extensions = info[i].Extensions
			pathList = append(pathList, t)

		}
	}
	flist := FsListResp{
		Content: pathList,
		Total:   int64(len(info)),
		// Readme:   "",
		// Write:    true,
		// Provider: "local",
		Index:      req.Index,
		Size:       req.Size,
		Unreadable: unreadable,
	}
	return ctx.JSON(common_err.SUCCESS, model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS), Data: flist})
}

// @Summary rename file or dir
// @Produce  application/json
// @Accept application/json
// @Tags file
// @Security ApiKeyAuth
// @Param oldpath body string true "path of old"
// @Param newpath body string true "path of new"
// @Success 200 {string} string "ok"
// @Router /file/rename [put]
func RenamePath(ctx echo.Context) error {
	json := make(map[string]string)
	ctx.Bind(&json)
	op := json["old_path"]
	np := json["new_path"]
	if len(op) == 0 || len(np) == 0 {
		return ctx.JSON(common_err.CLIENT_ERROR, model.Result{Success: common_err.INVALID_PARAMS, Message: common_err.GetMsg(common_err.INVALID_PARAMS)})
	}
	if access, err := scope(ctx); err != nil {
		return outsideRoots(ctx, err)
	} else if access.User() {
		// both names in one folder of the account, renamed through its root
		root, from, err := rooted(ctx, fileaccess.Write, &op, true)
		if err != nil {
			return outsideRoots(ctx, err)
		}
		defer root.Close()
		folder, _ := access.FolderOf(op)
		if f, _ := access.FolderOf(np); f != folder {
			return outsideRoots(ctx, fileaccess.ErrPathNotRooted)
		}
		check := np
		if err := access.CheckEntries(&check); err != nil {
			return outsideRoots(ctx, err)
		}
		_, to := access.FolderOf(check)
		if service.IsMounted(op) {
			return ctx.JSON(common_err.SERVICE_ERROR, model.Result{Success: common_err.MOUNTED_DIRECTIORIES, Message: common_err.GetMsg(common_err.MOUNTED_DIRECTIORIES), Data: common_err.GetMsg(common_err.MOUNTED_DIRECTIORIES)})
		}
		code := accountRename(root, from, to)
		return ctx.JSON(common_err.SUCCESS, model.Result{Success: code, Message: common_err.GetMsg(code)})
	}
	if err := managedEntry(ctx, &op, &np); err != nil {
		return outsideRoots(ctx, err)
	}
	mounted := service.IsMounted(op)
	if mounted {
		return ctx.JSON(common_err.SERVICE_ERROR, model.Result{Success: common_err.MOUNTED_DIRECTIORIES, Message: common_err.GetMsg(common_err.MOUNTED_DIRECTIORIES), Data: common_err.GetMsg(common_err.MOUNTED_DIRECTIORIES)})
	}
	// each name through the root of its folder; renameat between them when they differ
	from, err := fileroots.OpenWrite(filepath.Dir(op))
	if err != nil {
		return ownerRefused(ctx, err)
	}
	defer from.Close()
	to := from
	if filepath.Dir(np) != filepath.Dir(op) {
		if to, err = fileroots.OpenWrite(filepath.Dir(np)); err != nil {
			return ownerRefused(ctx, err)
		}
		defer to.Close()
	}
	success, err := ownerRename(from, filepath.Base(op), to, filepath.Base(np))
	return ctx.JSON(common_err.SUCCESS, model.Result{Success: success, Message: common_err.GetMsg(success), Data: err})
}

// @Summary create folder
// @Produce  application/json
// @Accept  application/json
// @Tags file
// @Security ApiKeyAuth
// @Param path body string true "path of folder"
// @Success 200 {string} string "ok"
// @Router /file/mkdir [post]
func MkdirAll(ctx echo.Context) error {
	json := make(map[string]string)
	ctx.Bind(&json)
	path := json["path"]
	var code int
	if len(path) == 0 {
		return ctx.JSON(common_err.CLIENT_ERROR, model.Result{Success: common_err.INVALID_PARAMS, Message: common_err.GetMsg(common_err.INVALID_PARAMS)})
	}
	root, rel, err := rooted(ctx, fileaccess.Write, &path, false)
	if err != nil {
		return outsideRoots(ctx, err)
	}
	if root != nil {
		defer root.Close()
		code = accountMkdir(root, rel)
		return ctx.JSON(common_err.SUCCESS, model.Result{Success: code, Message: common_err.GetMsg(code)})
	}
	root, dir, err := fileroots.OpenWriteBelow(filepath.Dir(path))
	if err != nil {
		return ownerRefused(ctx, err)
	}
	defer root.Close()
	code = accountMkdir(root, fileroots.Rel(dir, path))
	return ctx.JSON(common_err.SUCCESS, model.Result{Success: code, Message: common_err.GetMsg(code)})
}

// @Summary create file
// @Produce  application/json
// @Accept  application/json
// @Tags file
// @Security ApiKeyAuth
// @Param path body string true "path of folder (path need to url encode)"
// @Success 200 {string} string "ok"
// @Router /file/create [post]
func PostCreateFile(ctx echo.Context) error {
	json := make(map[string]string)
	ctx.Bind(&json)
	path := json["path"]
	var code int
	if len(path) == 0 {
		return ctx.JSON(common_err.CLIENT_ERROR, model.Result{Success: common_err.INVALID_PARAMS, Message: common_err.GetMsg(common_err.INVALID_PARAMS)})
	}
	root, rel, err := rooted(ctx, fileaccess.Write, &path, false)
	if err != nil {
		return outsideRoots(ctx, err)
	}
	if root != nil {
		defer root.Close()
		code = accountCreate(root, rel)
		return ctx.JSON(common_err.SUCCESS, model.Result{Success: code, Message: common_err.GetMsg(code)})
	}
	root, dir, err := fileroots.OpenWriteBelow(filepath.Dir(path))
	if err != nil {
		return ownerRefused(ctx, err)
	}
	defer root.Close()
	code = accountCreate(root, fileroots.Rel(dir, path))
	return ctx.JSON(common_err.SUCCESS, model.Result{Success: code, Message: common_err.GetMsg(code)})
}

// @Summary upload file
// @Produce  application/json
// @Accept  application/json
// @Tags file
// @Security ApiKeyAuth
// @Param path formData string false "file path"
// @Param file formData file true "file"
// @Success 200 {string} string "ok"
// @Router /file/upload [get]
func GetFileUpload(ctx echo.Context) error {
	relative := ctx.QueryParam("relativePath")
	fileName := ctx.QueryParam("filename")
	chunkNumber := ctx.QueryParam("chunkNumber")
	totalChunks, _ := strconv.Atoi(utils.DefaultQuery(ctx, "totalChunks", "0"))
	path := ctx.QueryParam("path")
	target := path + "/" + relative
	if err := managed(ctx, fileaccess.Write, &path, &target); err != nil {
		return outsideRoots(ctx, err)
	}
	dirPath := ""
	root, dir, err := fileroots.OpenWriteBelow(path)
	if err != nil {
		return ownerRefused(ctx, err)
	}
	defer root.Close()
	if _, err := root.Stat(fileroots.Rel(dir, target)); err == nil {
		return ctx.JSON(http.StatusConflict, model.Result{Success: http.StatusConflict, Message: common_err.GetMsg(common_err.FILE_ALREADY_EXISTS)})
	}
	chunk, ok := chunkName(chunkNumber, totalChunks)
	if !ok {
		return ctx.JSON(http.StatusBadRequest, model.Result{Success: common_err.INVALID_PARAMS, Message: common_err.GetMsg(common_err.INVALID_PARAMS), Data: "chunkNumber must be a number from 1 to totalChunks"})
	}
	tempDir := chunksDir(path, fileName, ctx.QueryParam("identifier"), totalChunks)
	if fileName != relative {
		dirPath = strings.TrimSuffix(relative, fileName)
		tempDir += dirPath
	}
	// the chunks' folder: a `.temp` link planted in the folder must not lead out
	if err := managedTemp(ctx, tempDir); err != nil {
		return outsideRoots(ctx, err)
	}
	if dirPath != "" {
		root.MkdirAll(fileroots.Rel(dir, path+"/"+dirPath), 0o755)
	}
	tempDir += chunk
	if _, err := root.Stat(fileroots.Rel(dir, tempDir)); err == nil {
		return ctx.JSON(200, model.Result{Success: 200, Message: common_err.GetMsg(common_err.FILE_ALREADY_EXISTS)})
	}

	return ctx.JSON(204, model.Result{Success: 204, Message: common_err.GetMsg(common_err.SUCCESS)})
}

// @Summary upload file
// @Produce  application/json
// @Accept  multipart/form-data
// @Tags file
// @Security ApiKeyAuth
// @Param path formData string false "file path"
// @Param file formData file true "file"
// @Success 200 {string} string "ok"
// @Router /file/upload [post]
func PostFileUpload(ctx echo.Context) error {
	f, _, err := ctx.Request().FormFile("file")
	if err != nil {
		return ctx.JSON(http.StatusBadRequest, model.Result{Success: common_err.INVALID_PARAMS, Message: common_err.GetMsg(common_err.INVALID_PARAMS), Data: err.Error()})
	}
	defer f.Close()
	relative := ctx.FormValue("relativePath")
	fileName := ctx.FormValue("filename")
	totalChunks, _ := strconv.Atoi(utils.DefaultPostForm(ctx, "totalChunks", "0"))
	chunkNumber := ctx.FormValue("chunkNumber")
	dirPath := ""
	path := ctx.FormValue("path")
	// sizes a chunking client gives (simple-uploader does): each chunk is checked against them
	chunkSize, _ := strconv.ParseInt(ctx.FormValue("chunkSize"), 10, 64)
	totalSize, _ := strconv.ParseInt(ctx.FormValue("totalSize"), 10, 64)

	if len(path) == 0 {
		logger.Error("path should not be empty")
		return ctx.JSON(http.StatusBadRequest, model.Result{Success: common_err.INVALID_PARAMS, Message: common_err.GetMsg(common_err.INVALID_PARAMS)})
	}
	target := path + "/" + relative
	if err := managed(ctx, fileaccess.Write, &path, &target); err != nil {
		return outsideRoots(ctx, err)
	}
	// every file of the upload through the root of the folder (fileroots.OpenWriteBelow)
	root, dir, err := fileroots.OpenWriteBelow(path)
	if err != nil {
		return ownerRefused(ctx, err)
	}
	defer root.Close()
	rel := func(p string) string { return fileroots.Rel(dir, p) }
	tempDir := chunksDir(path, fileName, ctx.FormValue("identifier"), totalChunks)

	if fileName != relative {
		dirPath = strings.TrimSuffix(relative, fileName)
		tempDir += dirPath
	}
	// the chunks' folder: a `.temp` link planted in the folder must not lead out
	if err := managedTemp(ctx, tempDir); err != nil {
		return outsideRoots(ctx, err)
	}
	if dirPath != "" {
		folder := rel(path + "/" + dirPath)
		made := file.FirstMissing(root.Lstat, folder)
		if err := root.MkdirAll(folder, 0o755); err != nil {
			logger.Error("error when trying to create `"+path+"/"+dirPath+"`", zap.Error(err))
			return ctx.JSON(http.StatusInternalServerError, model.Result{Success: common_err.SERVICE_ERROR, Message: err.Error()})
		}
		file.NewChown().ApplyDown(root, made, folder)
	}

	path += "/" + relative

	if totalChunks > 1 {
		chunkNumber, ok := chunkName(chunkNumber, totalChunks)
		if !ok {
			return ctx.JSON(http.StatusBadRequest, model.Result{Success: common_err.INVALID_PARAMS, Message: common_err.GetMsg(common_err.INVALID_PARAMS), Data: "chunkNumber must be a number from 1 to totalChunks"})
		}
		if _, err := root.Stat(rel(tempDir + chunkNumber)); err == nil { // followed as before: a link out is refused below
			if err := root.RemoveAll(rel(tempDir + chunkNumber)); err != nil {
				logger.Error("error when trying to remove existing `"+tempDir+chunkNumber+"`", zap.Error(err))
				return ctx.JSON(http.StatusInternalServerError, model.Result{Success: common_err.SERVICE_ERROR, Message: err.Error()})
			}
		}
		if err := root.MkdirAll(rel(tempDir), 0o755); err != nil {
			logger.Error("error when trying to create `"+tempDir+"`", zap.Error(err))
			return ctx.JSON(http.StatusInternalServerError, model.Result{Success: common_err.SERVICE_ERROR, Message: err.Error()})
		}

		// the chunk itself: a link planted at its name is neither followed out (fileroots) nor
		// read into the file (the assembly takes regular files only)
		if err := managedTemp(ctx, tempDir+chunkNumber); err != nil {
			return outsideRoots(ctx, err)
		}
		// written under a name of its own (made new, never through a link) and given its chunk's
		// name once whole: a chunk in flight is never counted, nor two copies of it written into one
		if err := writeChunk(root, rel(tempDir), chunkNumber, f); err != nil {
			logger.Error("error when trying to write to `"+tempDir+chunkNumber+"`", zap.Error(err))
			return ctx.JSON(http.StatusInternalServerError, model.Result{Success: common_err.SERVICE_ERROR, Message: err.Error()})
		}

		// shortcut: one lock for every chunked v1 upload (the dashboard uploads through v2); a lock per folder if this path gets busy
		chunkAssembly.Lock()
		defer chunkAssembly.Unlock()
		if chunksComplete(root, rel(tempDir), totalChunks, chunkSize, totalSize) {
			chunks := file.ChunksReaderIn(root, rel(tempDir), totalChunks)
			err := writeUploaded(root, rel(path), chunks)
			chunks.Close()
			if linkRefused(err) {
				return ownerRefused(ctx, err)
			}
			if err != nil {
				logger.Error("error when trying to assemble the chunks under `"+tempDir+"`", zap.Error(err))
				return ctx.JSON(http.StatusInternalServerError, model.Result{Success: common_err.SERVICE_ERROR, Message: err.Error()})
			}
			// gone before the lock is let go: a last chunk answered at the same time assembles nothing twice
			if err := root.RemoveAll(rel(tempDir)); err != nil {
				logger.Error("error when trying to remove `"+tempDir+"`", zap.Error(err))
			}
		}
	} else {
		if err := writeUploaded(root, rel(path), f); linkRefused(err) {
			return ownerRefused(ctx, err)
		} else if err != nil {
			logger.Error("error when trying to write to `"+path+"`", zap.Error(err))
			return ctx.JSON(http.StatusInternalServerError, model.Result{Success: common_err.SERVICE_ERROR, Message: common_err.GetMsg(common_err.SERVICE_ERROR), Data: err.Error()})
		}
	}
	return ctx.JSON(http.StatusOK, model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS)})
}

// writeUploaded writes the uploaded file name below root from r: a temporary file renamed into
// place, so an upload cut short leaves the old file whole.
func writeUploaded(root *os.Root, name string, r io.Reader) error {
	if _, err := file.SameFolderTarget(root, name); err == nil {
		// an existing file keeps its mode and its other names, and its owner unless one is set for Files' new files
		return file.ReplaceFileIn(root, name, r, file.NewChown())
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	made := file.FirstMissing(root.Lstat, filepath.Dir(name)) // the folders the write makes on its way
	if err := file.WriteFileAtomicIn(root, name, r, 0o644); err != nil {
		return err
	}
	// a new file only, and the folders made for it: the owner set for Files' new files
	if c := file.NewChown(); made == "" {
		c.Apply(root, name)
	} else {
		c.ApplyDown(root, made, name)
	}
	return nil
}

// chunkAssembly keeps two chunks of one upload from assembling it at once.
var chunkAssembly sync.Mutex

// chunksDir is an upload's chunk folder: named after the file, the client's identifier for the
// upload when it sends one, and the chunk count.
func chunksDir(path, fileName, identifier string, totalChunks int) string {
	name := fileName
	if identifier != "" {
		name += "\x00" + identifier
	}
	return filepath.Join(path, ".temp", file.GetHashByContent([]byte(name))+strconv.Itoa(totalChunks)) + "/"
}

// writeChunk writes chunk number of the upload in dir below root from r.
func writeChunk(root *os.Root, dir, number string, r io.Reader) error {
	random := make([]byte, 6)
	if _, err := rand.Read(random); err != nil {
		return err
	}
	part := filepath.Join(dir, number+"."+hex.EncodeToString(random)+".part")
	out, err := root.OpenFile(part, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer root.Remove(part)  // nothing left to remove once renamed
	_, err = io.Copy(out, r) // recommend to use https://github.com/iceber/iouring-go for faster copy
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return root.Rename(part, filepath.Join(dir, number))
}

// chunksComplete says whether every chunk of the upload is written whole: a regular file, of the
// size the client gave when it gave one (its last chunk takes the remainder).
func chunksComplete(root *os.Root, dir string, total int, chunkSize, totalSize int64) bool {
	for n := 1; n <= total; n++ {
		info, err := root.Lstat(filepath.Join(dir, strconv.Itoa(n)))
		if err != nil || !info.Mode().IsRegular() {
			return false
		}
		if chunkSize > 0 && totalSize > 0 {
			want := chunkSize
			if n == total {
				want = totalSize - int64(total-1)*chunkSize
			}
			if info.Size() != want {
				return false
			}
		}
	}
	return true
}

// chunkName is a chunk's file name in the upload's temporary folder: only a number from 1 to totalChunks, so it never leads out of it
func chunkName(raw string, totalChunks int) (string, bool) {
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > totalChunks {
		return "", false
	}
	return strconv.Itoa(n), true
}

func PostFileOctet(ctx echo.Context) error {
	content_length := ctx.Request().ContentLength
	if content_length <= 0 || content_length > 1024*1024*1024*2*1024 {
		log.Printf("content_length error\n")
		return ctx.JSON(http.StatusBadRequest, model.Result{Success: common_err.CLIENT_ERROR, Message: common_err.GetMsg(common_err.CLIENT_ERROR), Data: "content_length error"})
	}
	content_type_, has_key := ctx.Request().Header["Content-Type"]
	if !has_key {
		log.Printf("Content-Type error\n")
		return ctx.JSON(http.StatusBadRequest, model.Result{Success: common_err.CLIENT_ERROR, Message: common_err.GetMsg(common_err.CLIENT_ERROR), Data: "Content-Type error"})
	}
	if len(content_type_) != 1 {
		log.Printf("Content-Type count error\n")
		return ctx.JSON(http.StatusBadRequest, model.Result{Success: common_err.CLIENT_ERROR, Message: common_err.GetMsg(common_err.CLIENT_ERROR), Data: "Content-Type count error"})
	}
	content_type := content_type_[0]
	const BOUNDARY string = "; boundary="
	loc := strings.Index(content_type, BOUNDARY)
	if loc == -1 {
		log.Printf("Content-Type error, no boundary\n")
		return ctx.JSON(http.StatusBadRequest, model.Result{Success: common_err.CLIENT_ERROR, Message: common_err.GetMsg(common_err.CLIENT_ERROR), Data: "Content-Type error, no boundary"})
	}
	boundary := []byte(content_type[(loc + len(BOUNDARY)):])
	log.Printf("[%s]\n\n", boundary)
	read_data := make([]byte, 1024*24)
	var read_total int = 0
	for {
		file_header, file_data, err := file.ParseFromHead(read_data, read_total, append(boundary, []byte("\r\n")...), ctx.Request().Body)
		if err != nil {
			log.Printf("%v", err)
		}
		log.Printf("file :%s\n", file_header)
		//
		//os.OpenFile(path, os.O_WRONLY|os.O_CREATE, 0o644)
		target := file_header["path"] + "/" + file_header["filename"]
		if err := managed(ctx, fileaccess.Write, &target); err != nil {
			return outsideRoots(ctx, err)
		}
		// through the root of its folder, as every write of the owner
		root, dir, err := fileroots.OpenWriteBelow(filepath.Dir(target))
		if err != nil {
			return ownerRefused(ctx, err)
		}
		f, err := root.OpenFile(fileroots.Rel(dir, target), os.O_WRONLY|os.O_CREATE, 0o644)
		root.Close()
		if err != nil {
			log.Printf("create file fail:%v\n", err)
			return ownerRefused(ctx, err)
		}
		f.Write(file_data)
		file_data = nil

		temp_data, reach_end, err := file.ReadToBoundary(boundary, ctx.Request().Body, f)
		f.Close()
		if err != nil {
			log.Printf("%v\n", err)
		}
		if reach_end {
			break
		} else {
			copy(read_data[0:], temp_data)
			read_total = len(temp_data)
			continue
		}
	}
	return ctx.JSON(http.StatusOK, model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS)})
}

// @Summary copy or move file
// @Produce  application/json
// @Accept  application/json
// @Tags file
// @Security ApiKeyAuth
// @Param body body model.FileOperate true "type:move,copy"
// @Success 200 {string} string "ok"
// @Router /file/operate [post]
func PostOperateFileOrDir(ctx echo.Context) error {
	list := model.FileOperate{}
	ctx.Bind(&list)

	// a delete or another kind of task has its own route and its own checks
	if len(list.Item) == 0 || list.Type != "copy" && list.Type != "move" {
		return ctx.JSON(common_err.CLIENT_ERROR, model.Result{Success: common_err.INVALID_PARAMS, Message: common_err.GetMsg(common_err.INVALID_PARAMS)})
	}
	if err := policy(ctx, fileaccess.Write, &list.To); err != nil {
		return outsideRoots(ctx, err)
	}
	// a copy reads its sources; a move takes them away, a write
	fromIntent := fileaccess.Read
	if list.Type == "move" {
		fromIntent = fileaccess.Write
	}
	for i := range list.Item {
		// a move takes the entry away: never a root (or a folder above one), as a delete or a rename
		if list.Type == "move" {
			entry := list.Item[i].From
			if err := policyEntry(ctx, &entry); err != nil {
				return outsideRoots(ctx, err)
			}
		}
		if err := policy(ctx, fromIntent, &list.Item[i].From); err != nil {
			return outsideRoots(ctx, err)
		}
	}
	list.To = filepath.Clean(list.To)
	for i := range list.Item {
		list.Item[i].From = filepath.Clean(list.Item[i].From)
		// onto itself, into itself or over its own folder: the copy never ends, the overwrite and the move remove the source
		if file.Overlap(list.Item[i].From, list.To) {
			return ctx.JSON(http.StatusConflict, model.Result{Success: common_err.SOURCE_DES_SAME, Message: common_err.GetMsg(common_err.SOURCE_DES_SAME)})
		}
	}

	var total int64 = 0
	for i := 0; i < len(list.Item); i++ {

		// an account's source is measured through its folder's root
		size, err := measured(ctx, list.Item[i].From)
		if err != nil {
			continue
		}
		list.Item[i].Size = size
		total += size
		if list.Type == "move" {
			mounted := service.IsMounted(list.Item[i].From)
			if mounted {
				return ctx.JSON(common_err.SERVICE_ERROR, model.Result{Success: common_err.MOUNTED_DIRECTIORIES, Message: common_err.GetMsg(common_err.MOUNTED_DIRECTIORIES), Data: common_err.GetMsg(common_err.MOUNTED_DIRECTIORIES)})
			}
		}
	}

	list.TotalSize = total
	list.ProcessedSize = 0
	// an account's task reads its folders again when it runs, and runs inside them
	if access, err := scope(ctx); err == nil && access.User() {
		list.Account = ctx.Request().Header.Get("user_id")
	}

	queueFileTask(list)

	return ctx.JSON(common_err.SUCCESS, model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS)})
}

// queueFileTask puts the task at the end of the copy and move queue, starting the queue when
// it was empty, and gives its id.
func queueFileTask(list model.FileOperate) string {
	uid := uuid.NewString()
	service.FileQueueLock.Lock()
	service.FileQueue.Store(uid, list)
	service.OpStrArr = append(service.OpStrArr, uid)
	if len(service.OpStrArr) == 1 {
		go service.ExecOpFile()
		go service.CheckFileStatus()

		go service.MyService.Notify().SendFileOperateNotify(false)

	}
	service.FileQueueLock.Unlock()
	return uid
}

// queueDelete deletes paths for good as a task of the queue (CasaOS#335), once the route has
// checked them: the dashboard follows it like a copy, and the folder shown is read again
// when it ends. account is "" for the owner.
func queueDelete(ctx echo.Context, paths []string, account string) error {
	for _, p := range paths {
		if !filepath.IsAbs(p) || filepath.Clean(p) == "/" { // "" would be the service's own folder
			return ctx.JSON(common_err.CLIENT_ERROR, model.Result{Success: common_err.INVALID_PARAMS, Message: common_err.GetMsg(common_err.INVALID_PARAMS)})
		}
	}
	list := model.FileOperate{Type: "delete", To: filepath.Dir(paths[0]), Account: account}
	for _, p := range paths {
		list.Item = append(list.Item, model.FileItem{From: filepath.Clean(p)})
	}
	id := queueFileTask(list)
	return ctx.JSON(common_err.SUCCESS, model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS), Data: id})
}

// notDeleted answers a delete that failed: a disk is mounted there, or else the reason, in the
// message too, which is what the dashboard shows (an entry the disk cannot read, CasaOS#364).
func notDeleted(ctx echo.Context, err error) error {
	code, message := common_err.FILE_DELETE_ERROR, common_err.GetMsg(common_err.FILE_DELETE_ERROR)+": "+err.Error()
	if errors.Is(err, file.ErrHoldsMountPoint) {
		code, message = common_err.MOUNTED_DIRECTIORIES, common_err.GetMsg(common_err.MOUNTED_DIRECTIORIES)
	}
	return ctx.JSON(common_err.SERVICE_ERROR, model.Result{Success: code, Message: message, Data: err.Error()})
}

// @Summary delete file
// @Produce  application/json
// @Accept  application/json
// @Tags file
// @Security ApiKeyAuth
// @Param body body string true "paths eg ["/a/b/c","/d/e/f"]"
// @Param to_trash query bool false "move to the trash of each disk instead of deleting"
// @Param as_task query bool false "delete for good as a task of the copy and move queue, answered at once with its id"
// @Success 200 {string} string "ok"
// @Router /file/delete [delete]
func DeleteFile(ctx echo.Context) error {
	paths := []string{}
	ctx.Bind(&paths)
	if len(paths) == 0 {
		return ctx.JSON(common_err.CLIENT_ERROR, model.Result{Success: common_err.INVALID_PARAMS, Message: common_err.GetMsg(common_err.INVALID_PARAMS)})
	}
	//	path := ctx.QueryParam("path")

	//	paths := strings.Split(path, ",")
	if access, err := scope(ctx); err != nil {
		return outsideRoots(ctx, err)
	} else if access.User() {
		return accountDelete(ctx, paths)
	}
	for i := range paths {
		if err := managedEntry(ctx, &paths[i]); err != nil {
			return outsideRoots(ctx, err)
		}
	}
	for _, v := range paths {
		mounted := service.IsMounted(v)
		if mounted {
			return ctx.JSON(common_err.SERVICE_ERROR, model.Result{Success: common_err.MOUNTED_DIRECTIORIES, Message: common_err.GetMsg(common_err.MOUNTED_DIRECTIORIES), Data: common_err.GetMsg(common_err.MOUNTED_DIRECTIORIES)})
		}
	}
	if ctx.QueryParam("to_trash") == "true" {
		return moveToTrash(ctx, paths)
	}
	if ctx.QueryParam("as_task") == "true" {
		for _, v := range paths {
			if err := file.CheckNoMountPoint(v); err != nil {
				return notDeleted(ctx, err)
			}
		}
		return queueDelete(ctx, paths, "")
	}

	for _, v := range paths {
		if err := service.DeleteForOwner(ctx.Request().Context(), v); linkRefused(err) {
			return ownerRefused(ctx, err)
		} else if err != nil {
			return notDeleted(ctx, err)
		}
	}

	return ctx.JSON(common_err.SUCCESS, model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS)})
}

// @Summary update file
// @Produce  application/json
// @Accept  application/json
// @Tags file
// @Security ApiKeyAuth
// @Param path body string true "path"
// @Param content body string true "content"
// @Success 200 {string} string "ok"
// @Router /file/update [put]
func PutFileContent(ctx echo.Context) error {
	fi := model.FileUpdate{}
	ctx.Bind(&fi)

	// path := ctx.FormValue("path")
	// content := ctx.FormValue("content")
	root, rel, err := rooted(ctx, fileaccess.Write, &fi.FilePath, false)
	if err != nil {
		return outsideRoots(ctx, err)
	}
	if root != nil {
		defer root.Close()
		if err := accountSave(root, rel, []byte(fi.FileContent)); err != nil {
			return ctx.JSON(common_err.SERVICE_ERROR, model.Result{Success: common_err.SERVICE_ERROR, Message: common_err.GetMsg(common_err.SERVICE_ERROR), Data: err.Error()})
		}
		return ctx.JSON(common_err.SUCCESS, model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS)})
	}
	if !file.Exists(fi.FilePath) {
		return ctx.JSON(common_err.SERVICE_ERROR, model.Result{Success: common_err.FILE_ALREADY_EXISTS, Message: common_err.GetMsg(common_err.FILE_ALREADY_EXISTS)})
	}
	// through the root of its folder: a link is followed to a file of that folder only
	root, err = fileroots.OpenWrite(filepath.Dir(fi.FilePath))
	if err != nil {
		return ownerRefused(ctx, err)
	}
	defer root.Close()
	err = file.ReplaceFileIn(root, filepath.Base(fi.FilePath), strings.NewReader(fi.FileContent), nil)
	if errors.Is(err, file.ErrLinkOutOfFolder) {
		return outsideRoots(ctx, err)
	}
	if err != nil {
		return ctx.JSON(common_err.SERVICE_ERROR, model.Result{Success: common_err.SERVICE_ERROR, Message: common_err.GetMsg(common_err.SERVICE_ERROR), Data: err.Error()})
	}
	return ctx.JSON(common_err.SUCCESS, model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS)})
}

// @Summary image thumbnail/original image
// @Produce  application/json
// @Accept  application/json
// @Tags file
// @Security ApiKeyAuth
// @Param path query string true "path"
// @Param type query string false "original,thumbnail" Enums(original,thumbnail)
// @Success 200 {string} string "ok"
// @Router /file/image [get]
func GetFileImage(ctx echo.Context) error {
	t := ctx.QueryParam("type")
	path := ctx.QueryParam("path")
	name := path
	done, err := pinned(ctx, &path)
	defer done()
	if err != nil {
		return outsideRoots(ctx, err)
	}
	if !file.Exists(path) {
		return ctx.JSON(common_err.SERVICE_ERROR, model.Result{Success: common_err.FILE_ALREADY_EXISTS, Message: common_err.GetMsg(common_err.FILE_ALREADY_EXISTS)})
	}
	if t == "thumbnail" {
		f, err := file.GetImageNamed(path, name, 100, 0)
		if err != nil {
			return ctx.JSON(common_err.SERVICE_ERROR, model.Result{Success: common_err.SERVICE_ERROR, Message: common_err.GetMsg(common_err.SERVICE_ERROR), Data: err.Error()})
		}
		ctx.Response().Writer.Write(f)
	}
	f, err := os.Open(path)
	if err != nil {
		return ctx.JSON(common_err.SERVICE_ERROR, model.Result{Success: common_err.SERVICE_ERROR, Message: common_err.GetMsg(common_err.SERVICE_ERROR), Data: err.Error()})
	}
	defer f.Close()
	data, err := ioutil.ReadAll(f)
	if err != nil {
		return ctx.JSON(common_err.SERVICE_ERROR, model.Result{Success: common_err.SERVICE_ERROR, Message: common_err.GetMsg(common_err.SERVICE_ERROR), Data: err.Error()})
	}
	ctx.Response().Writer.Write(data)
	return nil
}

func DeleteOperateFileOrDir(ctx echo.Context) error {
	service.CancelFileOperate(ctx.Param("id"))

	go service.MyService.Notify().SendFileOperateNotify(true)
	return ctx.JSON(common_err.SUCCESS, model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS)})
}

func GetSize(ctx echo.Context) error {
	json := make(map[string]string)
	ctx.Bind(&json)
	path := json["path"]
	size, err := measured(ctx, path)
	if errors.Is(err, errNotMeasured) {
		return outsideRoots(ctx, err)
	}
	if err != nil {
		return ctx.JSON(common_err.SERVICE_ERROR, model.Result{Success: common_err.SERVICE_ERROR, Message: common_err.GetMsg(common_err.SERVICE_ERROR), Data: err.Error()})
	}
	return ctx.JSON(common_err.SUCCESS, model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS), Data: size})
}

func GetFileCount(ctx echo.Context) error {
	json := make(map[string]string)
	ctx.Bind(&json)
	path := json["path"]
	done, err := pinned(ctx, &path)
	defer done()
	if err != nil {
		return outsideRoots(ctx, err)
	}
	list, err := ioutil.ReadDir(path)
	if err != nil {
		return ctx.JSON(common_err.SERVICE_ERROR, model.Result{Success: common_err.SERVICE_ERROR, Message: common_err.GetMsg(common_err.SERVICE_ERROR), Data: err.Error()})
	}
	return ctx.JSON(common_err.SUCCESS, model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS), Data: len(list)})
}

type CenterHandler struct {
	// 广播通道，有数据则循环每个用户广播出去
	broadcast chan []byte
	// 注册通道，有用户进来 则推到用户集合map中
	register chan *Client
	// 注销通道，有用户关闭连接 则将该用户剔出集合map中
	unregister chan *Client
	// 用户集合，每个用户本身也在跑两个协程，监听用户的读、写的状态
	clients map[string]*Client
	// mu guards clients and Client.left
	mu sync.RWMutex
}

type Client struct {
	handler *CenterHandler
	conn    *websocket.Conn
	// 每个用户自己的循环跑起来的状态监控
	send         chan []byte
	left         bool         // send is closed
	ID           string       `json:"id"`
	IP           string       `json:"ip"`
	Name         service.Name `json:"name"`
	RtcSupported bool         `json:"rtcSupported"`
	TimerId      int          `json:"timerId"`
	LastBeat     time.Time    `json:"lastBeat"`
}

type PeerModel struct {
	ID           string       `json:"id"`
	Name         service.Name `json:"name"`
	RtcSupported bool         `json:"rtcSupported"`
}

func ConnectWebSocket(ctx echo.Context) error {
	peerId := ctx.QueryParam("peer")
	writer := ctx.Response().Writer
	request := ctx.Request()
	key := uuid.NewString()
	// peerModel := service.MyService.Peer().GetPeerByUserAgent(ctx.Request().UserAgent())
	peerModel := model2.PeerDriveDBModel{}
	name := service.GetName(request)
	conn, err := upgraderFile.Upgrade(writer, request, writer.Header())
	if err != nil {
		log.Println(err)
		return nil // the upgrader has answered
	}
	client := &Client{handler: &handler, conn: conn, send: make(chan []byte, 256), ID: service.GetPeerId(request, key), IP: service.GetIP(request), Name: name, RtcSupported: true, TimerId: 0, LastBeat: time.Now()}
	if peerId != "" || len(peerModel.ID) > 0 {
		if len(peerModel.ID) == 0 {
			peerModel = service.MyService.Peer().GetPeerByID(peerId)
		}
		if len(peerModel.ID) > 0 {
			key = peerId
			client.ID = peerModel.ID
			client.Name = service.GetNameByDB(peerModel)
		}
	}
	list := service.MyService.Peer().GetPeers()
	if len(peerModel.ID) == 0 {
		peerModel.ID = key
		peerModel.DisplayName = name.DisplayName
		peerModel.DeviceName = name.DeviceName
		peerModel.Model = name.Model
		peerModel.OS = name.OS
		peerModel.Browser = name.Browser
		peerModel.UserAgent = ctx.Request().UserAgent()
		peerModel.IP = client.IP
		service.MyService.Peer().CreatePeer(&peerModel)
		list = append(list, peerModel)
	}

	// Read by the server alone (service/socket.go): the page keeps its own copy in
	// localStorage. Secure only over https: most boxes are reached over plain http.
	cookie := http.Cookie{
		Name:     "peerid",
		Value:    key,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   ctx.Scheme() == "https",
	}
	http.SetCookie(writer, &cookie)
	if len(list) > 10 {
		kickoutList := []Client{}
		count := len(list) - 10
		for i := len(list) - 1; count > 0 && i > -1; i-- {
			if handler.client(list[i].ID) == nil {
				count--
				kickoutList = append(kickoutList, Client{ID: list[i].ID, Name: service.GetNameByDB(list[i]), IP: list[i].IP})
				service.MyService.Peer().DeletePeer(list[i].ID)
			}
		}
		// if len(kickoutList) > 0 {
		// 	other := make(map[string]interface{})
		// 	other["type"] = "kickout"
		// 	other["peers"] = kickoutList
		// 	otherBy, err := json.Marshal(other)
		// 	fmt.Println(err)
		// 	client.handler.broadcast <- otherBy
		// }
	}
	list = service.MyService.Peer().GetPeers()
	if len(list) > 10 {
		fmt.Println("解决完后依然有溢出", list)
	}
	currentPeer := PeerModel{ID: client.ID, Name: client.Name, RtcSupported: client.RtcSupported}
	pmsg := make(map[string]interface{})
	pmsg["type"] = "peer-joined"
	pmsg["peer"] = currentPeer
	pby, err := json.Marshal(pmsg)
	fmt.Println(err)
	client.handler.broadcast <- pby
	clients := []PeerModel{}
	handler.mu.RLock()
	for _, v := range handler.clients {
		clients = append(clients, PeerModel{ID: v.ID, Name: v.Name, RtcSupported: v.RtcSupported})
	}
	handler.mu.RUnlock()

	other := make(map[string]interface{})
	other["type"] = "peers"
	other["peers"] = clients
	otherBy, err := json.Marshal(other)
	fmt.Println(err)
	client.send <- otherBy

	client.send <- []byte(`{"type":"ping"}`)

	data := make(map[string]string)
	data["displayName"] = client.Name.DisplayName
	data["deviceName"] = client.Name.DeviceName
	data["id"] = client.ID
	msg := make(map[string]interface{})
	msg["type"] = "display-name"
	msg["message"] = data
	by, _ := json.Marshal(msg)
	client.send <- by

	// registered once its first messages are queued: from then on only the handler, under its lock, sends to it
	// 推给监控中心注册到用户集合中
	handler.register <- client

	// 每个 client 都挂起 2 个新的协程，监控读、写状态
	go client.writePump()
	go client.readPump()
	return ctx.JSON(common_err.SUCCESS, model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS)})
}

var handler = CenterHandler{
	broadcast:  make(chan []byte),
	register:   make(chan *Client),
	unregister: make(chan *Client),
	clients:    make(map[string]*Client),
}

func init() {
	// 起个协程跑起来，监听注册、注销、消息 3 个 channel
	go handler.monitoring()

	crontab := cron.New(cron.WithSeconds()) // 精确到秒
	// 定义定时器调用的任务函数

	task := func() {
		handler.broadcast <- []byte(`{"type":"ping"}`)
	}
	// 定时任务
	spec := "*/30 * * * * ?" // cron表达式，每五秒一次
	// 添加定时任务,
	crontab.AddFunc(spec, task)
	// 启动定时器
	crontab.Start()
}

func (c *Client) writePump() {
	defer func() {
		c.handler.unregister <- c

		c.conn.Close()
	}()
	for {
		// 广播推过来的新消息，马上通过websocket推给自己
		message, ok := <-c.send
		if !ok {
			return
		}
		fmt.Println("推送消息", string(message), "1")
		if err := c.conn.WriteMessage(websocket.TextMessage, message); err != nil {
			return
		}
	}
}

// 读，监听客户端是否有推送内容过来服务端
func (c *Client) readPump() {
	defer func() {
		c.handler.unregister <- c
		c.conn.Close()
	}()
	for {
		// 循环监听是否该用户是否要发言
		_, message, err := c.conn.ReadMessage()
		if err != nil {
			// 异常关闭的处理
			if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseAbnormalClosure) {
				log.Printf("error: %v", err)
			}
			c.handler.broadcast <- []byte(`{"type":"peer-left","peerId":"` + c.ID + `"}`)
			break
		}
		// 要的话，推给广播中心，广播中心再推给每个用户

		t := gjson.GetBytes(message, "type")
		if t.String() == "disconnect" {
			c.handler.unregister <- c
			c.conn.Close()
			// clients := []Client{}
			// list := service.MyService.Peer().GetPeers()
			// for _, v := range list {
			// 	if _, ok := handler.clients[v.ID]; ok {
			// 		clients = append(clients, *handler.clients[v.ID])
			// 	} else {
			// 		clients = append(clients, Client{ID: v.ID, Name: service.GetNameByDB(v), IP: v.IP, Offline: true})
			// 	}
			// }
			// other := make(map[string]interface{})
			// other["type"] = "peers"
			// other["peers"] = clients
			// otherBy, err := json.Marshal(other)
			// fmt.Println(err)
			c.handler.broadcast <- []byte(`{"type":"peer-left","peerId":"` + c.ID + `"}`)
			// c.handler.broadcast <- otherBy
			break
		} else if t.String() == "pong" {
			c.LastBeat = time.Now()
			continue
		}
		to := gjson.GetBytes(message, "to")

		if len(to.String()) > 0 {
			data := map[string]interface{}{}
			json.Unmarshal(message, &data)
			data["sender"] = c.ID
			delete(data, "to")
			message, err = json.Marshal(data)
			c.handler.send(to.String(), message)
			continue
		}

		c.handler.broadcast <- message
	}
}

func (ch *CenterHandler) monitoring() {
	for {
		select {
		// 注册，新用户连接过来会推进注册通道，这里接收推进来的用户指针
		case client := <-ch.register:
			ch.mu.Lock()
			ch.clients[client.ID] = client
			ch.mu.Unlock()
			// 注销，关闭连接或连接异常会将用户推出群聊
		case client := <-ch.unregister:
			ch.mu.Lock()
			if ch.clients[client.ID] == client { // not the newer connection of the same peer
				delete(ch.clients, client.ID)
			}
			if !client.left { // both pumps unregister: close once, and its writePump ends
				client.left = true
				close(client.send)
			}
			ch.mu.Unlock()
			// 消息，监听到有新消息到来
		case message := <-ch.broadcast:
			println("消息来了，message：" + string(message))
			// 推送给每个用户的通道，每个用户都有跑协程起了writePump的监听
			ch.mu.RLock()
			for _, client := range ch.clients {
				trySend(client, message)
			}
			ch.mu.RUnlock()
		}
	}
}

// client is the connected client of the peer id, nil when there is none.
func (ch *CenterHandler) client(id string) *Client {
	ch.mu.RLock()
	defer ch.mu.RUnlock()
	return ch.clients[id]
}

// send queues message for the connected client of the peer id, if any.
func (ch *CenterHandler) send(id string, message []byte) {
	ch.mu.RLock()
	defer ch.mu.RUnlock()
	if c := ch.clients[id]; c != nil {
		trySend(c, message)
	}
}

// trySend queues message for c, a client in clients with mu held: only then is its send open. A client that does not keep up misses the message rather than block everyone.
func trySend(c *Client, message []byte) {
	select {
	case c.send <- message:
	default:
	}
}

func GetPeers(ctx echo.Context) error {
	peers := service.MyService.Peer().GetPeers()
	for i := 0; i < len(peers); i++ {
		if handler.client(peers[i].ID) != nil {
			peers[i].Online = true
		}
	}
	return ctx.JSON(common_err.SUCCESS, model.Result{Success: common_err.SUCCESS, Message: common_err.GetMsg(common_err.SUCCESS), Data: peers})
}
