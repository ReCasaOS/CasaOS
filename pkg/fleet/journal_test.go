package fleet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// readJournal is every line of the file that parses, oldest first, and how many did not.
func readJournal(t *testing.T, f *Fleet) ([]JournalEntry, int) {
	t.Helper()
	data, err := os.ReadFile(f.journalPath())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	var out []JournalEntry
	bad := 0
	for line := range bytes.SplitSeq(data, []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var e JournalEntry
		if json.Unmarshal(line, &e) != nil {
			bad++
			continue
		}
		out = append(out, e)
	}
	return out, bad
}

func kinds(entries []JournalEntry) string {
	k := make([]string, len(entries))
	for i, e := range entries {
		k[i] = e.Kind
	}
	return strings.Join(k, ",")
}

// a bare fleet with a clock the test moves
func journalFleet(t *testing.T) (*Fleet, *time.Time) {
	t.Helper()
	f := New(t.TempDir())
	if err := os.MkdirAll(filepath.Dir(f.journalPath()), 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	f.Now = func() time.Time { return now }
	return f, &now
}

func TestJournalKeepsTheNewestUnderTheCap(t *testing.T) {
	f, _ := journalFleet(t)
	defer func(c int64) { journalCap = c }(journalCap)
	journalCap = 16 << 10
	for i := range 400 {
		f.note(JournalEntry{Kind: KindBoxAdded, Box: "b1", Name: fmt.Sprintf("box number %04d", i)})
	}
	info, err := os.Stat(f.journalPath())
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() > journalCap {
		t.Fatalf("journal is %d bytes, cap %d", info.Size(), journalCap)
	}
	got, bad := readJournal(t, f)
	if bad != 0 || len(got) == 0 || len(got) >= 400 {
		t.Fatalf("%d entries, %d bad", len(got), bad)
	}
	last := got[len(got)-1]
	if last.Name != "box number 0399" || last.ID != 400 {
		t.Fatalf("newest = %+v", last)
	}
	for i := 1; i < len(got); i++ {
		if got[i].ID != got[i-1].ID+1 {
			t.Fatalf("ids not consecutive at %d: %d after %d", i, got[i].ID, got[i-1].ID)
		}
	}
}

func TestJournalDropsWhatIsOlderThanNinetyDays(t *testing.T) {
	f, now := journalFleet(t)
	f.note(JournalEntry{Kind: KindBoxAdded, Box: "old", Name: "Old"})
	*now = now.Add(60 * 24 * time.Hour)
	f.note(JournalEntry{Kind: KindBoxAdded, Box: "mid", Name: "Mid"})
	*now = now.Add(31 * 24 * time.Hour) // the first is 91 days old, the second 31
	f.note(JournalEntry{Kind: KindBoxAdded, Box: "new", Name: "New"})
	got, _ := readJournal(t, f)
	if len(got) != 2 || got[0].Box != "mid" || got[1].Box != "new" || got[1].ID != 3 {
		t.Fatalf("file = %+v", got)
	}
}

func TestJournalReadSkipsWhatIsTooOldEvenBeforeATrim(t *testing.T) {
	f, now := journalFleet(t)
	if err := f.EnableMaster("https://m.example"); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(91 * 24 * time.Hour)
	if got, _, _ := f.Journal(0, 50, ""); len(got) != 0 {
		t.Fatalf("read = %+v", got)
	}
}

func TestJournalConcurrentNotes(t *testing.T) {
	f, _ := journalFleet(t)
	f.Now = time.Now
	var wg sync.WaitGroup
	for g := range 20 {
		wg.Go(func() {
			for i := range 25 {
				f.note(JournalEntry{Kind: KindBoxRenamed, Box: fmt.Sprint(g), Name: fmt.Sprint(i)})
			}
		})
	}
	wg.Wait()
	got, bad := readJournal(t, f)
	if bad != 0 || len(got) != 500 {
		t.Fatalf("%d entries, %d bad", len(got), bad)
	}
	seen := map[int64]bool{}
	for _, e := range got {
		if seen[e.ID] {
			t.Fatalf("id %d twice", e.ID)
		}
		seen[e.ID] = true
	}
}

// A line cut short by a crash is skipped, and the next start writes after it on a line of its own.
func TestJournalToleratesATornLastLine(t *testing.T) {
	f, _ := journalFleet(t)
	f.note(JournalEntry{Kind: KindBoxAdded, Box: "b1", Name: "One"})
	file, err := os.OpenFile(f.journalPath(), os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	file.WriteString(`{"id":2,"at":"2026-12-13T12:00:00Z","kind":"box_ad`)
	file.Close()
	if got, _, dirty, err := readJournalFile(f.journalPath(), f.Now()); err != nil || !dirty || len(got) != 1 || got[0].Name != "One" {
		t.Fatalf("read with a torn line = %+v, %v, %v", got, dirty, err)
	}
	f.jr = journal{} // a restart
	if err := f.EnableMaster("https://m.example"); err != nil {
		t.Fatal(err)
	}
	f.note(JournalEntry{Kind: KindBoxAdded, Box: "b2", Name: "Two"})
	got, bad := readJournal(t, f)
	if bad != 0 || kinds(got) != "box_added,master_on,box_added" || got[2].Name != "Two" || got[2].ID != 3 {
		t.Fatalf("after a restart: %+v, %d bad", got, bad)
	}
}

func TestJournalWriteFailureIsSaidOnceAndFailsNothing(t *testing.T) {
	f, _ := journalFleet(t)
	if err := os.Mkdir(f.journalPath(), 0o700); err != nil { // a directory where the file should be
		t.Fatal(err)
	}
	var logged []string
	f.Log = func(msg string, _ error) { logged = append(logged, msg) }
	f.note(JournalEntry{Kind: KindBoxAdded, Box: "b1"})
	f.note(JournalEntry{Kind: KindBoxAdded, Box: "b2"})
	if n := strings.Count(strings.Join(logged, "\n"), "journal"); n != 1 {
		t.Fatalf("logged = %q", logged)
	}
}

func TestJournalPages(t *testing.T) {
	f, now := journalFleet(t)
	if err := f.EnableMaster("https://m.example"); err != nil {
		t.Fatal(err)
	}
	for i := range 5 {
		*now = now.Add(time.Minute)
		f.note(JournalEntry{Kind: KindBoxAdded, Box: []string{"a", "b"}[i%2], Name: fmt.Sprint(i)})
	}
	got, more, on := f.Journal(0, 2, "")
	if !on || !more || len(got) != 2 || got[0].Name != "4" || got[1].Name != "3" {
		t.Fatalf("first page = %+v more=%v", got, more)
	}
	got, more, _ = f.Journal(got[1].ID, 2, "")
	if !more || len(got) != 2 || got[0].Name != "2" {
		t.Fatalf("second page = %+v more=%v", got, more)
	}
	got, more, _ = f.Journal(0, 50, "a")
	if more || kinds(got) != "box_added,box_added,box_added" || got[0].Name != "4" {
		t.Fatalf("box a = %+v", got)
	}
	got, more, _ = f.Journal(0, 50, "")
	if more || len(got) != 6 || got[5].Kind != KindMasterOn {
		t.Fatalf("all = %+v", got)
	}
	f.DisableMaster()
	if _, _, on := f.Journal(0, 50, ""); on {
		t.Fatal("read on a box that is no master")
	}
}

func TestJournalBoxEvents(t *testing.T) {
	f, _ := newMaster(t)
	_, code, err := f.AddBox("Maison", "", false)
	if err != nil {
		t.Fatal(err)
	}
	id := code.BoxID
	name := " Bureau "
	if err := f.RenameBox(id, &name, nil); err != nil {
		t.Fatal(err)
	}
	if err := f.RenameBox(id, &name, nil); err != nil { // the same name: nothing to say
		t.Fatal(err)
	}
	fresh, err := f.RotateCode(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.RemoveBox(id); err != nil {
		t.Fatal(err)
	}
	if err := f.DisableMaster(); err != nil {
		t.Fatal(err)
	}
	got, _ := readJournal(t, f)
	if kinds(got) != "master_on,box_added,box_renamed,box_code,box_removed,master_off" {
		t.Fatalf("kinds = %s", kinds(got))
	}
	if got[2].Old != "Maison" || got[2].Name != "Bureau" || got[4].Name != "Bureau" || got[1].Box != id {
		t.Fatalf("entries = %+v", got)
	}
	raw, _ := os.ReadFile(f.journalPath())
	for _, secret := range []string{code.Key, fresh.Key, KeyHash(code.Key), KeyHash(fresh.Key)} {
		if bytes.Contains(raw, []byte(secret)) {
			t.Fatalf("the journal holds a key: %s", raw)
		}
	}
}

func TestJournalRelayedWrites(t *testing.T) {
	f, srv := newMaster(t)
	code := addBox(t, f, "Maison")
	off := addBox(t, f, "Bureau")
	fakeMember(t, srv, code, func(fr frame) frame {
		if strings.HasSuffix(fr.Path, "/cancel") {
			return frame{Status: 500}
		}
		return okJSON(fr)
	})
	waitFor(t, "online", online(f, code.BoxID))
	ctx := context.Background()
	calls := []struct{ box, method, path, query, body string }{
		{code.BoxID, "GET", "/v1/sys/os", "", ""},
		{code.BoxID, "PUT", "/v2/app_management/compose/jellyfin/status", "token=hunter2&x=1", `{"status":"stop","password":"hunter2"}`},
		{code.BoxID, "POST", "/v2/virt_management/vms/vm-1/reboot", "", ""},
		{code.BoxID, "POST", "/v2/app_management/backup/verifications/v9/cancel", "", ""},
		{code.BoxID, "POST", "/v1/users/register", "", ""},
		{"nobox", "POST", "/v1/sys/update", "", ""},
		{off.BoxID, "POST", "/v1/sys/update", "", ""},
	}
	for _, c := range calls {
		f.Relay(ctx, c.box, c.method, c.path, c.query, "application/json", []byte(c.body))
	}
	got, _ := readJournal(t, f)
	got = got[3:] // master_on and the two boxes
	want := []JournalEntry{
		{Kind: KindAction, Box: code.BoxID, Name: "Maison", Route: "PUT /v2/app_management/compose/{id}/status", Target: "jellyfin", Status: 200},
		{Kind: KindAction, Box: code.BoxID, Name: "Maison", Route: "POST /v2/virt_management/vms/{id}/reboot", Target: "vm-1", Status: 200},
		{Kind: KindAction, Box: code.BoxID, Name: "Maison", Route: "POST /v2/app_management/backup/verifications/{id}/cancel", Target: "v9", Status: 500},
		{Kind: KindAction, Box: off.BoxID, Name: "Bureau", Route: "POST /v1/sys/update", Result: "offline"},
	}
	if len(got) != len(want) {
		t.Fatalf("entries = %+v", got)
	}
	for i, w := range want {
		g := got[i]
		g.ID, g.At = 0, time.Time{}
		if g != w {
			t.Errorf("entry %d = %+v, want %+v", i, g, w)
		}
	}
	raw, _ := os.ReadFile(f.journalPath())
	if bytes.Contains(raw, []byte("hunter2")) || bytes.Contains(raw, []byte("x=1")) || bytes.Contains(raw, []byte("stop")) {
		t.Fatalf("a body or a query reached the journal: %s", raw)
	}
}

func TestJournalOfflineAndBack(t *testing.T) {
	f, srv := newMaster(t)
	start := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
	now := start
	var nowMu sync.Mutex
	f.Now = func() time.Time { nowMu.Lock(); defer nowMu.Unlock(); return now }
	at := func(d time.Duration) { nowMu.Lock(); now = start.Add(d); nowMu.Unlock() }
	code := addBox(t, f, "Maison")
	f.checkOffline() // the grace period starts
	conn, _ := fakeMember(t, srv, code, okJSON)
	waitFor(t, "online", online(f, code.BoxID))
	at(time.Minute)
	conn.Close()
	waitFor(t, "offline", func() bool { return !online(f, code.BoxID)() })
	at(20 * time.Minute)
	f.checkOffline()
	f.checkOffline()
	f.jr = journal{} // a restart: the journal knows the box is away from its file
	f.checkOffline()
	at(50 * time.Minute)
	fakeMember(t, srv, code, okJSON)
	waitFor(t, "back in the journal", func() bool { got, _ := readJournal(t, f); return len(got) == 4 }) // noted after attach lets go of f.mu
	got, _ := readJournal(t, f)
	if kinds(got) != "master_on,box_added,box_offline,box_online" {
		t.Fatalf("kinds = %s", kinds(got))
	}
	off, back := got[2], got[3]
	if !off.Since.Equal(start.Add(time.Minute)) || !back.Since.Equal(off.Since) || !back.At.Equal(start.Add(50*time.Minute)) || back.Name != "Maison" {
		t.Fatalf("offline = %+v, back = %+v", off, back)
	}
}

// A master that restarts never saw its box leave: the box is said offline without a since.
func TestJournalOfflineWithoutADetachHasNoSince(t *testing.T) {
	f, _ := newMaster(t)
	now := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
	f.Now = func() time.Time { return now }
	code := addBox(t, f, "Maison")
	f.mu.Lock()
	f.modifyBox(code.BoxID, func(b *Box) error { b.LastSeen = now.Add(-time.Hour); return nil })
	f.mu.Unlock()
	f.checkOffline()
	now = now.Add(11 * time.Minute)
	f.checkOffline()
	got, _ := readJournal(t, f)
	if kinds(got) != "master_on,box_added,box_offline" || !got[2].Since.IsZero() {
		t.Fatalf("entries = %+v", got)
	}
}

func TestJournalBackupTransitionsOnly(t *testing.T) {
	f, ids, boxes, _ := backupMaster(t, "Maison")
	boxes[ids[0]].set(oneCouple("token=abc", false, ""))
	for range 3 {
		f.passBackups(context.Background())
	}
	boxes[ids[0]].set(oneCouple("", false, ""))
	f.passBackups(context.Background())
	f.passBackups(context.Background())
	got, _ := readJournal(t, f)
	got = got[2:]
	if kinds(got) != "backup_problem,backup_resolved" {
		t.Fatalf("kinds = %s", kinds(got))
	}
	if got[0].Box != ids[0] || got[0].Name != "Maison" || !strings.HasPrefix(got[0].Text, "Backup of jarvis on Maison") || strings.Contains(got[0].Text, "token") {
		t.Fatalf("problem = %+v", got[0])
	}
}

// A problem open when the master stopped, and over when it came back, must not hide the next one.
func TestJournalBackupProblemAfterARestart(t *testing.T) {
	f, ids, boxes, _ := backupMaster(t, "Maison")
	boxes[ids[0]].set(oneCouple("token=abc", false, ""))
	f.passBackups(context.Background())
	f.jr, f.backupProblems = journal{}, nil // a restart
	boxes[ids[0]].set(oneCouple("", false, ""))
	f.passBackups(context.Background())
	boxes[ids[0]].set(oneCouple("token=abc", false, ""))
	f.passBackups(context.Background())
	got, _ := readJournal(t, f)
	if kinds(got[2:]) != "backup_problem,backup_problem" {
		t.Fatalf("kinds = %s", kinds(got))
	}
}

// A new code closes a live box's tunnel: its absence is counted from then, not from its last attach.
func TestJournalRotatedLiveBoxIsAwayFromTheRotation(t *testing.T) {
	f, srv := newMaster(t)
	start := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
	now := start
	var nowMu sync.Mutex
	f.Now = func() time.Time { nowMu.Lock(); defer nowMu.Unlock(); return now }
	at := func(d time.Duration) { nowMu.Lock(); now = start.Add(d); nowMu.Unlock() }
	code := addBox(t, f, "Maison")
	f.checkOffline()
	fakeMember(t, srv, code, okJSON)
	waitFor(t, "online", online(f, code.BoxID))
	at(5 * 24 * time.Hour)
	fresh, err := f.RotateCode(code.BoxID)
	if err != nil {
		t.Fatal(err)
	}
	at(5*24*time.Hour + 11*time.Minute)
	f.checkOffline()
	at(5*24*time.Hour + 30*time.Minute)
	fakeMember(t, srv, fresh, okJSON)
	waitFor(t, "back in the journal", func() bool { got, _ := readJournal(t, f); return len(got) == 5 })
	got, _ := readJournal(t, f)
	if kinds(got) != "master_on,box_added,box_code,box_offline,box_online" || !got[4].Since.Equal(start.Add(5*24*time.Hour)) {
		t.Fatalf("entries = %+v", got)
	}
}

// The caller went away after the request reached the box: sent, its answer not seen.
func TestJournalCancelledAction(t *testing.T) {
	f, srv := newMaster(t)
	code := addBox(t, f, "Maison")
	got := make(chan struct{}, 1)
	fakeMember(t, srv, code, func(frame) frame { got <- struct{}{}; select {} })
	waitFor(t, "online", online(f, code.BoxID))
	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-got; cancel() }()
	if _, err := f.Relay(ctx, code.BoxID, "POST", "/v1/sys/update", "", "", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("relay = %v", err)
	}
	lines, _ := readJournal(t, f)
	if last := lines[len(lines)-1]; last.Kind != KindAction || last.Result != "cancelled" || last.Status != 0 {
		t.Fatalf("last = %+v", last)
	}
}

// manyFailed is a box with n scheduled couples to GDrive, every last run failed; app(i) names the i-th.
func manyFailed(n int, app func(int) string) map[string]Response {
	at := "2026-11-08T10:00:10Z"
	var runs, schedules []string
	for i := range n {
		a, _ := json.Marshal(app(i))
		runs = append(runs, fmt.Sprintf(`{"app":%s,"destination":"GDrive","stamp":"s","started_at":%q,"finished_at":%q,"scheduled":true,"error":"boom"}`, a, at, at))
		schedules = append(schedules, fmt.Sprintf(`{"app":%s,"destination":"GDrive","every":"daily","at":"10:00","keep":7,"enabled":true,"last_run":%q,"last_slot":"2026-11-08T10:00:00Z","next_slot":"2026-11-09T10:00:00Z"}`, a, at))
	}
	routes := oneCouple("", false, "")
	routes[am+"/backup/runs"] = ok(`{"data":[` + strings.Join(runs, ",") + `]}`)
	routes[am+"/backup/schedules"] = ok(`{"data":[` + strings.Join(schedules, ",") + `]}`)
	return routes
}

// A box that answers a flood of failed backups gets a few lines and one that counts the rest, once.
func TestJournalBackupLinesAreCappedPerPass(t *testing.T) {
	f, ids, boxes, _ := backupMaster(t, "Maison")
	boxes[ids[0]].set(manyFailed(500, func(i int) string { return fmt.Sprintf("app%03d", i) }))
	f.passBackups(context.Background())
	f.passBackups(context.Background())
	got, _ := readJournal(t, f)
	got = got[2:]
	if len(got) != journalBackupsPerPass+1 {
		t.Fatalf("%d lines: %s", len(got), kinds(got))
	}
	last := got[len(got)-1]
	if last.Kind != KindBackupMore || last.Count != journalProblemsPerBox-journalBackupsPerPass || last.Box != ids[0] || last.Name != "Maison" {
		t.Fatalf("summary = %+v", last)
	}
}

// The names a box sends are cut short and keep plain characters only, in the alert and the journal alike.
func TestBackupSentenceNamesAreShortAndPlain(t *testing.T) {
	f, ids, boxes, log := backupMaster(t, "Maison")
	long := strings.Repeat("x", 300) + "<script>\x07"
	boxes[ids[0]].set(manyFailed(1, func(int) string { return "<b>evil</b>" + long }))
	f.passBackups(context.Background())
	calls := log.take()
	if len(calls) != 1 {
		t.Fatalf("calls = %+v", calls)
	}
	got, _ := readJournal(t, f)
	text := got[len(got)-1].Text
	for _, s := range []string{calls[0].sentence, text} {
		if strings.ContainsAny(s, "<>\x07") || len(s) > 200 || !strings.Contains(s, "bevilbxxx") {
			t.Fatalf("sentence = %q", s)
		}
	}
	raw, _ := os.ReadFile(f.journalPath())
	if bytes.Contains(raw, []byte("evil</b>")) || bytes.Contains(raw, []byte(`"key"`)) {
		t.Fatalf("a raw name reached the journal: %s", raw)
	}
}

// A line that could not be written leaves the open sets as they were: the box's return is still said.
func TestJournalFailedWriteKeepsTheOpenSets(t *testing.T) {
	f, now := journalFleet(t)
	f.note(JournalEntry{Kind: KindBoxAdded, Box: "b1", Name: "One"})
	if err := os.Chmod(f.journalPath(), 0o400); err != nil {
		t.Fatal(err)
	}
	if w, err := os.OpenFile(f.journalPath(), os.O_WRONLY|os.O_APPEND, 0); err == nil {
		w.Close()
		t.Skip("a read-only file stays writable here (root)")
	}
	f.note(JournalEntry{Kind: KindBoxOffline, Box: "b1", Name: "One"}) // refused: read-only
	if err := os.Chmod(f.journalPath(), 0o600); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(2 * journalRetry)
	f.note(JournalEntry{Kind: KindBoxOffline, Box: "b1", Name: "One"})
	got, _ := readJournal(t, f)
	if kinds(got) != "box_added,box_offline" {
		t.Fatalf("kinds = %s", kinds(got))
	}
}

// A journal that cannot be read is not appended to: ids never restart from 1 over the old lines.
func TestJournalUnreadableFileGetsNoLine(t *testing.T) {
	f, now := journalFleet(t)
	f.note(JournalEntry{Kind: KindBoxAdded, Box: "b1"})
	f.note(JournalEntry{Kind: KindBoxAdded, Box: "b2"})
	broken := errors.New("unreadable")
	readJournalHook = func() error { return broken }
	t.Cleanup(func() { readJournalHook = nil })
	f.jr = journal{} // a restart, with the file unreadable
	var logged int
	f.Log = func(string, error) { logged++ }
	f.note(JournalEntry{Kind: KindBoxAdded, Box: "b3"})
	f.note(JournalEntry{Kind: KindBoxAdded, Box: "b4"}) // within the back-off: not even tried
	readJournalHook = nil
	*now = now.Add(2 * journalRetry)
	f.note(JournalEntry{Kind: KindBoxAdded, Box: "b5"})
	got, _ := readJournal(t, f)
	if len(got) != 3 || got[2].ID != 3 || got[2].Box != "b5" || logged != 1 {
		t.Fatalf("lines = %+v, logged %d", got, logged)
	}
}

// The first load after a start enforces the cap too.
func TestJournalFirstLoadEnforcesTheCap(t *testing.T) {
	f, _ := journalFleet(t)
	for i := range 300 {
		f.note(JournalEntry{Kind: KindBoxAdded, Box: "b", Name: fmt.Sprintf("box number %04d", i)})
	}
	defer func(c int64) { journalCap = c }(journalCap)
	journalCap = 8 << 10
	f.jr = journal{}
	f.note(JournalEntry{Kind: KindBoxAdded, Box: "b", Name: "last"})
	if info, _ := os.Stat(f.journalPath()); info.Size() > journalCap {
		t.Fatalf("journal is %d bytes, cap %d", info.Size(), journalCap)
	}
}

// A restart or a shutdown can take the box down before its answer: once sent, it is said sent.
func TestJournalPowerActionLostAnswerIsSent(t *testing.T) {
	f, _ := newMaster(t)
	code := addBox(t, f, "Maison")
	saved := allowed
	t.Cleanup(func() { allowed = saved })
	allowed = append(append(allowed[:0:0], saved...), struct {
		method, pattern string
		slow            bool
	}{"PUT", "/v1/sys/state/restart", false})
	for _, c := range []struct {
		method, path string
		err          error
		want         string
	}{
		{"PUT", "/v1/sys/state/restart", afterSend{ErrOffline}, "sent"},
		{"PUT", "/v1/sys/state/restart", afterSend{ErrTimeout}, "sent"},
		{"PUT", "/v1/sys/state/restart", afterSend{context.Canceled}, "sent"},
		{"PUT", "/v1/sys/state/restart", ErrOffline, "offline"}, // never sent: the box was gone already
		{"POST", "/v1/sys/update", afterSend{ErrOffline}, "offline"},
	} {
		f.noteAction(code.BoxID, c.method, c.path, Response{}, c.err)
		got, _ := readJournal(t, f)
		if last := got[len(got)-1]; last.Result != c.want {
			t.Errorf("%s %v = %+v, want %s", c.path, c.err, last, c.want)
		}
	}
	if !errors.Is(afterSend{ErrOffline}, ErrOffline) || (afterSend{ErrOffline}).Error() != ErrOffline.Error() {
		t.Fatal("afterSend changes what the caller sees")
	}
}
