// Package playback converts a video a browser cannot decode (H.265, MPEG-4 ASP...) to
// H.264 and AAC with the box's ffmpeg, as an HLS stream. Each segment is made when it is
// asked for, straight from the file: nothing is written to disk, a seek costs one segment,
// and a request the player gives up stops its ffmpeg.
package playback

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	segmentSeconds = 6.0
	// a last segment shorter than this may hold no frame at all: the one before it takes it
	minimumSeconds = 1.0
	// the length is what the file says of itself, and the playlist has a line for each segment
	maximumSeconds = 24 * 60 * 60.0
	probeTimeout   = 20 * time.Second
	segmentTimeout = 2 * time.Minute
	// what is left of a segment's time is for the processor
	gpuTimeout = 40 * time.Second
	renderNode     = "/dev/dri/renderD128"
	// Containers that hold their own media. Playlists (hls, concat, dash) are left out: one
	// named .mp4 would have ffmpeg look for files the caller did not ask for.
	formats = "mov,matroska,avi,mpegts,mpeg,flv,asf,ogg,rm,h264,hevc,mpegvideo,m4v"
)

// input is the file as ffmpeg gets it: the descriptor the core opened, read as it is. There is
// no path to look up again, or to read an option or a protocol in, and ffmpeg needs no right
// on the file. The fd: protocol came with ffmpeg 6.
var input = []string{"-format_whitelist", formats, "-protocol_whitelist", "fd", "-fd", "3", "-i", "fd:"}

var (
	ErrOldFFmpeg = errors.New("ffmpeg 6 or later is needed on this box")
	ErrNoFFmpeg  = errors.New("ffmpeg is not installed on this box")
	ErrNotVideo  = errors.New("not a video ffmpeg can read")
	ErrTooLong   = errors.New("the video is longer than a day")
	ErrNoSegment = errors.New("no such segment")

	// conversions at the same time, for the whole box; the others wait
	slots = make(chan struct{}, 2)
	// looks at ffmpeg or at the length of a file at the same time: apart, so that one does not wait for a conversion
	probes = make(chan struct{}, 4)
)

// readsDescriptors is set once ffmpeg was seen to know fd:. It is asked again until then, as
// ffmpeg may be installed or updated while the core runs.
var readsDescriptors atomic.Bool

// Ready says what the box lacks for a conversion: ErrNoFFmpeg, ErrOldFFmpeg, or nothing.
func Ready(ctx context.Context) error {
	for _, name := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(name); err != nil {
			return ErrNoFFmpeg
		}
	}
	if readsDescriptors.Load() {
		return nil
	}
	select {
	case probes <- struct{}{}:
		defer func() { <-probes }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if readsDescriptors.Load() {
		return nil // found while this one waited
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	out, err := run(ctx, nil, false, "ffmpeg", "-v", "error", "-protocols")
	if err != nil {
		return err
	}
	if !slices.Contains(strings.Fields(string(out)), "fd") {
		return ErrOldFFmpeg
	}
	readsDescriptors.Store(true)
	return nil
}

// Duration is the length of the video in seconds.
func Duration(ctx context.Context, f *os.File) (float64, error) {
	select {
	case probes <- struct{}{}:
		defer func() { <-probes }()
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	out, err := run(ctx, f, false, "ffprobe", append([]string{"-v", "error",
		"-select_streams", "V:0", "-show_entries", "stream=codec_name:format=duration", "-of", "json"}, input...)...)
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	if err != nil {
		return 0, fmt.Errorf("%w: %w", ErrNotVideo, err)
	}
	return parseDuration(out)
}

func parseDuration(out []byte) (float64, error) {
	var probe struct {
		Streams []struct{} `json:"streams"`
		Format  struct {
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if err := json.Unmarshal(out, &probe); err != nil {
		return 0, fmt.Errorf("%w: %w", ErrNotVideo, err)
	}
	seconds, err := strconv.ParseFloat(probe.Format.Duration, 64)
	if len(probe.Streams) == 0 || err != nil || !(seconds > 0) || math.IsInf(seconds, 0) {
		return 0, ErrNotVideo
	}
	if seconds > maximumSeconds {
		return 0, ErrTooLong
	}
	return seconds, nil
}

// segments is how many segments a video of that length has.
func segments(duration float64) int {
	n := int(duration / segmentSeconds)
	if duration-float64(n)*segmentSeconds >= minimumSeconds || n == 0 {
		n++
	}
	return n
}

// span is where segment n starts and how long it is.
func span(duration float64, n int) (start, length float64, err error) {
	last := segments(duration) - 1
	if n < 0 || n > last {
		return 0, 0, ErrNoSegment
	}
	start = float64(n) * segmentSeconds
	if n == last {
		return start, duration - start, nil
	}
	return start, segmentSeconds, nil
}

// Playlist is the HLS playlist of a video of that length. A segment is the address of the
// playlist, with the same query and segment=n.
func Playlist(duration float64, query url.Values) string {
	var b strings.Builder
	fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:0\n",
		int(math.Ceil(segmentSeconds+minimumSeconds)))
	each := url.Values{}
	for key, values := range query {
		each[key] = values
	}
	for n := range segments(duration) {
		_, length, _ := span(duration, n)
		each.Set("segment", strconv.Itoa(n))
		fmt.Fprintf(&b, "#EXTINF:%.6f,\n?%s\n", length, each.Encode())
	}
	b.WriteString("#EXT-X-ENDLIST\n")
	return b.String()
}

// Segment converts segment n to MPEG-TS, on the GPU when it can encode, else on the processor.
func Segment(ctx context.Context, f *os.File, n int) ([]byte, error) {
	duration, err := Duration(ctx, f)
	if err != nil {
		return nil, err
	}
	start, length, err := span(duration, n)
	if err != nil {
		return nil, err
	}

	select {
	case slots <- struct{}{}:
		defer func() { <-slots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	ctx, cancel := context.WithTimeout(ctx, segmentTimeout)
	defer cancel()
	if gpuEncodes() {
		gpu, done := context.WithTimeout(ctx, gpuTimeout)
		out, err := run(gpu, f, true, "ffmpeg", arguments(start, length, true)...)
		done()
		if err == nil && len(out) > 0 {
			return out, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	out, err := run(ctx, f, false, "ffmpeg", arguments(start, length, false)...)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err == nil && len(out) == 0 {
		err = ErrNotVideo
	}
	return out, err
}

// size fits the video in 1920x1080, or 1080x1920 when it is upright, never larger than it
// is; H.264 wants even sides (the thousandth is for a side that falls just short of one).
const size = `scale=w='max(2,trunc(iw*min(1,min(1920/max(iw,ih),1080/min(iw,ih)))/2+0.001)*2)'` +
	`:h='max(2,trunc(ih*min(1,min(1920/max(iw,ih),1080/min(iw,ih)))/2+0.001)*2)'`

func arguments(start, length float64, gpu bool) []string {
	seconds := func(v float64) string { return strconv.FormatFloat(v, 'f', 6, 64) }
	args := []string{"-v", "error", "-nostdin"}
	if gpu {
		// frames come back to memory, so a codec the GPU cannot decode falls back by itself
		args = append(args, "-vaapi_device", renderNode, "-hwaccel", "vaapi")
	}
	args = append(append(args, "-ss", seconds(start)), input...)
	args = append(args, "-t", seconds(length),
		"-map", "0:V:0", "-map", "0:a:0?", "-sn", "-dn")
	if gpu {
		args = append(args, "-vf", size+",format=nv12,hwupload", "-c:v", "h264_vaapi", "-qp", "23")
	} else {
		args = append(args, "-vf", size+",format=yuv420p", "-c:v", "libx264", "-preset", "veryfast", "-crf", "23",
			"-maxrate", "8M", "-bufsize", "16M")
	}
	// no B-frames: a segment starts at its own time, not a few frames before
	return append(args, "-bf", "0", "-c:a", "aac", "-ac", "2", "-b:a", "160k",
		"-output_ts_offset", seconds(start), "-muxdelay", "0", "-muxpreload", "0", "-f", "mpegts", "pipe:1")
}

// gpuEncodes tries one frame, once: a render node says nothing of the driver behind it.
var gpuEncodes = sync.OnceValue(func() bool {
	if _, err := os.Stat(renderNode); err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	_, err := run(ctx, nil, true, "ffmpeg", "-v", "error", "-nostdin", "-vaapi_device", renderNode,
		"-f", "lavfi", "-i", "color=size=320x240", "-frames:v", "1",
		"-vf", "format=nv12,hwupload", "-c:v", "h264_vaapi", "-f", "null", "-")
	return err == nil
})

// run is ffmpeg or ffprobe on f, confined (see confine); gpu gives it the render node.
func run(ctx context.Context, f *os.File, gpu bool, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if f != nil {
		// the offset is shared with whatever read the descriptor before
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return nil, err
		}
		cmd.ExtraFiles = []*os.File{f}
	}
	cmd.Dir, cmd.Env = "/", environment()
	cmd.WaitDelay = 5 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := confine(cmd, gpu); err != nil {
		return nil, err
	}
	err := cmd.Start()
	if errors.Is(err, exec.ErrNotFound) {
		return nil, ErrNoFFmpeg
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	limited := limit(cmd.Process.Pid)
	if limited != nil {
		_ = cmd.Process.Kill()
	}
	if err := cmd.Wait(); err != nil {
		said := strings.TrimSpace(stderr.String())
		if len(said) > 500 {
			said = said[:500]
		}
		return nil, fmt.Errorf("%s: %w: %s", name, errors.Join(err, limited), said)
	}
	return stdout.Bytes(), nil
}

// environment is what ffmpeg needs of the core's: where the programs are, and the choice of
// a VAAPI driver.
func environment() []string {
	kept := []string{}
	for _, name := range []string{"PATH", "LIBVA_DRIVER_NAME", "LIBVA_DRIVERS_PATH"} {
		if value, ok := os.LookupEnv(name); ok {
			kept = append(kept, name+"="+value)
		}
	}
	return kept
}
