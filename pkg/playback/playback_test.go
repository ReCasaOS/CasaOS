package playback

import (
	"context"
	"errors"
	"math"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestTheSegmentsCoverTheVideo(t *testing.T) {
	for duration, want := range map[float64]int{0.4: 1, 6: 1, 6.5: 1, 7: 2, 9.2: 2, 12: 2, 12.262: 2, 13.5: 3, 3600: 600} {
		if got := segments(duration); got != want {
			t.Errorf("%v s: %d segments, want %d", duration, got, want)
		}
		total := 0.0
		for n := range segments(duration) {
			start, length, err := span(duration, n)
			if err != nil || math.Abs(start-total) > 1e-6 || length <= 0 || length > segmentSeconds+minimumSeconds {
				t.Errorf("%v s, segment %d: %v + %v, %v", duration, n, start, length, err)
			}
			total += length
		}
		if math.Abs(total-duration) > 1e-6 {
			t.Errorf("%v s: the segments last %v", duration, total)
		}
		for _, n := range []int{-1, segments(duration)} {
			if _, _, err := span(duration, n); !errors.Is(err, ErrNoSegment) {
				t.Errorf("%v s, segment %d: %v", duration, n, err)
			}
		}
	}
}

func TestThePlaylistKeepsTheQuery(t *testing.T) {
	query := url.Values{"path": {"/DATA/a b&c\n#.mp4"}, "token": {"t"}}
	got := Playlist(9.2, query)
	if strings.Count(got, "#EXTINF:") != 2 || !strings.HasSuffix(got, "#EXT-X-ENDLIST\n") {
		t.Fatal(got)
	}
	for _, line := range strings.Split(got, "\n") {
		if !strings.HasPrefix(line, "?") {
			continue
		}
		values, err := url.ParseQuery(line[1:])
		if err != nil || values.Get("path") != query.Get("path") || values.Get("token") != "t" || values.Get("segment") == "" {
			t.Errorf("%q: %v, %v", line, values, err)
		}
	}
	if query.Has("segment") {
		t.Error("the caller's query was changed")
	}
}

func TestAFileWithoutAVideoHasNoDuration(t *testing.T) {
	for _, out := range []string{``, `{}`, `{"streams":[],"format":{"duration":"3"}}`, `{"streams":[{}],"format":{}}`, `{"streams":[{}],"format":{"duration":"N/A"}}`, `{"streams":[{}],"format":{"duration":"NaN"}}`} {
		if _, err := parseDuration([]byte(out)); !errors.Is(err, ErrNotVideo) {
			t.Errorf("%s: %v", out, err)
		}
	}
}

// With the real ffmpeg, where there is one.
func TestAVideoIsConverted(t *testing.T) {
	if err := Ready(context.Background()); err != nil || runtime.GOOS != "linux" {
		t.Skip("no ffmpeg for it here: ", err)
	}
	dir := t.TempDir()
	video := filepath.Join(dir, "v.mp4")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc=size=321x241:rate=15:duration=8",
		"-f", "lavfi", "-i", "sine=duration=8", "-pix_fmt", "yuv420p", "-c:v", "mpeg4", "-c:a", "aac", video).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	f, err := os.Open(video)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	for n := range 2 {
		segment, err := Segment(context.Background(), f, n)
		if err != nil {
			t.Fatal(err)
		}
		made := filepath.Join(dir, "s.ts")
		if err := os.WriteFile(made, segment, 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "stream=codec_name", "-of", "csv=p=0", made).Output()
		if err != nil || !strings.Contains(string(out), "h264") || !strings.Contains(string(out), "aac") {
			t.Errorf("segment %d: %s, %v", n, out, err)
		}
	}
	if _, err := Segment(context.Background(), f, 2); !errors.Is(err, ErrNoSegment) {
		t.Errorf("past the end: %v", err)
	}

	// a playlist that names another file is not followed
	list := filepath.Join(dir, "list.mp4")
	if err := os.WriteFile(list, []byte("ffconcat version 1.0\nfile v.mp4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := os.Open(list)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if _, err := Duration(context.Background(), l); !errors.Is(err, ErrNotVideo) {
		t.Errorf("a playlist: %v", err)
	}
}

func TestALengthNoVideoHasIsRefused(t *testing.T) {
	for duration, want := range map[string]error{"86400": nil, "86401": ErrTooLong, "1000000000": ErrTooLong} {
		if _, err := parseDuration([]byte(`{"streams":[{}],"format":{"duration":"` + duration + `"}}`)); !errors.Is(err, want) {
			t.Errorf("%s s: %v, want %v", duration, err, want)
		}
	}
}

func TestAProbeWaitsForItsTurn(t *testing.T) {
	for range cap(probes) {
		probes <- struct{}{}
	}
	defer func() {
		for range cap(probes) {
			<-probes
		}
	}()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Duration(ctx, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("%v, want the request's own end", err)
	}

	dir := t.TempDir()
	for _, name := range []string{"ffmpeg", "ffprobe"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\necho fd\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	was := readsDescriptors.Swap(false)
	defer readsDescriptors.Store(was)
	if err := Ready(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("the look at ffmpeg: %v, want the request's own end", err)
	}
}

// With the real ffmpeg, where there is one.
func TestTheVideoFitsIn1080p(t *testing.T) {
	if err := Ready(context.Background()); err != nil {
		t.Skip("no ffmpeg for it here: ", err)
	}
	for from, want := range map[string]string{
		"1920x1080": "1920,1080", "3840x2160": "1920,1080", "2560x1440": "1920,1080", "3840x2880": "1440,1080",
		"2000x2000": "1080,1080", "2160x3840": "1080,1920", "4096x1716": "1920,804", "321x241": "320,240", "640x480": "640,480",
	} {
		made := filepath.Join(t.TempDir(), "v.mp4")
		if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "color=size="+from, "-frames:v", "1",
			"-vf", size+",format=yuv420p", "-c:v", "libx264", "-preset", "ultrafast", made).CombinedOutput(); err != nil {
			t.Fatalf("%s: %v: %s", from, err, out)
		}
		out, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "stream=width,height", "-of", "csv=p=0", made).Output()
		if err != nil || strings.TrimSpace(string(out)) != want {
			t.Errorf("%s: %s, want %s, %v", from, out, want, err)
		}
	}
}

func TestWhatTheBoxLacks(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("nobody cannot run the programs of a test's folder")
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	was := readsDescriptors.Swap(false)
	defer readsDescriptors.Store(was)
	program := func(name, says string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\necho '"+says+"'\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	if err := Ready(context.Background()); !errors.Is(err, ErrNoFFmpeg) {
		t.Errorf("without ffmpeg: %v", err)
	}
	program("ffprobe", "")
	program("ffmpeg", "Input: file pipe")
	if err := Ready(context.Background()); !errors.Is(err, ErrOldFFmpeg) {
		t.Errorf("before ffmpeg 6: %v", err)
	}
	program("ffmpeg", "Input: fd file pipe")
	if err := Ready(context.Background()); err != nil {
		t.Errorf("updated while the core runs: %v", err)
	}
}
