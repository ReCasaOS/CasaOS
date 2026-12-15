package fleet

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const updateRoute = "POST /v1/sys/update"

// noSettle makes a drain send at once.
func noSettle(t *testing.T) {
	t.Helper()
	old := queueSettle
	queueSettle = 0
	t.Cleanup(func() { queueSettle = old })
}

// updates counts the update requests a fake member got.
func updates(n *atomic.Int32) func(frame) frame {
	return func(fr frame) frame {
		if fr.Method == "POST" && fr.Path == "/v1/sys/update" {
			n.Add(1)
		}
		return okJSON(fr)
	}
}

func waiting(t *testing.T, f *Fleet) []Waiting {
	t.Helper()
	out, on := f.Waitings()
	if !on {
		t.Fatal("the master is off")
	}
	return out
}

func TestQueueOnlyUpdatesWaitAndOnlyForAnOfflineBox(t *testing.T) {
	noSettle(t)
	f, srv := newMaster(t)
	on, off := addBox(t, f, "Maison"), addBox(t, f, "Bureau")
	fakeMember(t, srv, on, okJSON)
	waitFor(t, "online", online(f, on.BoxID))
	for _, c := range []struct {
		box, method, path string
		want              error
	}{
		{off.BoxID, "PUT", "/v1/sys/state/off", ErrNotQueueable},
		{off.BoxID, "PUT", "/v1/sys/state/restart", ErrNotQueueable},
		{off.BoxID, "PUT", "/v2/app_management/compose/plex/status", ErrNotQueueable},
		{off.BoxID, "GET", "/v1/sys/update", ErrNotQueueable},
		{off.BoxID, "POST", "/v1/sys/update/", ErrNotQueueable},
		{off.BoxID, "POST", "/v1/users/register", ErrNotQueueable},
		{"nobox", "POST", "/v1/sys/update", ErrNoBox},
		{on.BoxID, "POST", "/v1/sys/update", ErrBoxOnline},
	} {
		if _, err := f.Enqueue(c.box, c.method, c.path); err != c.want {
			t.Errorf("%s %s for %s = %v, want %v", c.method, c.path, c.box, err, c.want)
		}
	}
	if got := waiting(t, f); len(got) != 0 {
		t.Fatalf("waiting = %+v", got)
	}
	for row := range queueable {
		method, path, _ := strings.Cut(row, " ")
		if _, ok := Allowed(method, path); !ok {
			t.Errorf("%s may wait but is not in the table", row)
		}
	}
}

func TestQueueSendsOnceWhenTheBoxComesBack(t *testing.T) {
	noSettle(t)
	f, srv := newMaster(t)
	code := addBox(t, f, "Maison")
	first, err := f.Enqueue(code.BoxID, "POST", "/v1/sys/update")
	if err != nil {
		t.Fatal(err)
	}
	again, err := f.Enqueue(code.BoxID, "POST", "/v1/sys/update")
	if err != nil || again.ID != first.ID {
		t.Fatalf("asked twice = %+v %v, want the one that waits", again, err)
	}
	if got := waiting(t, f); len(got) != 1 || got[0].Expires.Sub(got[0].Created) != queueKeep {
		t.Fatalf("waiting = %+v", got)
	}
	var n atomic.Int32
	conn, _ := fakeMember(t, srv, code, updates(&n))
	waitFor(t, "the update sent", func() bool { return n.Load() == 1 && len(waiting(t, f)) == 0 })
	// the box leaves and comes back: nothing is left to send
	conn.Close()
	waitFor(t, "offline", func() bool { return !online(f, code.BoxID)() })
	fakeMember(t, srv, code, updates(&n))
	waitFor(t, "online again", online(f, code.BoxID))
	if _, err := f.Relay(context.Background(), code.BoxID, "GET", "/v1/sys/os", "", "", nil); err != nil {
		t.Fatal(err)
	}
	if n.Load() != 1 {
		t.Fatalf("the update left %d times", n.Load())
	}
	waitFor(t, "the journal", func() bool { got, _ := readJournal(t, f); return len(got) == 5 })
	got, _ := readJournal(t, f)
	if k := kinds(got[2:]); k != "queue_added,action,queue_sent" {
		t.Fatalf("journal = %s", k)
	}
	if got[2].Route != updateRoute || got[3].Status != 200 || got[4].Route != updateRoute || got[4].Since.IsZero() {
		t.Fatalf("journal = %+v", got[2:])
	}
}

func TestQueueALostAnswerIsNotSentAgain(t *testing.T) {
	noSettle(t)
	old := timeouts
	timeouts = func(bool) time.Duration { return 200 * time.Millisecond }
	t.Cleanup(func() { timeouts = old })
	f, srv := newMaster(t)
	code := addBox(t, f, "Maison")
	if _, err := f.Enqueue(code.BoxID, "POST", "/v1/sys/update"); err != nil {
		t.Fatal(err)
	}
	conn, got := fakeMember(t, srv, code, nil) // takes the request and never answers
	fr := <-got
	if fr.Path != "/v1/sys/update" {
		t.Fatalf("got %+v", fr)
	}
	waitFor(t, "the timeout said", func() bool { j, _ := readJournal(t, f); return len(j) == 5 })
	timeouts = old
	conn.Close()
	waitFor(t, "offline", func() bool { return !online(f, code.BoxID)() })
	var n atomic.Int32
	fakeMember(t, srv, code, updates(&n))
	waitFor(t, "online again", online(f, code.BoxID))
	if _, err := f.Relay(context.Background(), code.BoxID, "GET", "/v1/sys/os", "", "", nil); err != nil {
		t.Fatal(err)
	}
	if n.Load() != 0 || len(waiting(t, f)) != 0 {
		t.Fatalf("sent again %d times, waiting %+v", n.Load(), waiting(t, f))
	}
}

func TestQueueCancelExpireAndPurge(t *testing.T) {
	noSettle(t)
	f, srv := newMaster(t)
	now := time.Now()
	f.Now = func() time.Time { return now }
	a, b, c := addBox(t, f, "Maison"), addBox(t, f, "Bureau"), addBox(t, f, "Chalet")
	wa, _ := f.Enqueue(a.BoxID, "POST", "/v1/sys/update")
	if _, err := f.Enqueue(b.BoxID, "POST", "/v1/sys/update"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Enqueue(c.BoxID, "POST", "/v1/sys/update"); err != nil {
		t.Fatal(err)
	}
	if err := f.CancelWaiting(wa.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.CancelWaiting(wa.ID); err != ErrNoWaiting {
		t.Fatalf("cancelled twice = %v", err)
	}
	if err := f.RemoveBox(c.BoxID); err != nil {
		t.Fatal(err)
	}
	if got := waiting(t, f); len(got) != 1 || got[0].Box != b.BoxID {
		t.Fatalf("waiting = %+v", got)
	}
	now = now.Add(queueKeep)
	if got := waiting(t, f); len(got) != 0 {
		t.Fatalf("an expired action is listed: %+v", got)
	}
	// the box comes back before the minute tick dropped it: it is not sent
	var n atomic.Int32
	fakeMember(t, srv, b, updates(&n))
	waitFor(t, "online", online(f, b.BoxID))
	if _, err := f.Relay(context.Background(), b.BoxID, "GET", "/v1/sys/os", "", "", nil); err != nil {
		t.Fatal(err)
	}
	f.expireQueue()
	if n.Load() != 0 {
		t.Fatal("an expired action was sent")
	}
	got, _ := readJournal(t, f)
	if k := kinds(got[4:]); k != "queue_added,queue_added,queue_added,queue_cancelled,box_removed,queue_expired" {
		t.Fatalf("journal = %s", k)
	}
}

// a new code may go to another machine: what waited for the old one is dropped
func TestQueueANewCodeDropsWhatWaited(t *testing.T) {
	f, _ := newMaster(t)
	code := addBox(t, f, "Maison")
	if _, err := f.Enqueue(code.BoxID, "POST", "/v1/sys/update"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.RotateCode(code.BoxID); err != nil {
		t.Fatal(err)
	}
	if got := waiting(t, f); len(got) != 0 {
		t.Fatalf("waiting = %+v", got)
	}
}

func TestQueueTurningTheMasterOffDropsWhatWaited(t *testing.T) {
	f, _ := newMaster(t)
	code := addBox(t, f, "Maison")
	if _, err := f.Enqueue(code.BoxID, "POST", "/v1/sys/update"); err != nil {
		t.Fatal(err)
	}
	if err := f.DisableMaster(); err != nil {
		t.Fatal(err)
	}
	if _, on := f.Waitings(); on {
		t.Fatal("a master that is off lists waiting actions")
	}
	if left := f.loadQueue(); len(left) != 0 {
		t.Fatalf("left in the file: %+v", left)
	}
	if _, err := f.Enqueue(code.BoxID, "POST", "/v1/sys/update"); err != ErrMasterOff {
		t.Fatalf("queued on a master that is off: %v", err)
	}
}

// An action taken by a drain is not put back once its box was removed or given a new code.
func TestQueueNothingComesBackAfterAPurge(t *testing.T) {
	f, _ := newMaster(t)
	a, b := addBox(t, f, "Maison"), addBox(t, f, "Bureau")
	for _, code := range []Code{a, b} {
		if _, err := f.Enqueue(code.BoxID, "POST", "/v1/sys/update"); err != nil {
			t.Fatal(err)
		}
	}
	take := func(id string) (Waiting, string) {
		key, _ := f.keyOf(id)
		w, ok, err := f.takeWaiting(func(w Waiting) bool { return w.Box == id })
		if !ok || err != nil {
			t.Fatalf("take = %v %v", ok, err)
		}
		return w, key
	}
	wa, ka := take(a.BoxID)
	wb, kb := take(b.BoxID)
	if _, err := f.RotateCode(a.BoxID); err != nil {
		t.Fatal(err)
	}
	if err := f.RemoveBox(b.BoxID); err != nil {
		t.Fatal(err)
	}
	f.putBack(wa, ka)
	f.putBack(wb, kb)
	if left := f.loadQueue(); len(left) != 0 {
		t.Fatalf("came back: %+v", left)
	}
}

// A 502 can come after the box already handled the update: it is not sent
// again, and the journal says it was given up.
func TestQueueAnAnswerThatMayHideASendIsNotSentAgain(t *testing.T) {
	noSettle(t)
	f, srv := newMaster(t)
	for _, status := range []int{502, 503} {
		code := addBox(t, f, fmt.Sprintf("Box %d", status))
		if _, err := f.Enqueue(code.BoxID, "POST", "/v1/sys/update"); err != nil {
			t.Fatal(err)
		}
		var n atomic.Int32
		fakeMember(t, srv, code, func(fr frame) frame {
			if fr.Path == "/v1/sys/update" {
				n.Add(1)
				return frame{Status: status, Body: []byte(`{"message":"upstream"}`)}
			}
			return okJSON(fr)
		})
		waitFor(t, "given up", func() bool {
			all, _ := readJournal(t, f)
			return all[len(all)-1].Kind == KindQueueFailed && all[len(all)-1].Box == code.BoxID
		})
		f.kickQueue()
		if n.Load() != 1 || len(waiting(t, f)) != 0 {
			t.Fatalf("%d: sent %d times, waiting %+v", status, n.Load(), waiting(t, f))
		}
	}
}

// A cancel that comes while the update is being sent is not undone when the box took nothing.
func TestQueueACancelDuringTheSendIsNotUndone(t *testing.T) {
	noSettle(t)
	f, srv := newMaster(t)
	code := addBox(t, f, "Maison")
	w, err := f.Enqueue(code.BoxID, "POST", "/v1/sys/update")
	if err != nil {
		t.Fatal(err)
	}
	fakeMember(t, srv, code, func(fr frame) frame {
		if fr.Path != "/v1/sys/update" {
			return okJSON(fr)
		}
		if err := f.CancelWaiting(w.ID); err != ErrNoWaiting {
			t.Errorf("cancel during the send = %v", err)
		}
		return busyFrame()
	})
	waitFor(t, "the journal says cancelled", func() bool {
		all, _ := readJournal(t, f)
		return all[len(all)-1].Kind == KindQueueCancelled
	})
	if got := waiting(t, f); len(got) != 0 {
		t.Fatalf("came back: %+v", got)
	}
}

func busyFrame() frame { return problem(http.StatusServiceUnavailable, ErrBusy.Error()) }

// A box with too many requests in flight answers its own 503: the update waits
// and is tried again at the next minute, a few times, then given up.
func TestQueueABoxThatIsBusyIsTriedAgain(t *testing.T) {
	noSettle(t)
	f, srv := newMaster(t)
	code := addBox(t, f, "Maison")
	if _, err := f.Enqueue(code.BoxID, "POST", "/v1/sys/update"); err != nil {
		t.Fatal(err)
	}
	var n atomic.Int32
	ready := atomic.Bool{}
	fakeMember(t, srv, code, func(fr frame) frame {
		if fr.Path != "/v1/sys/update" {
			return okJSON(fr)
		}
		n.Add(1)
		if !ready.Load() {
			return busyFrame()
		}
		return okJSON(fr)
	})
	waitFor(t, "the first try put back", func() bool { got := waiting(t, f); return n.Load() == 1 && len(got) == 1 && got[0].Tries == 1 })
	ready.Store(true)
	f.kickQueue()
	waitFor(t, "the second try sent", func() bool { return n.Load() == 2 && len(waiting(t, f)) == 0 })
	got, _ := readJournal(t, f)
	if k := kinds(got[2:]); k != "queue_added,action,action,queue_sent" {
		t.Fatalf("journal = %s", k)
	}

	// a box that never gets ready is given up after queueTries
	never := addBox(t, f, "Chalet")
	if _, err := f.Enqueue(never.BoxID, "POST", "/v1/sys/update"); err != nil {
		t.Fatal(err)
	}
	var m atomic.Int32
	fakeMember(t, srv, never, func(fr frame) frame {
		if fr.Path == "/v1/sys/update" {
			m.Add(1)
			return busyFrame()
		}
		return okJSON(fr)
	})
	for i := int32(1); i <= queueTries; i++ {
		waitFor(t, "a try", func() bool { return m.Load() == i })
		waitFor(t, "the drain done", func() bool { f.queue.mu.Lock(); defer f.queue.mu.Unlock(); return !f.queue.draining[never.BoxID] })
		f.kickQueue()
	}
	if m.Load() != queueTries || len(waiting(t, f)) != 0 {
		t.Fatalf("tried %d times, waiting %+v", m.Load(), waiting(t, f))
	}
	// the journal says it was given up, after the five refused sends
	var last JournalEntry
	waitFor(t, "the journal says it was given up", func() bool {
		all, _ := readJournal(t, f)
		last = all[len(all)-1]
		return last.Kind == KindQueueFailed
	})
	if last.Box != never.BoxID || last.Name != "Chalet" || last.Route != updateRoute || last.Since.IsZero() {
		t.Fatalf("given up = %+v", last)
	}
}
