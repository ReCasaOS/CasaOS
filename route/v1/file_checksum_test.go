//go:build linux

package v1

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"syscall"
	"testing"

	"github.com/labstack/echo/v4"
)

func checksumOf(t *testing.T, ctx context.Context, id, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v1/file/checksum?path="+q(path), nil).WithContext(ctx)
	req.Header.Set("user_id", id)
	rec := httptest.NewRecorder()
	if err := GetFileChecksum(echo.New().NewContext(req, rec)); err != nil {
		t.Fatal(err)
	}
	return rec
}

func TestFileChecksum(t *testing.T) {
	data := accountBox(t)
	content := []byte("hello checksum")
	if err := os.WriteFile(data+"/Kids/c.bin", content, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(data+"/Kids/fifo", 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(content)
	want := hex.EncodeToString(sum[:])

	// the owner (id 1) and an account in its own folder get the value
	for _, id := range []string{"1", "4"} {
		rec := checksumOf(t, context.Background(), id, data+"/Kids/c.bin")
		var res struct {
			Data struct {
				Checksum, Algorithm string
				Size                int
			}
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil || rec.Code != http.StatusOK || res.Data.Checksum != want || res.Data.Algorithm != "sha256" || res.Data.Size != len(content) {
			t.Errorf("user %s: %d %s, want %s", id, rec.Code, rec.Body.String(), want)
		}
	}

	for name, c := range map[string]struct {
		id, path string
		code     int
	}{
		"folder":                 {"1", data + "/Kids", http.StatusBadRequest},
		"missing":                {"1", data + "/Kids/none", http.StatusNotFound},
		"missing, as an account": {"4", data + "/Kids/none", http.StatusNotFound},
		"a FIFO":                 {"1", data + "/Kids/fifo", http.StatusBadRequest},
		"outside the roots":      {"1", data + "/../secret/key", http.StatusForbidden},
		"another account's":      {"4", data + "/Other/o.txt", http.StatusForbidden},
		"link out of its folder": {"4", data + "/Kids/out/o.txt", http.StatusForbidden},
		"no path":                {"1", "", http.StatusBadRequest},
	} {
		if rec := checksumOf(t, context.Background(), c.id, c.path); rec.Code != c.code {
			t.Errorf("%s: %d %s, want %d", name, rec.Code, rec.Body.String(), c.code)
		}
	}
}

func TestFileChecksumStopsWithTheRequestAndRunsOnePerAccount(t *testing.T) {
	data := accountBox(t)
	path := data + "/Kids/k.txt"

	gone, cancel := context.WithCancel(context.Background())
	cancel()
	if rec := checksumOf(t, gone, "1", path); rec.Body.Len() != 0 {
		t.Errorf("answered a closed request: %s", rec.Body.String())
	}
	if _, held := checksumBusy.Load("1"); held {
		t.Error("the slot of a cancelled checksum was not released")
	}

	checksumBusy.Store("1", struct{}{})
	defer checksumBusy.Delete("1")
	if rec := checksumOf(t, context.Background(), "1", path); rec.Code != http.StatusTooManyRequests {
		t.Errorf("second checksum of one account: %d, want 429", rec.Code)
	}
	if rec := checksumOf(t, context.Background(), "4", path); rec.Code != http.StatusOK {
		t.Errorf("another account: %d, want 200", rec.Code)
	}
}
