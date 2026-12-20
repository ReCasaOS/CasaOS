package monitors

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type change struct {
	id, name, reason string
	since            time.Time
	down             bool
}

// newHub is a hub under a temporary root that may read the loopback, its clock and the changes it told.
func newHub(t *testing.T) (*Hub, *time.Time, *[]change) {
	t.Helper()
	h := New(t.TempDir())
	now := time.Date(2026, 12, 4, 14, 0, 0, 0, time.UTC)
	h.Now = func() time.Time { return now }
	h.client = func(bool) *http.Client {
		return &http.Client{Timeout: 2 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	var told []change
	h.Changed = func(id, name, reason string, since time.Time, down bool) {
		told = append(told, change{id, name, reason, since, down})
	}
	return h, &now, &told
}

// server answers the status *code holds.
func server(t *testing.T, code *atomic.Int32) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if c := int(code.Load()); c == http.StatusFound {
			w.Header().Set("Location", "/login")
			w.WriteHeader(c)
		} else {
			w.WriteHeader(c)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

// put writes the addresses without the read a Create starts.
func put(t *testing.T, h *Hub, monitors ...Monitor) {
	t.Helper()
	if err := h.save(monitors); err != nil {
		t.Fatal(err)
	}
}

func only(t *testing.T, h *Hub) View {
	t.Helper()
	views, err := h.List()
	if err != nil || len(views) != 1 {
		t.Fatalf("%v %v", views, err)
	}
	return views[0]
}

func TestCheckRefusesWhatIsNotAnAddressToWatch(t *testing.T) {
	for _, m := range []Monitor{
		{Name: "", URL: "http://nas.lan"},
		{Name: strings.Repeat("a", 61), URL: "http://nas.lan"},
		{Name: "a\nb", URL: "http://nas.lan"},
		{Name: "a", URL: ""},
		{Name: "a", URL: "nas.lan"},
		{Name: "a", URL: "ftp://nas.lan"},
		{Name: "a", URL: "http://"},
		{Name: "a", URL: "http://me:secret@nas.lan"},
		{Name: "a", URL: "http://nas.lan/#top"},
		{Name: "a", URL: "http://nas.lan/\x00"},
		{Name: "a", URL: "http://nas.lan/" + strings.Repeat("a", 2048)},
	} {
		if err := check(&m); !errors.Is(err, ErrInvalid) {
			t.Errorf("%+v: %v", m, err)
		}
	}
	m := Monitor{Name: "  Immich ", URL: " https://nas.lan:2283/api/server/ping?key=1 "}
	if err := check(&m); err != nil || m.Name != "Immich" || m.URL != "https://nas.lan:2283/api/server/ping?key=1" {
		t.Fatalf("%+v %v", m, err)
	}
}

func TestAnAddressIsAddedChangedAndRemoved(t *testing.T) {
	h, _, _ := newHub(t)
	var code atomic.Int32
	code.Store(200)
	s := server(t, &code)
	v, err := h.Create(Monitor{ID: "ignored", Name: "Immich", URL: s.URL})
	if err != nil || !idPattern.MatchString(v.ID) || v.Status != Pending {
		t.Fatalf("%+v %v", v, err)
	}
	// it is read at once, without waiting for the minute
	for i := 0; only(t, h).Status != Up; i++ {
		if i > 200 {
			t.Fatal("not read")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if info, err := os.Stat(h.path()); err != nil || info.Mode().Perm()&0o077 != 0 && os.PathSeparator == '/' {
		t.Fatalf("%v %v", info, err)
	}
	// a new name keeps the state; a new address starts it anew
	if v, err = h.Update(v.ID, Monitor{Name: "Photos", URL: s.URL}); err != nil || v.Name != "Photos" || v.Status != Up {
		t.Fatalf("%+v %v", v, err)
	}
	if v, err = h.Update(v.ID, Monitor{Name: "Photos", URL: s.URL + "/other"}); err != nil || v.Status != Pending {
		t.Fatalf("%+v %v", v, err)
	}
	if _, err := h.Update("nope0000", Monitor{Name: "a", URL: s.URL}); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if _, err := h.Update(v.ID, Monitor{Name: "a", URL: "nas"}); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	if err := h.Delete(v.ID); err != nil {
		t.Fatal(err)
	}
	if err := h.Delete(v.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if views, err := h.List(); err != nil || len(views) != 0 {
		t.Fatalf("%v %v", views, err)
	}
}

func TestTwentyAddressesAtMost(t *testing.T) {
	h, _, _ := newHub(t)
	var all []Monitor
	for range maxMonitors {
		all = append(all, Monitor{ID: newID(), Name: "a", URL: "http://192.0.2.1"})
	}
	put(t, h, all...)
	if _, err := h.Create(Monitor{Name: "a", URL: "http://192.0.2.1"}); !errors.Is(err, ErrInvalid) || err.Error() != "20 addresses at most" {
		t.Fatal(err)
	}
}

func TestDownAfterThreeFailedReadsAndUpAtTheFirstAnswer(t *testing.T) {
	h, now, told := newHub(t)
	var code atomic.Int32
	code.Store(200)
	m := Monitor{ID: "ab12cd34", Name: "Immich", URL: server(t, &code).URL}
	put(t, h, m)
	if v := only(t, h); v.Status != Pending || v.Checked != nil {
		t.Fatalf("%+v", v)
	}
	h.pass(context.Background())
	up := *now
	if v := only(t, h); v.Status != Up || v.Code != 200 || v.Error != "" || !v.Since.Equal(up) || !v.Checked.Equal(up) {
		t.Fatalf("%+v", v)
	}

	code.Store(503)
	*now = now.Add(time.Minute)
	first := *now
	h.pass(context.Background())
	*now = now.Add(time.Minute)
	h.pass(context.Background())
	// two failed reads: the last read is shown, the address is not down yet, nothing is told
	if v := only(t, h); v.Status != Up || v.Code != 503 || v.Error != "the address answered 503" || !v.Since.Equal(up) || len(*told) != 0 {
		t.Fatalf("%+v %v", v, *told)
	}
	*now = now.Add(time.Minute)
	h.pass(context.Background())
	// the outage is dated from its first failed read
	if v := only(t, h); v.Status != Down || !v.Since.Equal(first) {
		t.Fatalf("%+v", v)
	}
	*now = now.Add(time.Minute)
	h.pass(context.Background())
	if len(*told) != 1 || (*told)[0] != (change{"ab12cd34", "Immich", "the address answered 503", first, true}) {
		t.Fatalf("%v", *told)
	}

	code.Store(302)
	*now = now.Add(time.Minute)
	h.pass(context.Background())
	// a redirect is an answer, and it is not followed
	if v := only(t, h); v.Status != Up || v.Code != 302 || v.Error != "" || !v.Since.Equal(*now) {
		t.Fatalf("%+v", v)
	}
	if len(*told) != 2 || (*told)[1] != (change{"ab12cd34", "Immich", "", first, false}) {
		t.Fatalf("%v", *told)
	}
}

func TestAnAddressThatNeverAnsweredGoesDownToo(t *testing.T) {
	h, _, told := newHub(t)
	var code atomic.Int32
	code.Store(401)
	put(t, h, Monitor{ID: "ab12cd34", Name: "NAS", URL: server(t, &code).URL})
	for range downAfter - 1 {
		h.pass(context.Background())
	}
	if v := only(t, h); v.Status != Pending || v.Code != 401 {
		t.Fatalf("%+v", v)
	}
	h.pass(context.Background())
	if v := only(t, h); v.Status != Down || len(*told) != 1 || !(*told)[0].down {
		t.Fatalf("%+v %v", v, *told)
	}
}

func TestAFailedReadSoonAfterTheStartIsShownButMakesNoOutage(t *testing.T) {
	h, now, told := newHub(t)
	var code atomic.Int32
	code.Store(503)
	put(t, h, Monitor{ID: "ab12cd34", Name: "NAS", URL: server(t, &code).URL})
	// read at once, not five minutes later: Run is stopped as soon as that read is recorded, before its first tick
	// (a Run that waited for its tick ends at the deadline with nothing read)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go func() {
		for ctx.Err() == nil && only(t, h).Checked == nil {
			time.Sleep(5 * time.Millisecond)
		}
		cancel()
	}()
	h.Run(ctx)
	if v := only(t, h); v.Status != Pending || v.Code != 503 || v.Checked == nil {
		t.Fatalf("%+v", v)
	}
	for range downAfter {
		h.pass(context.Background())
	}
	if v := only(t, h); v.Status != Pending || len(*told) != 0 {
		t.Fatalf("%+v %v", v, *told)
	}
	// an address that answers says so at once
	code.Store(200)
	h.pass(context.Background())
	if v := only(t, h); v.Status != Up {
		t.Fatalf("%+v", v)
	}
	// after the grace, failures count again
	code.Store(503)
	*now = now.Add(startGrace)
	for range downAfter {
		h.pass(context.Background())
	}
	if v := only(t, h); v.Status != Down || len(*told) != 1 {
		t.Fatalf("%+v %v", v, *told)
	}
}

func TestNothingIsReadWhilePaused(t *testing.T) {
	h, _, _ := newHub(t)
	var code atomic.Int32
	code.Store(200)
	put(t, h, Monitor{ID: "ab12cd34", Name: "NAS", URL: server(t, &code).URL})
	h.Paused = func() bool { return true }
	h.pass(context.Background())
	if v := only(t, h); v.Status != Pending || v.Checked != nil {
		t.Fatalf("%+v", v)
	}
}

func TestAReadOfAnAddressChangedMeanwhileIsDropped(t *testing.T) {
	h, _, _ := newHub(t)
	m := Monitor{ID: "ab12cd34", Name: "NAS", URL: "http://192.0.2.1"}
	put(t, h, Monitor{ID: m.ID, Name: "NAS", URL: "http://192.0.2.2"})
	h.record(m, 200, 5, "")
	if v := only(t, h); v.Status != Pending {
		t.Fatalf("%+v", v)
	}
	put(t, h)
	h.record(m, 200, 5, "")
	if len(h.states) != 0 {
		t.Fatal("a state for an address that is gone")
	}
}

func TestTheBoxItselfIsNotRead(t *testing.T) {
	h, _, _ := newHub(t)
	h.client = New("").client // the real, guarded one
	var code atomic.Int32
	code.Store(200)
	put(t, h, Monitor{ID: "ab12cd34", Name: "Me", URL: server(t, &code).URL})
	h.pass(context.Background())
	if v := only(t, h); v.Code != 0 || !strings.HasPrefix(v.Error, "refused: ") {
		t.Fatalf("%+v", v)
	}
}

func TestAFileThatCannotBeReadIsNotWrittenOver(t *testing.T) {
	h, _, _ := newHub(t)
	put(t, h)
	if err := os.WriteFile(h.path(), []byte(`{"monitors":[{"id":"x","name":"a","url":"http://nas.lan"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if views, err := h.List(); !errors.Is(err, ErrFile) || len(views) != 0 {
		t.Fatalf("%v %v", views, err)
	}
	if _, err := h.Create(Monitor{Name: "a", URL: "http://nas.lan"}); !errors.Is(err, ErrFile) {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(h.path()); !strings.Contains(string(data), `"id":"x"`) {
		t.Fatalf("%s", data)
	}
}
