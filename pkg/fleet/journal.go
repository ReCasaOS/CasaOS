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
	"unicode"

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
	journalRetry       = time.Minute    // after a failure, nothing is read or written for this long
)

// A pass of the backup poller writes journalBackupsPerPass lines per box at most, the rest
// counted in one backup_more line; journalProblemsPerBox problems of a box are followed at most.
const journalBackupsPerPass, journalProblemsPerBox = 20, 200

// readJournalHook, when a test sets it, fails every read of the file.
var readJournalHook func() error

// maxJournalText bounds a sentence; names are cut like a hello's (cut).
const maxJournalText = 1024

// The kinds of a journal line. The dashboard words each; a kind it does not
// know gets a sentence of its own.
const (
	KindBoxOffline       = "box_offline"       // the offline alert's rule: no tunnel for offlineAfter; Since when the master saw it leave
	KindBoxOnline        = "box_online"        // its tunnel back after a box_offline; Since as that line said it
	KindBoxAdded         = "box_added"         //
	KindBoxRenamed       = "box_renamed"       // Old is the name it had
	KindBoxRemoved       = "box_removed"       //
	KindBoxCode          = "box_code"          // a new code: the old one is worth nothing
	KindMasterOn         = "master_on"         // Relay when over one
	KindMasterOff        = "master_off"        //
	KindRelayChanged     = "relay_changed"     // Relay is the new one
	KindAction           = "action"            // a relayed write: Route, Target, then Status or Result
	KindBackupProblem    = "backup_problem"    // Text as the alert has it
	KindBackupResolved   = "backup_resolved"   //
	KindBackupMore       = "backup_more"       // Count more backup lines of one pass, not written one by one
	KindQueueAdded       = "queue_added"       // an action that waits for its box: Route
	KindQueueSent        = "queue_sent"        // it left when the box came back (its own action line says what the box answered); Since when it was asked
	KindQueueCancelled   = "queue_cancelled"   // Since when it was asked
	KindQueueExpired     = "queue_expired"     // it waited too long and was dropped unsent; Since when it was asked
	KindHandoverOut      = "handover_out"      // the master role is being given to Box (Name), past the point of no return
	KindHandoverIn       = "handover_in"       // this box took the master role from Name
	KindHandoverFollowed = "handover_followed" // this box follows a new master, Name
	KindQueueFailed      = "queue_failed"      // given up: the box was back and did not take it, try after try (their action lines say why); Since when it was asked
	KindSwarmOn          = "swarm_on"          // the master turned the cluster on; Text is the mode and the address (fleet 100.64.0.1, local 192.168.1.10)
	KindSwarmOff         = "swarm_off"         // the master turned it off
	KindSwarmJoin        = "swarm_join"        // a box joined (Status 200), or did not: Result is a reason (not_accepted, podman, other_swarm...), offline, timeout, failed or rotation_failed (the join tokens could not be renewed); Text why
	KindSwarmRemoved     = "swarm_removed"     // the master took the box out of the cluster
	KindSwarmLeft        = "swarm_left"        // the box left on its own (from the box itself, or by leaving the fleet), seen when it came back
	KindSwarmToldLeave   = "swarm_told_leave"  // a box back after the cluster was turned off or the box removed was told to leave it
	KindSwarmRole        = "swarm_role"        // the box's node is now Text: manager or worker
	KindSwarmLabels      = "swarm_labels"      // the owner changed the box's free labels
	KindSwarmLeaveFailed = "swarm_leave_failed" // the cluster went off but the box did not leave it: Text why; asked again when it comes back or the state is read
)

// JournalEntry is one line. Never a body, a query or a key; of what a box sent,
// only names cut short to plain characters (an app, a destination, an {id}).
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
	Key    string `json:"-"`                // a backup problem's alert key, in memory only: it holds the names as the box sent them
	Text   string `json:"text,omitempty"`
	Count  int    `json:"count,omitempty"`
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
	retry    time.Time            // nothing is tried before then
}

func (f *Fleet) journalPath() string { return filepath.Join(f.Root, StateDir, "journal.jsonl") }

// note appends e, stamped now with the next id. It never fails: a write that
// does not go through is said once in the log, nothing is tried for
// journalRetry, and the next note reloads the file. A box said offline twice,
// or back without being said away, and a backup problem said again or resolved
// without being said, are not written.
func (f *Fleet) note(e JournalEntry) {
	f.jr.mu.Lock()
	defer f.jr.mu.Unlock()
	f.noteLocked(e)
}

// noteLocked is note, the caller holding jr.mu; it says whether the line was written.
func (f *Fleet) noteLocked(e JournalEntry) bool {
	j := &f.jr
	now := f.Now()
	if !f.readyJournal(now) || !j.news(&e) {
		return false
	}
	e.ID, e.At = j.lastID+1, now
	e.Name, e.Old, e.Target, e.Text = cut(e.Name), cut(e.Old), cut(e.Target), cutText(e.Text)
	line, err := json.Marshal(e)
	if err == nil {
		err = appendLine(f.journalPath(), append(line, '\n'))
	}
	if err != nil {
		f.journalFailed(now, "fleet: cannot write the journal", err)
		return false
	}
	j.failing, j.lastID = false, e.ID
	j.follow(e)
	return true
}

// readyJournal says whether a line may be appended now: the file loaded (the
// first time, then daily, dropping what is past journalKeep) and under the cap.
func (f *Fleet) readyJournal(now time.Time) bool {
	j := &f.jr
	if now.Before(j.retry) {
		return false
	}
	if !j.loaded || now.Sub(j.trimmed) >= journalDaily {
		return f.trimJournal(now)
	}
	if info, err := os.Stat(f.journalPath()); err == nil && info.Size()+2*maxJournalText > journalCap {
		return f.trimJournal(now)
	}
	return true
}

// journalFailed logs err once until a write goes through again, and holds every
// read and write for journalRetry: a full disk is not read 5 MiB for each line.
func (f *Fleet) journalFailed(now time.Time, msg string, err error) {
	j := &f.jr
	if !j.failing {
		f.Log(msg, err)
	}
	j.failing, j.loaded, j.retry = true, false, now.Add(journalRetry)
}

// news says whether e is worth a line, given the open sets; a box back takes the Since it went away with.
func (j *journal) news(e *JournalEntry) bool {
	switch e.Kind {
	case KindBoxOffline:
		_, away := j.away[e.Box]
		return !away
	case KindBoxOnline:
		since, away := j.away[e.Box]
		e.Since = since
		return away
	case KindBackupProblem:
		return !j.problems[e.Key]
	case KindBackupResolved:
		return j.problems[e.Key]
	}
	return true
}

// follow keeps the open sets in step with a line written.
func (j *journal) follow(e JournalEntry) {
	switch e.Kind {
	case KindBoxOffline:
		j.away[e.Box] = e.Since
	case KindBoxOnline, KindBoxRemoved:
		delete(j.away, e.Box)
	case KindBackupProblem:
		j.problems[e.Key] = true
	case KindBackupResolved:
		delete(j.problems, e.Key)
	}
}

// trimJournal reads the file back: the open sets and the last id from it, and
// rewritten without the lines past journalKeep or that do not parse (a write
// cut short) and, over the cap, without the oldest down to three quarters of
// it. It says whether a line may be appended: not when the file could not be
// read (its ids are unknown) or a needed rewrite failed (a torn tail would run
// into the next line). The caller holds jr.mu.
func (f *Fleet) trimJournal(now time.Time) bool {
	j := &f.jr
	entries, lines, dirty, err := readJournalFile(f.journalPath(), now)
	if err != nil {
		f.journalFailed(now, "fleet: cannot read the journal", err)
		return false
	}
	size := 0
	for _, l := range lines {
		size += len(l)
	}
	if int64(size)+2*maxJournalText > journalCap {
		drop := 0
		for ; drop < len(lines) && int64(size) > journalCap*3/4; drop++ {
			size -= len(lines[drop])
		}
		entries, lines, dirty = entries[drop:], lines[drop:], true
	}
	if dirty {
		if err := file.WriteFileAtomic(f.journalPath(), bytes.Join(lines, nil)); err != nil {
			f.journalFailed(now, "fleet: cannot trim the journal", err)
			return false
		}
	}
	j.loaded, j.trimmed = true, now
	j.away = map[string]time.Time{}
	if j.problems == nil {
		// in memory only, like the poller's own: a problem still there after a restart is said once more,
		// and one that ended meanwhile is never left open in the journal (nothing would resolve it)
		j.problems = map[string]bool{}
	}
	for _, e := range entries {
		if e.Kind != KindBackupProblem && e.Kind != KindBackupResolved {
			j.follow(e)
		}
		j.lastID = max(j.lastID, e.ID)
	}
	return true
}

// readJournalFile is every line of path that parses and is not past
// journalKeep, oldest first, with its raw line; dirty when some were left out.
func readJournalFile(path string, now time.Time) (entries []JournalEntry, lines [][]byte, dirty bool, err error) {
	data, err := os.ReadFile(path)
	if readJournalHook != nil {
		data, err = nil, readJournalHook()
	}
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
	var sent afterSend
	switch {
	case err == nil:
	case errors.As(err, &sent) && answerMayBeLost[e.Route]:
		e.Status, e.Result = 0, "sent"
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

// backupNote is one call of the BackupProblem hook.
type backupNote struct {
	key, sentence string
	problem       bool
}

// noteBackups notes one pass's backup calls of a box: a problem when it starts
// and when it ends, not at every pass, with the alert's sentence (names cut
// short, fixed words). journalBackupsPerPass lines at most, the rest counted in
// one backup_more line; journalProblemsPerBox problems of the box followed at
// most, the next ones not said at all.
func (f *Fleet) noteBackups(boxID string, notes []backupNote) {
	if len(notes) == 0 {
		return
	}
	name := f.boxName(boxID)
	j := &f.jr
	j.mu.Lock()
	defer j.mu.Unlock()
	if !f.readyJournal(f.Now()) {
		return
	}
	prefix := "fleet:" + boxID + ":"
	followed := 0
	for key := range j.problems {
		if strings.HasPrefix(key, prefix) {
			followed++
		}
	}
	written, more := 0, 0
	for _, n := range notes {
		e := JournalEntry{Kind: KindBackupResolved, Box: boxID, Name: name, Key: n.key, Text: n.sentence}
		if n.problem {
			e.Kind = KindBackupProblem
		}
		if !j.news(&e) {
			continue
		}
		if n.problem {
			if followed >= journalProblemsPerBox {
				continue
			}
			followed++
		}
		if written == journalBackupsPerPass { // counted below, followed all the same
			j.follow(e)
			more++
			continue
		}
		if f.noteLocked(e) {
			written++
		}
	}
	if more > 0 {
		f.noteLocked(JournalEntry{Kind: KindBackupMore, Box: boxID, Name: name, Count: more})
	}
}

// afterSend is an error of a relayed request that reached the box: its answer
// was lost (the tunnel went, the time ran out, the caller left). Its text and
// errors.Is are the wrapped error's.
type afterSend struct{ error }

func (e afterSend) Unwrap() error { return e.error }

// answerMayBeLost are the rows whose answer a box may not live to send: once
// sent, they are journaled "sent", whatever came back.
var answerMayBeLost = map[string]bool{"PUT /v1/sys/state/restart": true, "PUT /v1/sys/state/off": true}

// shortName is a name a box sent, as a sentence of the master may hold it:
// letters, digits, spaces and . _ - + @ ( ) only, shortNameRunes at most.
func shortName(s string) string {
	var b strings.Builder
	n := 0
	for _, r := range s {
		if n == shortNameRunes {
			b.WriteString("…")
			break
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == ' ' || strings.ContainsRune("._-+@()", r) {
			b.WriteRune(r)
			n++
		}
	}
	return b.String()
}

const shortNameRunes = 48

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
