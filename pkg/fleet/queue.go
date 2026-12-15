package fleet

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"sync"
	"time"
)

var (
	ErrNotQueueable = errors.New("this action cannot wait for a box")
	ErrBoxOnline    = errors.New("the box is online: send the action now")
	ErrNoWaiting    = errors.New("no such waiting action")
)

// The rows of the table that may wait for a box to come back. Updates only: an
// action that would surprise when it leaves days later (a power-off, a restart,
// an app stopped) never waits. Extending it is one row here and one in its test.
var queueable = map[string]bool{"POST /v1/sys/update": true}

var (
	// queueKeep is how long an action waits before it is dropped unsent.
	queueKeep = 7 * 24 * time.Hour
	// queueSettle is how long after a box's tunnel attached its waiting actions leave: a box back from a restart is still starting its services.
	queueSettle = 30 * time.Second
)

// queueTries is how many times an action is sent to a box that is busy or whose services do not answer yet, before it is given up.
const queueTries = 5

// Waiting is one action that waits for its box. Never a body or a query: the rows that may wait take none.
type Waiting struct {
	ID      string    `json:"id"`
	Box     string    `json:"box"`
	Method  string    `json:"method"`
	Path    string    `json:"path"`
	Created time.Time `json:"created"`
	Expires time.Time `json:"expires"`
	Tries   int       `json:"tries,omitempty"` // the sends the box was too busy, or not ready, to take
}

// queue is the state of the waiting actions, under its own lock, taken before
// f.mu when both are needed and never the other way round.
type queue struct {
	mu       sync.Mutex
	draining map[string]bool // the boxes a drain runs for
	again    map[string]bool // the boxes whose tunnel attached during that drain: it runs once more
	sending  map[string]bool // the actions a drain took and is sending; true once one was cancelled meanwhile
}

func (f *Fleet) queuePath() string { return filepath.Join(f.Root, StateDir, "queue.json") }

func (f *Fleet) loadQueue() []Waiting {
	var items []Waiting
	f.loadJSON(f.queuePath(), &items)
	return items
}

func same(a, b Waiting) bool { return a.Box == b.Box && a.Method == b.Method && a.Path == b.Path }

// Enqueue makes method+path wait for the box to come back. Only a row of
// queueable, only for a box that is offline; the same action asked twice waits
// once.
func (f *Fleet) Enqueue(boxID, method, path string) (Waiting, error) {
	route, _ := routeOf(method, path)
	if !queueable[route] {
		return Waiting{}, ErrNotQueueable
	}
	q := &f.queue
	q.mu.Lock()
	f.mu.Lock()
	st, on := f.master()
	live := f.tunnels[boxID] != nil
	f.mu.Unlock()
	i := indexOf(st.Boxes, boxID)
	var err error
	switch {
	case !on:
		err = ErrMasterOff
	case i < 0:
		err = ErrNoBox
	case live: // its tunnel is up: a drain may already have passed, so nothing would send what is added now
		err = ErrBoxOnline
	}
	if err != nil {
		q.mu.Unlock()
		return Waiting{}, err
	}
	now := f.Now()
	w := Waiting{ID: newID(), Box: boxID, Method: method, Path: path, Created: now, Expires: now.Add(queueKeep)}
	items := f.loadQueue()
	for _, old := range items {
		if same(old, w) && old.Expires.After(now) {
			q.mu.Unlock()
			return old, nil
		}
	}
	err = saveJSON(f.queuePath(), append(items, w))
	q.mu.Unlock()
	if err != nil {
		return Waiting{}, err
	}
	f.note(JournalEntry{Kind: KindQueueAdded, Box: boxID, Name: st.Boxes[i].Name, Route: route})
	return w, nil
}

// Waitings lists the actions that wait, oldest first; on is false when the master role is off.
func (f *Fleet) Waitings() (out []Waiting, on bool) {
	if _, on = f.snapshot(); !on {
		return nil, false
	}
	f.queue.mu.Lock()
	defer f.queue.mu.Unlock()
	now := f.Now()
	out = []Waiting{}
	for _, w := range f.loadQueue() {
		if w.Expires.After(now) {
			out = append(out, w)
		}
	}
	return out, true
}

// CancelWaiting drops a waiting action. One that already left, expired or never was answers ErrNoWaiting.
func (f *Fleet) CancelWaiting(id string) error {
	// One lock for the file and the mark: the action is either in the file or being sent, never missed between the two.
	f.queue.mu.Lock()
	w, ok, err := f.takeLocked(func(w Waiting) bool { return w.ID == id })
	if _, leaving := f.queue.sending[id]; !ok && err == nil && leaving {
		// It is leaving right now, so it is too late to say it was cancelled. But if the box takes nothing, it
		// must not wait again.
		f.queue.sending[id] = true
	}
	f.queue.mu.Unlock()
	if err != nil {
		return err
	}
	if !ok {
		return ErrNoWaiting
	}
	f.noteWaiting(KindQueueCancelled, w)
	return nil
}

// takeWaiting removes the first waiting action pick accepts and saves the rest:
// once it returns, that action is no longer in the file. A save that fails
// takes nothing.
func (f *Fleet) takeWaiting(pick func(Waiting) bool) (Waiting, bool, error) {
	f.queue.mu.Lock()
	defer f.queue.mu.Unlock()
	return f.takeLocked(pick)
}

// takeLocked is takeWaiting for a caller that holds queue.mu.
func (f *Fleet) takeLocked(pick func(Waiting) bool) (Waiting, bool, error) {
	items := f.loadQueue()
	for i, w := range items {
		if !pick(w) {
			continue
		}
		if err := saveJSON(f.queuePath(), append(items[:i:i], items[i+1:]...)); err != nil {
			return Waiting{}, false, err
		}
		return w, true, nil
	}
	return Waiting{}, false, nil
}

func (f *Fleet) noteWaiting(kind string, w Waiting) {
	route, _ := routeOf(w.Method, w.Path)
	f.note(JournalEntry{Kind: kind, Box: w.Box, Name: f.boxName(w.Box), Route: route, Since: w.Created})
}

// purgeQueue drops what waits for a box without a word (the box is removed or
// has a new code, and the journal says that); every box when boxID is empty.
func (f *Fleet) purgeQueue(boxID string) {
	for {
		_, ok, err := f.takeWaiting(func(w Waiting) bool { return boxID == "" || w.Box == boxID })
		if err != nil {
			f.Log("fleet: cannot drop a box's waiting actions", err)
		}
		if !ok {
			return
		}
	}
}

// expireQueue drops the actions that waited queueKeep, and says each.
func (f *Fleet) expireQueue() {
	for {
		now := f.Now()
		w, ok, err := f.takeWaiting(func(w Waiting) bool { return !w.Expires.After(now) })
		if err != nil {
			f.Log("fleet: cannot drop an expired waiting action", err)
		}
		if !ok {
			return
		}
		f.noteWaiting(KindQueueExpired, w)
	}
}

// kickQueue drains every box that is online and has an action waiting: one the
// box was too busy or not ready to take when its tunnel attached is tried again
// at the next minute, not at its next attach.
func (f *Fleet) kickQueue() {
	f.queue.mu.Lock()
	items := f.loadQueue()
	f.queue.mu.Unlock()
	seen := map[string]bool{}
	for _, w := range items {
		if seen[w.Box] {
			continue
		}
		seen[w.Box] = true
		f.mu.Lock()
		live := f.tunnels[w.Box] != nil
		f.mu.Unlock()
		if live {
			go f.drain(w.Box)
		}
	}
}

// drain sends what waits for a box whose tunnel is up, one action at a time,
// once queueSettle has passed. One drain runs per box: a tunnel that attaches
// meanwhile makes it run once more when it is done.
func (f *Fleet) drain(boxID string) {
	q := &f.queue
	q.mu.Lock()
	if q.draining[boxID] {
		q.again[boxID] = true
		q.mu.Unlock()
		return
	}
	if q.draining == nil {
		q.draining, q.again = map[string]bool{}, map[string]bool{}
	}
	q.draining[boxID] = true
	q.mu.Unlock()
	for {
		f.drainOnce(boxID)
		q.mu.Lock()
		if !q.again[boxID] {
			delete(q.draining, boxID)
			q.mu.Unlock()
			return
		}
		delete(q.again, boxID)
		q.mu.Unlock()
	}
}

func (f *Fleet) drainOnce(boxID string) {
	waits := func(w Waiting) bool { return w.Box == boxID && w.Expires.After(f.Now()) }
	f.queue.mu.Lock()
	has := false
	for _, w := range f.loadQueue() {
		has = has || waits(w)
	}
	f.queue.mu.Unlock()
	if !has {
		return
	}
	time.Sleep(queueSettle)
	for {
		key, ok := f.keyOf(boxID)
		if !ok {
			return
		}
		// The action leaves the file before it leaves the master: a crash, a
		// lost answer or a tunnel that drops after the send never sends it twice.
		w, ok, err := f.takeWaiting(func(w Waiting) bool {
			if !waits(w) {
				return false
			}
			if f.queue.sending == nil {
				f.queue.sending = map[string]bool{}
			}
			f.queue.sending[w.ID] = false // under queue.mu, with the take: a cancel from now on is seen
			return true
		})
		if err != nil {
			f.Log("fleet: cannot take a waiting action, it stays unsent", err)
		}
		if !ok {
			return
		}
		res, err := f.Relay(context.Background(), w.Box, w.Method, w.Path, "", "", nil)
		var sent afterSend
		switch {
		case errors.As(err, &sent): // it left, the answer did not come
		case errors.Is(err, ErrOffline): // the box left again before the send: it waits for the next attach
			f.putBack(w, key)
			return
		case errors.Is(err, ErrBusy), err == nil && res.Status == http.StatusServiceUnavailable && bytes.Contains(res.Body, []byte(ErrBusy.Error())):
			// the box took nothing, it had too many requests in flight: the next minute tries again
			if w.Tries++; w.Tries < queueTries {
				f.putBack(w, key)
			} else if f.sent(w.ID) { // cancelled during this last try
				f.noteWaiting(KindQueueCancelled, w)
			} else {
				f.noteWaiting(KindQueueFailed, w)
			}
			return
		case errors.Is(err, ErrNoBox): // the box was removed or the master turned off meanwhile: the journal says that
			f.sent(w.ID)
			return
		case err != nil, res.Status == http.StatusBadGateway, res.Status == http.StatusServiceUnavailable:
			// A 502 or a 503 can come after the box already handled the action: it is not sent again.
			f.sent(w.ID)
			f.noteWaiting(KindQueueFailed, w)
			return
		}
		f.sent(w.ID)
		f.noteWaiting(KindQueueSent, w)
	}
}

// sent ends the sending of one action; true when it was cancelled meanwhile.
func (f *Fleet) sent(id string) bool {
	f.queue.mu.Lock()
	defer f.queue.mu.Unlock()
	return f.sentLocked(id)
}

// sentLocked is sent for a caller that holds queue.mu.
func (f *Fleet) sentLocked(id string) bool {
	cancelled := f.queue.sending[id]
	delete(f.queue.sending, id)
	return cancelled
}

// keyOf is the hash of the key the box has now; ok is false when the master is off or the box is gone.
func (f *Fleet) keyOf(boxID string) (string, bool) {
	st, on := f.snapshot()
	i := indexOf(st.Boxes, boxID)
	if !on || i < 0 {
		return "", false
	}
	return st.Boxes[i].KeyHash, true
}

// putBack makes w wait again: it was taken and its box took nothing. Not when
// the box was removed, given a new code (key is the one it had when w was
// taken) or the master turned off meanwhile: what waited was dropped then.
func (f *Fleet) putBack(w Waiting, key string) {
	// One lock from the end of the sending to the save: a cancel finds the action either being sent or in the file.
	f.queue.mu.Lock()
	if f.sentLocked(w.ID) { // cancelled while it was being sent, and it did not leave
		f.queue.mu.Unlock()
		f.noteWaiting(KindQueueCancelled, w)
		return
	}
	defer f.queue.mu.Unlock()
	if now, ok := f.keyOf(w.Box); !ok || now != key {
		return
	}
	items := f.loadQueue()
	for _, old := range items {
		if same(old, w) {
			return
		}
	}
	if err := saveJSON(f.queuePath(), append(items, w)); err != nil {
		f.Log("fleet: cannot keep a waiting action that did not leave", err)
	}
}
