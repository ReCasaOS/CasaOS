package httper

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"go.uber.org/zap/zapcore"
)

// rclone answers with what it was sent when it refuses it, and config/create is sent the cloud token: no reply is logged.
func TestTheRepliesOfRcloneAreNotLogged(t *testing.T) {
	const secret = "ya29.SECRET-ACCESS-TOKEN"
	socket := filepath.Join(t.TempDir(), "rclone.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var replies [][]byte
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		reply, _ := json.Marshal(map[string]any{"error": "refused", "input": r.PostForm})
		mu.Lock()
		replies = append(replies, reply)
		mu.Unlock()
		status := http.StatusOK
		if r.URL.Path == "/config/create" || r.PostForm.Get("mountPoint") == "/mnt/refused" {
			status = http.StatusInternalServerError
		}
		w.WriteHeader(status)
		_, _ = w.Write(reply)
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	previous := rcloneSocket
	rcloneSocket = socket
	t.Cleanup(func() { rcloneSocket = previous })

	var logs bytes.Buffer
	logger.LogInitWithWriterSyncers(zapcore.AddSync(&logs))

	if err := CreateConfig(map[string]string{"token": `{"access_token":"` + secret + `"}`}, "gd", "drive"); err == nil {
		t.Error("CreateConfig: no error for a refused config")
	}
	if err := Mount("/mnt/gd", "gd:"); err != nil {
		t.Errorf("Mount: %v", err)
	}
	if err := Unmount("/mnt/gd"); err != nil {
		t.Errorf("Unmount: %v", err)
	}
	if err := Unmount("/mnt/refused"); err == nil {
		t.Error("Unmount: no error for a refused unmount")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(replies) != 4 {
		t.Fatalf("%d calls reached rclone, want 4", len(replies))
	}
	logged := logs.String()
	if strings.Contains(logged, secret) {
		t.Errorf("the token is in the log:\n%s", logged)
	}
	for _, reply := range replies {
		if strings.Contains(logged, string(reply)) || strings.Contains(logged, base64.StdEncoding.EncodeToString(reply)) {
			t.Errorf("a reply of rclone is in the log: %s\n%s", reply, logged)
		}
	}
	if !strings.Contains(logged, `"status": 500`) && !strings.Contains(logged, `"status":500`) {
		t.Errorf("the refused config's status is not logged:\n%s", logged)
	}
}

func TestUseRcloneSocketFromEnv(t *testing.T) {
	previous := rcloneSocket
	t.Cleanup(func() {
		rcloneSocket = previous
	})

	t.Setenv("CASAOS_RCLONE_SOCKET", "")
	rcloneSocket = "/var/run/rclone/rclone.sock"
	UseRcloneSocketFromEnv()
	if rcloneSocket != "/var/run/rclone/rclone.sock" {
		t.Fatalf("empty env: %q", rcloneSocket)
	}

	if err := os.Unsetenv("CASAOS_RCLONE_SOCKET"); err != nil {
		t.Fatal(err)
	}
	rcloneSocket = "/var/run/rclone/rclone.sock"
	UseRcloneSocketFromEnv()
	if rcloneSocket != "/var/run/rclone/rclone.sock" {
		t.Fatalf("unset: %q", rcloneSocket)
	}

	t.Setenv("CASAOS_RCLONE_SOCKET", "/tmp/x.sock")
	UseRcloneSocketFromEnv()
	if rcloneSocket != "/tmp/x.sock" {
		t.Fatalf("set: %q", rcloneSocket)
	}
}

// A folder's listing is kept 72 hours, not rclone's 5 minutes (CasaOS#176), and the options rclone is sent are JSON it reads.
func TestAMountKeepsTheListingOfAFolder72Hours(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "rclone.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	sent := make(chan map[string]string, 1)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		sent <- map[string]string{"path": r.URL.Path, "vfsOpt": r.PostForm.Get("vfsOpt"), "mountPoint": r.PostForm.Get("mountPoint")}
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	previous := rcloneSocket
	rcloneSocket = socket
	t.Cleanup(func() { rcloneSocket = previous })

	if err := Mount("/mnt/gd", "gd:"); err != nil {
		t.Fatal(err)
	}
	got := <-sent
	var vfs struct {
		CacheMode    int
		DirCacheTime string
	}
	if err := json.Unmarshal([]byte(got["vfsOpt"]), &vfs); err != nil || got["path"] != "/mount/mount" || vfs.CacheMode != 3 || vfs.DirCacheTime != "72h" {
		t.Fatalf("%v %+v %v", got, vfs, err)
	}
}

// The "Shared with me" of a Google Drive is the same remote with shared_with_me, mounted read only (CasaOS#372),
// and a key of ours is set on a remote without a question and without a token refresh.
func TestSharedWithMeIsMountedReadOnlyAndAKeyIsSetQuietly(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "rclone.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	sent := make(chan map[string]string, 2)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		got := map[string]string{"path": r.URL.Path}
		for k := range r.PostForm {
			got[k] = r.PostForm.Get(k)
		}
		sent <- got
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	previous := rcloneSocket
	rcloneSocket = socket
	t.Cleanup(func() { rcloneSocket = previous })

	if err := MountSharedWithMe("/mnt/gd_shared", "gd"); err != nil {
		t.Fatal(err)
	}
	got := <-sent
	var vfs struct {
		CacheMode    int
		DirCacheTime string
		ReadOnly     bool
	}
	if err := json.Unmarshal([]byte(got["vfsOpt"]), &vfs); err != nil || got["path"] != "/mount/mount" || got["fs"] != "gd,shared_with_me:" ||
		got["mountPoint"] != "/mnt/gd_shared" || !vfs.ReadOnly || vfs.CacheMode != 3 || vfs.DirCacheTime != "72h" {
		t.Fatalf("%v %+v %v", got, vfs, err)
	}

	if err := UpdateConfig("gd", map[string]string{"shared_mount_point": "/mnt/gd_shared"}); err != nil {
		t.Fatal(err)
	}
	got = <-sent
	var parameters, opt map[string]any
	if json.Unmarshal([]byte(got["parameters"]), &parameters) != nil || json.Unmarshal([]byte(got["opt"]), &opt) != nil || got["path"] != "/config/update" || got["name"] != "gd" ||
		parameters["shared_mount_point"] != "/mnt/gd_shared" || parameters["config_refresh_token"] != "false" || opt["nonInteractive"] != true {
		t.Fatalf("%v", got)
	}
}
