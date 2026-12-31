package route

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"syscall"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/ReCasaOS/CasaOS/pkg/fileaccess"
	"github.com/ReCasaOS/CasaOS/pkg/playback"
	"go.uber.org/zap"
)

// servePlayback answers with the HLS playlist of a video converted for the browser, or with
// one of its segments (?segment=n). filePath went through access.Check.
func servePlayback(w http.ResponseWriter, r *http.Request, access *fileaccess.Scope, filePath string) {
	refuse := func(status int, err error) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": err.Error()})
	}
	if r.Method != http.MethodGet {
		refuse(http.StatusMethodNotAllowed, errors.New("only GET"))
		return
	}
	switch err := playback.Ready(r.Context()); {
	case errors.Is(err, playback.ErrNoFFmpeg), errors.Is(err, playback.ErrOldFFmpeg):
		refuse(http.StatusNotImplemented, err)
		return
	case err != nil:
		if r.Context().Err() == nil {
			logger.Error("ffmpeg could not be started", zap.Error(err))
			refuse(http.StatusInternalServerError, errors.New("ffmpeg could not be started"))
		}
		return
	}
	var f *os.File
	var err error
	if access.User() {
		// through the root of the account's folder
		_, f, err = access.Pin(filePath)
	} else {
		// O_NONBLOCK: a pipe in the file's place does not hold the request
		f, err = os.OpenFile(filePath, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	}
	if err != nil {
		status := http.StatusForbidden
		if errors.Is(err, fs.ErrNotExist) {
			status = http.StatusNotFound
		}
		refuse(status, errors.New("the file cannot be opened"))
		return
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		refuse(http.StatusBadRequest, playback.ErrNotVideo)
		return
	}

	failed := func(err error) {
		switch {
		case r.Context().Err() != nil: // the player was closed, or went elsewhere in the video
		case errors.Is(err, playback.ErrNoSegment):
			refuse(http.StatusNotFound, playback.ErrNoSegment)
		case errors.Is(err, playback.ErrNotVideo):
			refuse(http.StatusUnprocessableEntity, playback.ErrNotVideo)
		case errors.Is(err, playback.ErrTooLong):
			refuse(http.StatusUnprocessableEntity, playback.ErrTooLong)
		case errors.Is(err, context.DeadlineExceeded):
			refuse(http.StatusGatewayTimeout, errors.New("the conversion took too long"))
		default:
			logger.Error("a video could not be converted", zap.String("path", filePath), zap.Error(err))
			refuse(http.StatusInternalServerError, errors.New("the video could not be converted"))
		}
	}
	query := r.URL.Query()
	w.Header().Set("Cache-Control", "no-store")
	if !query.Has("segment") {
		duration, err := playback.Duration(r.Context(), f)
		if err != nil {
			failed(err)
			return
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = w.Write([]byte(playback.Playlist(duration, url.Values{"path": {query.Get("path")}, "token": {query.Get("token")}})))
		return
	}
	n, err := strconv.Atoi(query.Get("segment"))
	if err != nil {
		failed(playback.ErrNoSegment)
		return
	}
	segment, err := playback.Segment(r.Context(), f, n)
	if err != nil {
		failed(err)
		return
	}
	w.Header().Set("Content-Type", "video/mp2t")
	w.Header().Set("Content-Length", strconv.Itoa(len(segment)))
	_, _ = w.Write(segment)
}
