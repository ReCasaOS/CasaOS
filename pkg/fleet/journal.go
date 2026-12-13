package fleet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ReCasaOS/CasaOS/pkg/utils/file"
)

// The master's journal: what happened to its boxes and what the owner launched
// on them, one JSON line per event in journal.jsonl next to master.json. It is
// kept journalKeep and journalCap at most; over the cap it is rewritten without
// its oldest lines, down to three quarters of it, so a line is not a rewrite.
var (
	journalKeep        = 90 * 24 * time.Hour
	journalCap   int64 = 5 << 20
	journalDaily       = 24 * time.Hour // how often the lines past journalKeep are dropped
)

// maxJournalText bounds a sentence; names are cut like a hello's (cut).
const maxJournalText = 1024

// The kinds of a journal line. The dashboard words each; a kind it does not
// know gets a sentence of its own.
const (
	KindBoxOffline     = "box_offline"     // the offline alert's rule: no tunnel for offlineAfter; Since when the master saw it leave
	KindBoxOnline      = "box_online"      // its tunnel back after a box_offline; Since as that line said it
	KindBoxAdded       = "box_added"       //
	KindBoxRenamed     = "box_renamed"     // Old is the name it had
	KindBoxRemoved     = "box_removed"     //
	KindBoxCode        = "box_code"        // a new code: the old one is worth nothing
	KindMasterOn       = "master_on"       // Relay when over one
	KindMasterOff      = "master_off"      //
	KindRelayChanged   = "relay_changed"   // Relay is the new one
	KindAction         = "action"          // a relayed write: Route, Target, then Status or Result
	KindBackupProblem  = "backup_problem"  // Key and Text as the alert has them
	KindBackupResolved = "backup_resolved" //
)

// JournalEntry is one line. Never a body, a query, a key or a text a box sent.
type JournalEntry struct {
	ID    int64     `json:"id"`
	At    time.Time `json:"at"`
	Kind  string    `json:"kind"`
	Box   string    `json:"box,omitempty"`
	Name  string    `json:"name,omitempty"` // the box's name then
	Old   string    `json:"old,omitempty"`
	Since time.Time `json:"since,omitzero"`
	Relay string    `json:"relay,omitempty"`
	// Route is the row of the table, "POST /v2/virt_management/vms/{id}/reboot", and Target the value of its first {id}
	Route  string `json:"route,omitempty"`
	Target string `json:"target,omitempty"`
	Status int    `json:"status,omitempty"` // what the box answered
	Result string `json:"result,omitempty"` // or why it did not: offline, busy, timeout, cancelled (sent, the caller left), failed
	Key    string `json:"key,omitempty"`
	Text   string `json:"text,omitempty"`
}

// journal is the writer's state, under its own lock: never f.mu, which a
// caller may hold while it notes.
type journal struct {
	mu       sync.Mutex
	loaded   bool
	trimmed  time.Time
	lastID   int64
	away     map[string]time.Time // the boxes said offline and not back yet: their Since
	problems map[string]bool      // the backup problems said and not resolved yet
	failing  bool                 // the last write failed, and the log said so
}

func (f *Fleet) journalPath() string { return filepath.Join(f.Root, StateDir, "journal.jsonl") }

// note appends e, stamped now with the next id. It never fails: a write that
// does not go through is said once in the log, and the next note reloads the
// file. A box said offline twice, or back without being said away, and a backup
// problem said again or resolved without being said, are not written.
func (f *Fleet) note(e JournalEntry) {
	j := &f.jr
	j.mu.Lock()
	defer j.mu.Unlock()
	now := f.Now()
	path := f.journalPath()
	if !j.loaded || now.Sub(j.trimmed) >= journalDaily {
		f.trimJournal(now, false)
	} else if info, err := os.Stat(path); err == nil && info.Size()+2*maxJournalText > journalCap {
		f.trimJournal(now, true)
	}
	if !j.follow(&e) {
		return
	}
	e.ID, e.At = j.lastID+1, now
	e.Name, e.Old, e.Target, e.Key, e.Text = cut(e.Name), cut(e.Old), cut(e.Target), cutText(e.Key), cutText(e.Text)
	line, err := json.Marshal(e)
	if err == nil {
		err = appendLine(path, append(line, '\n'))
	}
	if err != nil {
		if !j.failing {
			f.Log("fleet: cannot write the journal", err)
		}
		j.failing, j.loaded = true, false
		return
	}
	j.failing, j.lastID = false, e.ID
}

// follow keeps the journal's open sets in step with e, and says whether e is news.
func (j *journal) follow(e *JournalEntry) bool {
	switch e.Kind {
	case KindBoxOffline:
		if _, away := j.away[e.Box]; away {
			return false
		}
		j.away[e.Box] = e.Since
	case KindBoxOnline:
		since, away := j.away[e.Box]
		if !away {
			return false
		}
		e.Since = since
		delete(j.away, e.Box)
	case KindBoxRemoved:
		delete(j.away, e.Box)
	case KindBackupProblem:
		if j.problems[e.Key] {
			return false
		}
		j.problems[e.Key] = true
	case KindBackupResolved:
		if !j.problems[e.Key] {
			return false
		}
		delete(j.problems, e.Key)
	}
	return true
}

// trimJournal reads the file back: the open sets and the last id from it, and
// rewritten without the lines past journalKeep or that do not parse (a write
// cut short); over the cap (full), without the oldest too. The caller holds jr.mu.
func (f *Fleet) trimJournal(now time.Time, full bool) {
	j := &f.jr
	j.loaded, j.trimmed = true, now
	j.away = map[string]time.Time{}
	if j.problems == nil {
		// in memory only, like the poller's own: a problem still there after a restart is said once more,
		// and one that ended meanwhile is never left open in the journal (nothing would resolve it)
		j.problems = map[string]bool{}
	}
	entries, lines, dirty, err := readJournalFile(f.journalPath(), now)
	if err != nil {
		if !j.failing {
			f.Log("fleet: cannot read the journal", err)
		}
		j.failing = true
		return
	}
	if full {
		size := 0
		for _, l := range lines {
			size += len(l)
		}
		drop := 0
		for ; drop < len(lines) && int64(size) > journalCap*3/4; drop++ {
			size -= len(lines[drop])
		}
		entries, lines, dirty = entries[drop:], lines[drop:], dirty || drop > 0
	}
	if dirty {
		if err := file.WriteFileAtomic(f.journalPath(), bytes.Join(lines, nil)); err != nil {
			f.Log("fleet: cannot trim the journal", err)
		}
	}
	for i := range entries {
		if entries[i].Kind != KindBackupProblem && entries[i].Kind != KindBackupResolved {
			j.follow(&entries[i])
		}
		j.lastID = max(j.lastID, entries[i].ID)
	}
}

// readJournalFile is every line of path that parses and is not past
// journalKeep, oldest first, with its raw line; dirty when some were left out.
func readJournalFile(path string, now time.Time) (entries []JournalEntry, lines [][]byte, dirty bool, err error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, false, nil
	}
	if err != nil {
		return nil, nil, false, err
	}
	for len(data) > 0 {
		end := bytes.IndexByte(data, '\n')
		if end < 0 { // cut short: the next append must not run on from it
			dirty = true
			break
		}
		line := data[:end+1]
		data = data[end+1:]
		var e JournalEntry
		if json.Unmarshal(line, &e) != nil || e.ID <= 0 || now.Sub(e.At) > journalKeep {
			dirty = true
			continue
		}
		entries, lines = append(entries, e), append(lines, line)
	}
	return entries, lines, dirty, nil
}

func appendLine(path string, line []byte) error {
	w, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_, err = w.Write(line)
	if cerr := w.Close(); err == nil {
		err = cerr
	}
	return err
}

// Journal is GET /v1/fleet/journal: the lines before the id before (all when
// 0), of the box box (all when ""), newest first, limit at most, and whether
// there are more; on is false when this box is not a master.
func (f *Fleet) Journal(before int64, limit int, box string) (out []JournalEntry, more, on bool) {
	if _, on = f.snapshot(); !on {
		return nil, false, false
	}
	entries, _, _, err := readJournalFile(f.journalPath(), f.Now())
	if err != nil {
		f.Log("fleet: cannot read the journal", err)
	}
	sort.Slice(entries, func(a, b int) bool { return entries[a].ID > entries[b].ID })
	out = []JournalEntry{}
	for _, e := range entries {
		if (before > 0 && e.ID >= before) || (box != "" && e.Box != box) {
			continue
		}
		if len(out) == limit {
			return out, true, true
		}
		out = append(out, e)
	}
	return out, false, true
}

// noteBox notes a box event of kind; old is the name a rename replaced.
func (f *Fleet) noteBox(kind string, b Box, old string) {
	f.note(JournalEntry{Kind: kind, Box: b.ID, Name: b.Name, Old: old})
}

// noteOffline notes a box the offline alert is raised for. Since is when the
// master saw its tunnel go, when it saw it: not a LastSeen older than this
// run of the master (started), which may be an attach the master never saw end.
// The caller holds f.mu.
func (f *Fleet) noteOffline(b Box, started time.Time) {
	e := JournalEntry{Kind: KindBoxOffline, Box: b.ID, Name: b.Name}
	if !b.LastSeen.Before(started) {
		e.Since = b.LastSeen
	}
	f.note(e)
}

// noteBack notes a box whose tunnel attached: news only after a box_offline.
func (f *Fleet) noteBack(id, name string) {
	f.note(JournalEntry{Kind: KindBoxOnline, Box: id, Name: name})
}

// noteAction notes a relayed write: the row of the table it matched, never the
// path's other segments, the query or the body; what the box answered or why it
// did not. A route out of the table or an unknown box relayed nothing: no line.
func (f *Fleet) noteAction(boxID, method, path string, res Response, err error) {
	if errors.Is(err, ErrNotAllowed) || errors.Is(err, ErrNoBox) {
		return
	}
	e := JournalEntry{Kind: KindAction, Box: boxID, Name: f.boxName(boxID), Status: res.Status}
	e.Route, e.Target = routeOf(method, path)
	switch {
	case err == nil:
	case errors.Is(err, ErrOffline):
		e.Status, e.Result = 0, "offline"
	case errors.Is(err, ErrBusy):
		e.Status, e.Result = 0, "busy"
	case errors.Is(err, ErrTimeout):
		e.Status, e.Result = 0, "timeout"
	case errors.Is(err, context.Canceled):
		e.Status, e.Result = 0, "cancelled"
	default:
		e.Status, e.Result = 0, "failed"
	}
	f.note(e)
}

// noteBackup notes a backup problem when it starts and when it ends, not at
// every pass: the alert's key and sentence, made of names and fixed words.
func (f *Fleet) noteBackup(key, sentence string, problem bool) {
	id, _, _ := strings.Cut(strings.TrimPrefix(key, "fleet:"), ":")
	kind := KindBackupResolved
	if problem {
		kind = KindBackupProblem
	}
	f.note(JournalEntry{Kind: kind, Box: id, Name: f.boxName(id), Key: key, Text: sentence})
}

// boxName is the box's name now, "" when it is gone; the caller does not hold f.mu.
func (f *Fleet) boxName(id string) string {
	st, _ := f.snapshot()
	if i := indexOf(st.Boxes, id); i >= 0 {
		return st.Boxes[i].Name
	}
	return ""
}

// routeOf is the row of the table method+path matches, as "METHOD pattern" with
// a VM's {action} filled in, and the value of its first {id}.
func routeOf(method, path string) (route, target string) {
	segs := strings.Split(path, "/")
	for _, row := range allowed {
		pattern := strings.Split(row.pattern, "/")
		if row.method != method || !match(pattern, segs) {
			continue
		}
		for i, p := range pattern {
			switch {
			case p == "{action}":
				pattern[i] = segs[i]
			case p == "{id}" && target == "":
				target = segs[i]
			}
		}
		return method + " " + strings.Join(pattern, "/"), target
	}
	return "", ""
}

func cutText(s string) string {
	if len(s) > maxJournalText {
		s = strings.ToValidUTF8(s[:maxJournalText], "")
	}
	return s
}
