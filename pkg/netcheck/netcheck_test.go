package netcheck

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// release serves a release's files: install.sh, components.lock and the dashboard's package, the
// latter two through handler when set.
func release(t *testing.T, pkg http.HandlerFunc) (*httptest.Server, Sources) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/install/v0.5.1/install.sh", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "bytes=0-65535" {
			t.Errorf("the installer is asked with Range %q", r.Header.Get("Range"))
		}
		for name := range r.Header {
			if name != "Range" && name != "User-Agent" && name != "Accept-Encoding" {
				t.Errorf("the probe sends a header of its own: %s", name)
			}
		}
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte(strings.Repeat("#", 64<<10)))
	})
	mux.HandleFunc("/install/v0.5.1/components.lock", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("CASAOS_RELEASE_TAG=v0.5.1\nCASAOS_UI_TAG=v0.4.9\nCASAOS_TAG=v0.4.1\n"))
	})
	mux.HandleFunc("/install/v0.5.1/old.lock", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("CASAOS_TAG=v0.4.1\nCASAOS_UI_TAG=latest\n"))
	})
	if pkg == nil {
		pkg = func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(make([]byte, 1<<20)) } // Range ignored: 1 MiB
	}
	mux.HandleFunc("/ui/v0.4.9/linux-all-casaos-v0.4.9.tar.gz", pkg)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, Sources{
		Installer:   srv.URL + "/install/v0.5.1/install.sh",
		Lock:        srv.URL + "/install/v0.5.1/components.lock",
		PackageBase: srv.URL + "/ui/",
	}
}

func short(t *testing.T) {
	t.Helper()
	timeout, headers := ProbeTimeout, SlowHeaders
	ProbeTimeout, SlowHeaders = 500*time.Millisecond, 300*time.Millisecond
	t.Cleanup(func() { ProbeTimeout, SlowHeaders = timeout, headers })
}

func TestOK(t *testing.T) {
	short(t)
	srv, src := release(t, nil)
	r := Check(context.Background(), srv.Client(), src)
	if r.Status != OK || r.Reason != "" || len(r.Probes) != 2 {
		t.Fatalf("got %+v", r)
	}
	if r.Probes[1].Name != "packages" || r.Probes[1].Status != OK {
		t.Fatalf("the package is not probed: %+v", r.Probes[1])
	}
}

func TestSlowRate(t *testing.T) {
	short(t)
	srv, src := release(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusPartialContent)
		for range 8 { // 32 KiB in 400 ms: 80 KiB/s, under a raised floor
			_, _ = w.Write(make([]byte, 4<<10))
			w.(http.Flusher).Flush()
			time.Sleep(50 * time.Millisecond)
		}
	})
	floor := MinRate
	MinRate = 1 << 20
	t.Cleanup(func() { MinRate = floor })
	r := Check(context.Background(), srv.Client(), src)
	if r.Status != Slow || !strings.Contains(r.Reason, "KB/s") {
		t.Fatalf("got %+v", r)
	}
}

func TestSlowHeaders(t *testing.T) {
	short(t)
	srv, src := release(t, func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(350 * time.Millisecond)
		_, _ = w.Write([]byte("x"))
	})
	r := Check(context.Background(), srv.Client(), src)
	if r.Status != Slow || !strings.Contains(r.Reason, "to answer") {
		t.Fatalf("got %+v", r)
	}
}

func TestStalledBody(t *testing.T) {
	short(t)
	srv, src := release(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(make([]byte, 2<<10))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	r := Check(context.Background(), srv.Client(), src)
	if r.Status != Slow || !strings.Contains(r.Reason, "sent only") {
		t.Fatalf("got %+v", r)
	}
}

func TestTimeout(t *testing.T) {
	short(t)
	srv, src := release(t, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	start := time.Now()
	r := Check(context.Background(), srv.Client(), src)
	if r.Status != Unreachable || !strings.Contains(r.Reason, "no answer in") {
		t.Fatalf("got %+v", r)
	}
	if time.Since(start) > 3*ProbeTimeout {
		t.Fatalf("the check took %s", time.Since(start))
	}
}

func TestUnreachable(t *testing.T) {
	short(t)
	srv, src := release(t, nil)
	srv.Close()
	r := Check(context.Background(), http.DefaultClient, src)
	if r.Status != Unreachable || r.Probes[0].Status != Unreachable || !strings.Contains(r.Reason, "does not answer") {
		t.Fatalf("got %+v", r)
	}
}

func TestNotFound(t *testing.T) {
	short(t)
	srv, src := release(t, http.NotFound)
	r := Check(context.Background(), srv.Client(), src)
	if r.Status != Unreachable || !strings.Contains(r.Reason, "answered 404") {
		t.Fatalf("got %+v", r)
	}
}

func TestRedirect(t *testing.T) {
	short(t)
	assets := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(make([]byte, 64<<10))
	}))
	defer assets.Close()
	srv, src := release(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, strings.Replace(assets.URL, "127.0.0.1", "localhost", 1)+"/asset", http.StatusFound)
	})
	r := Check(context.Background(), srv.Client(), src)
	if r.Status != OK || r.Probes[1].Final != "localhost" || r.Probes[1].Host != "127.0.0.1" {
		t.Fatalf("got %+v", r)
	}
}

func TestLockWithoutPackage(t *testing.T) {
	short(t)
	srv, src := release(t, nil)
	src.Lock = srv.URL + "/install/v0.5.1/old.lock" // no CASAOS_UI_TAG= of a release
	r := Check(context.Background(), srv.Client(), src)
	if r.Status != Unreachable || !strings.Contains(r.Reason, "names no dashboard package") {
		t.Fatalf("got %+v", r)
	}
}

// Without a Lock (an installer of its own, which downloads what it chooses), the installer alone.
func TestInstallerAlone(t *testing.T) {
	_, src := release(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) })
	src.Lock = ""
	r := Check(context.Background(), http.DefaultClient, src)
	if r.Status != OK || len(r.Probes) != 1 || r.Probes[0].Name != "installer" {
		t.Fatalf("got %+v", r)
	}
}
