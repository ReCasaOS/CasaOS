package fleet

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"
)

// A change of master (handover) moves the master role from this box, O, to
// another box of the fleet, N, already on the relay's private network. Nothing
// is asked of the relay and nothing changes on the network: the list of boxes
// (key hashes only) and the fleet's relay file move to N, and each box keeps its
// key and only changes the address and the certificate it follows.
//
// Orders travel as ctl frames, from a master to one of its boxes, in the tunnel
// that box dialed to the certificate it pins: never a route, never from a box.
//
//   - prepare -> N: the list, the relay and the fleet, the next gen. N keeps them
//     in handover-in.json and answers its address and certificate.
//   - next -> every other box online: N's address, certificate and gen, kept in
//     member.json (Next), nothing else.
//   - commit -> N, with the fleet's secret: N writes relay.json, master.json, then
//     its own member.json, and becomes the master. From the moment O sends it, O
//     only goes forward: it checks that N took the role by dialing N with its own
//     box's key (101: done; 401: not yet, commit is sent again).
//   - O steps down: a post (moved.json) first, relay.json removed, member.json
//     names N, master.json removed. O never deletes the fleet at the relay.
//   - abort -> N: before commit only.
//   - cancel, by the owner, after commit, when N is gone for good: O renews the
//     fleet's secret at the relay first (N's copy then opens nothing), takes the
//     gen of the cancelled change for itself, tells its boxes to forget N and
//     that gen, and stays the master.
//
// A box moves to N only once N took its key in a tunnel (follow): when O answers
// 409 with X-Fleet-Moved (the post), when O refuses its key with a Next known,
// or when O has been silent for silentMaster with a Next known.
//
// Each write is one file, written atomically, and a crash after any of them
// leaves every box on a master that works: before commit, O; after, N or O (both
// accept the keys until O steps down); after O stepped down, N, the boxes that
// were away sent on by the post.

// The handover's waits, replaced by tests.
var (
	ctlWait       = 30 * time.Second    // how long a master waits for a box's answer to a ctl frame
	handoverRetry = time.Minute         // O: between two checks that N took the role
	rotateRetry   = 15 * time.Minute    // a failed renewal of the secret is asked again after
	maxGen        = 1 << 30             // no fleet changes master that often: a bigger gen is forged
	nextKeep      = 7 * 24 * time.Hour  // a box keeps the next master it was told of this long
	postKeep      = 90 * 24 * time.Hour // O keeps its post this long
	inKeep        = 24 * time.Hour      // N drops a handover that was never committed after this
	maxHandBoxes  = 1000                // a prepare's list is refused beyond this
	movedHeader   = "X-Fleet-Moved"     // the post's answer: where the master went
	handoverSteps = []string{"preparing", "prepared", "committed", "cancelling", "down"}
)

var (
	errHandoverNoRelay = errors.New("the master does not run over a relay: a change of master needs one")
	errHandoverSelf    = errors.New("this box is the master already")
	errHandoverOffline = errors.New("the box is offline: it must be online to take the role")
	errHandoverOld     = errors.New("the box's ReCasaOS is too old to take the role: update it first")
	errNotYet          = errors.New("the new master has not taken the role yet")
	errHandoverNoNode  = errors.New("this box is not found on the relay's private network: try again once it is")
	errNoFleetID       = errors.New("this box joined the fleet with an older code: give it a new code from the master, then try again")
	errSecretInDoubt   = errors.New("the relay has not confirmed the fleet secret's last renewal yet: this box asks it again, try later")
	errNothingPrepared = errors.New("no change of master is prepared for this order")
	errHandoverBusy    = errors.New("this box is busy with its fleet settings: try again")
	errNothingToCancel = errors.New("no change of master waits to be cancelled: only one whose new master never confirmed can be")
	errNewMasterTook   = errors.New("the new master took the role: the change of master ends now")
	errSecretDead      = errors.New("the fleet's secret no longer works at the relay: the new master may have taken the role; nothing was cancelled")
)

// ErrCancelNoRenewal refuses a cancel the relay cannot make safe: it cannot
// renew the fleet's secret, so the box that was to become the master keeps one
// that still works there. Asked again with withoutRenewal, the cancel goes on.
var ErrCancelNoRenewal = errors.New("the relay cannot renew the fleet's secret: the box that was to become the master keeps a copy that still works at the relay")

// handoverOut is handover.json, on O.
type handoverOut struct {
	Hid        string            `json:"hid"`
	Gen        int               `json:"gen"`
	To         string            `json:"to"`
	ToName     string            `json:"to_name"`
	Step       string            `json:"step"` // preparing | prepared | committed | cancelling | down
	SelfID     string            `json:"self_id"`
	SelfKey    string            `json:"self_key"`
	SelfName   string            `json:"self_name"`
	SelfNode   string            `json:"self_node"`
	URL        string            `json:"url,omitempty"`
	CertSHA256 string            `json:"cert_sha256,omitempty"`
	Relay      string            `json:"relay"`
	FleetID    string            `json:"fleet_id"`
	Keys       map[string]string `json:"keys"` // the boxes that follow N, by id: their key hash, for the post
	Started    time.Time         `json:"started"`
	NoRenewal  bool              `json:"no_renewal,omitempty"` // the owner cancels knowing the relay cannot renew the secret
	Renewed    bool              `json:"renewed,omitempty"`    // the cancel's renewal is done (or refused for good, with NoRenewal)
	Rotation   string            `json:"rotation,omitempty"`   // what it was: done | unsupported
}

// handoverIn is handover-in.json, on N. The secret is there only from commit on.
type handoverIn struct {
	Hid        string    `json:"hid"`
	Gen        int       `json:"gen"`
	From       string    `json:"from"`
	FromName   string    `json:"from_name"`
	Boxes      []Box     `json:"boxes"`
	Relay      string    `json:"relay"`
	FleetID    string    `json:"fleet_id"`
	Secret     string    `json:"secret,omitempty"`
	SelfKey    string    `json:"self_key"`
	URL        string    `json:"url"`
	CertSHA256 string    `json:"cert_sha256"`
	NetAddr    string    `json:"net_addr"`
	Step       string    `json:"step"` // prepared | committing
	At         time.Time `json:"at"`
	// Prev is member.json as it was at the prepare: what this box goes back to
	// when the old master cancelled the change while this box was away.
	Prev *MemberState `json:"prev,omitempty"`
}

// post is moved.json, on O once it stepped down: where the master went, for the
// boxes that were away.
type post struct {
	NextMaster
	Keys  map[string]string `json:"keys"`
	Total int               `json:"total"`
}

// The bodies of the ctl frames.
type (
	ctlPrepare struct {
		Hid      string `json:"hid"`
		Gen      int    `json:"gen"`
		From     string `json:"from"`
		FromName string `json:"from_name"`
		Relay    string `json:"relay"`
		FleetID  string `json:"fleet_id"`
		Boxes    []Box  `json:"boxes"`
	}
	ctlPrepared struct {
		URL        string `json:"url"`
		CertSHA256 string `json:"cert_sha256"`
	}
	ctlCommit struct {
		Hid    string `json:"hid"`
		Gen    int    `json:"gen"`
		Secret string `json:"secret"`
	}
	ctlAbort struct {
		Hid  string `json:"hid"`
		Gen  int    `json:"gen,omitempty"`  // the master's gen, raised to on the box
		Upto int    `json:"upto,omitempty"` // a next master of a gen up to it is stale and forgotten; a later one stays
	}
	ctlUnpost struct {
		Keep []string `json:"keep"`
	}
)

// HandoverStatus is O's change of master, in GET /v1/fleet.
type HandoverStatus struct {
	To      string    `json:"to"`
	ToName  string    `json:"to_name"`
	Step    string    `json:"step"`
	URL     string    `json:"url,omitempty"`
	Error   string    `json:"error,omitempty"`
	Started time.Time `json:"started"`
}

// MovedStatus is O after it stepped down: where the master went, and how many
// boxes the post still waits for.
type MovedStatus struct {
	To      string    `json:"to"`
	URL     string    `json:"url"`
	Waiting int       `json:"waiting"`
	Total   int       `json:"total"`
	Until   time.Time `json:"until"`
}

// silentMaster is how long a box waits on a silent master before it tries the
// next one it was told of; atomic, as a test shortens it while boxes run.
var silentMaster = func() *atomic.Int64 {
	var d atomic.Int64
	d.Store(int64(15 * time.Minute))
	return &d
}()

// handoverRun is the change of master this box runs: one at a time.
type handoverRun struct {
	mu      sync.Mutex
	running bool
	rotAt   time.Time // the last renewal of the secret asked again
	err     string    // why the last one stopped, for the status
	ended   string    // how: failed, or cancelled by the owner
	ctx     context.Context
	stop    context.CancelFunc // ends the run under way
	done    chan struct{}      // closed when it ended
}

func (f *Fleet) handoverPath() string   { return filepath.Join(f.Root, StateDir, "handover.json") }
func (f *Fleet) handoverInPath() string { return filepath.Join(f.Root, StateDir, "handover-in.json") }
func (f *Fleet) postPath() string       { return filepath.Join(f.Root, StateDir, "moved.json") }

// ErrHandoverPending: a change of master is under way on this box, and what was
// asked would end the fleet at its relay, or change what is being handed over.
var ErrHandoverPending = errors.New("a change of master is under way on this box: wait for it to end")

// handoverPending says whether either handover file exists: while one does,
// nothing deletes the fleet at its relay or leaves its private network.
// oldMasterBehind says this box took the master role from one that has not
// become a box of it yet: that box still waits on the fleet at the relay, so
// the fleet must not be deleted, moved or handed on meanwhile. Removing the old
// master from the fleet (gone for good) lifts it. The caller does not hold f.mu.
func (f *Fleet) oldMasterBehind() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	st, on := f.master()
	return on && st.PostTo != "" && slices.Contains(st.Pending, st.PostTo) && indexOf(st.Boxes, st.PostTo) >= 0
}

// errOldMasterBehind refuses what would delete, move or hand on the fleet while
// the old master has not followed: a change of master under way, for the routes.
var errOldMasterBehind = pendingError("the change of master has not finished: wait until the old master has become a box of this one, or remove it from the fleet if it is gone for good")

// pendingError is a refusal of its own words that counts as ErrHandoverPending.
type pendingError string

func (e pendingError) Error() string        { return string(e) }
func (e pendingError) Is(target error) bool { return target == ErrHandoverPending }

func (f *Fleet) handoverPending() bool {
	for _, p := range []string{f.handoverPath(), f.handoverInPath()} {
		if _, err := os.Lstat(p); err == nil {
			return true
		}
	}
	return false
}

// cutHere asks the test's cut before a handover write.
func (f *Fleet) cutHere(what string) error {
	if f.cut != nil {
		return f.cut(what)
	}
	return nil
}

// hsave and hremove are the handover's writes, each behind cutHere.
func (f *Fleet) hsave(path string, v any) error {
	if err := f.cutHere(filepath.Base(path)); err != nil {
		return err
	}
	if err := saveJSON(path, v); err != nil {
		return err
	}
	return f.syncOf(filepath.Dir(path))
}

func (f *Fleet) hremove(path string) error {
	if err := f.cutHere("rm " + filepath.Base(path)); err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := f.syncOf(filepath.Dir(path)); err != nil {
		return fmt.Errorf("%w: %w", errUnsynced, err)
	}
	return nil
}

// errUnsynced: hremove removed the file, but its folder could not be synced after.
var errUnsynced = errors.New("removed, its folder not synced")

// gone says hremove's file is gone: removed, even if its folder could not be
// synced after. What the removal stands for is done then, and never again: the
// caller still returns the error.
func gone(err error) bool { return err == nil || errors.Is(err, errUnsynced) }

// absent says path is surely not there: a file that cannot be read may be.
func absent(path string) bool {
	_, err := os.Stat(path)
	return errors.Is(err, fs.ErrNotExist)
}

func (f *Fleet) syncOf(dir string) error {
	if p := f.syncDir.Load(); p != nil {
		return (*p)(dir)
	}
	return syncDir(dir)
}

// syncDir makes a rename or a removal in dir last through a power cut before the
// next step relies on it (the order frames sent once a step is written): a
// failure fails the write. A system or filesystem that cannot sync a folder
// (Windows, some network filesystems) is not a failure.
func syncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("cannot sync %s: %w", dir, err)
	}
	defer d.Close()
	if err := d.Sync(); err != nil && !errors.Is(err, errors.ErrUnsupported) && !errors.Is(err, syscall.EINVAL) && !errors.Is(err, syscall.ENOTSUP) {
		return fmt.Errorf("cannot sync %s: %w", dir, err)
	}
	return nil
}

func (f *Fleet) loadOut() (handoverOut, bool) {
	var h handoverOut
	if !f.loadJSON(f.handoverPath(), &h) || !slices.Contains(handoverSteps, h.Step) || ValidMasterURL(h.Relay) != nil {
		return handoverOut{}, false
	}
	return h, true
}

func (f *Fleet) loadIn() (handoverIn, bool) {
	var h handoverIn
	if !f.loadJSON(f.handoverInPath(), &h) || h.Hid == "" {
		return handoverIn{}, false
	}
	return h, true
}

// loadPost reads moved.json; an expired one is removed.
func (f *Fleet) loadPost() (post, bool) {
	var p post
	if !f.loadJSON(f.postPath(), &p) || ValidMasterURL(p.URL) != nil {
		return post{}, false
	}
	if !p.Until.IsZero() && !f.Now().Before(p.Until) {
		f.hremove(f.postPath())
		return post{}, false
	}
	return p, true
}

// ---------------------------------------------------------------- O, the master that gives the role

// Handover starts giving the master role to box id: checked here, run in the
// background (HandoverStatus says how it goes). The box must be online, over the
// same relay, with a core that knows how.
func (f *Fleet) Handover(id string) error {
	f.relayMu.Lock()
	defer f.relayMu.Unlock()
	if f.handoverPending() {
		return ErrHandoverPending
	}
	if f.oldMasterBehind() {
		return errOldMasterBehind
	}
	f.mu.Lock()
	st, on := f.master()
	online := f.tunnels[id] != nil
	m, member := f.loadMember()
	f.mu.Unlock()
	if !on {
		return ErrMasterOff
	}
	if f.SwarmOn() { // the new master would be no manager of the cluster: not in this lot
		return ErrSwarmOn
	}
	if st.Relay == "" {
		return errHandoverNoRelay
	}
	i := indexOf(st.Boxes, id)
	switch {
	case i < 0:
		return ErrNoBox
	case st.Boxes[i].Self:
		return errHandoverSelf
	case !online:
		return errHandoverOffline
	case !slices.Contains(st.Boxes[i].Caps, CapHandover):
		return errHandoverOld
	}
	rs, err := f.relayFor(context.Background(), st)
	if err != nil {
		return err
	}
	if rs.NextSecret != "" { // the relay may hold the new one already: N must not get a secret that no longer opens the fleet
		return errSecretInDoubt
	}
	hostname, err := f.Hostname()
	if err != nil {
		return err
	}
	// The name this box has on the relay's network, as the relay says: a box that
	// became the master by a change of master joined it under b-<id>, not its hostname.
	ctx, cancel := context.WithTimeout(context.Background(), relayTimeout)
	nodes, err := f.RelayAPI.FleetNodes(ctx, rs.Relay, rs.FleetID, rs.Secret)
	cancel()
	if err != nil {
		return err
	}
	selfNode := ""
	for _, n := range nodes {
		if st.NetAddr != "" && n.IP == st.NetAddr {
			selfNode = n.Hostname
		}
	}
	if selfNode == "" || netHostname(selfNode) != selfNode {
		return errHandoverNoNode
	}
	// This box's own entry in N's list, with the key it will dial N with: its
	// self-enrolled one when it has it, else a new one made now.
	selfID, selfKey, selfName := "", "", hostname
	for _, b := range st.Boxes {
		if b.Self && member && f.namesSelf(m) && m.BoxID == b.ID {
			selfID, selfKey, selfName = b.ID, m.Key, b.Name
		}
	}
	if selfID == "" {
		if selfKey, _, err = NewKey(); err != nil {
			return err
		}
		selfID = newID()
	}
	keys := map[string]string{}
	for _, b := range st.Boxes {
		if b.ID != id && !b.Self {
			keys[b.ID] = b.KeyHash
		}
	}
	h := handoverOut{
		Hid: newID(), Gen: st.Gen + 1, To: id, ToName: st.Boxes[i].Name, Step: "preparing",
		SelfID: selfID, SelfKey: selfKey, SelfName: selfName, SelfNode: selfNode,
		Relay: rs.Relay, FleetID: rs.FleetID, Keys: keys, Started: f.Now(),
	}
	if !f.claimHandover() {
		return ErrHandoverPending
	}
	if err := f.hsave(f.handoverPath(), h); err != nil {
		f.releaseHandover()
		return err
	}
	f.ho.mu.Lock()
	f.ho.err = ""
	f.ho.mu.Unlock()
	f.goRun(h)
	return nil
}

// claimHandover makes this box's run the only one; false when one runs.
func (f *Fleet) claimHandover() bool {
	f.ho.mu.Lock()
	defer f.ho.mu.Unlock()
	if f.ho.running {
		return false
	}
	f.ho.running = true
	return true
}

func (f *Fleet) releaseHandover() {
	f.ho.mu.Lock()
	f.ho.running = false
	f.ho.mu.Unlock()
}

// runHandover drives O's side to its end; the caller claimed the run.
func (f *Fleet) runHandover(h handoverOut) {
	ctx, stop, done := f.registerRun()
	f.runWith(ctx, stop, done, h)
}

// goRun is runHandover in a goroutine, registered first: a cancel that comes
// at once finds a run it can stop.
func (f *Fleet) goRun(h handoverOut) {
	ctx, stop, done := f.registerRun()
	go f.runWith(ctx, stop, done, h)
}

func (f *Fleet) registerRun() (context.Context, context.CancelFunc, chan struct{}) {
	f.ho.mu.Lock()
	defer f.ho.mu.Unlock()
	parent := f.ho.ctx
	if parent == nil {
		parent = context.Background()
	}
	ctx, stop := context.WithCancel(parent)
	done := make(chan struct{})
	f.ho.stop, f.ho.done = stop, done
	return ctx, stop, done
}

func (f *Fleet) runWith(ctx context.Context, stop context.CancelFunc, done chan struct{}, h handoverOut) {
	defer func() {
		stop()
		f.ho.mu.Lock()
		f.ho.running, f.ho.stop = false, nil
		f.ho.mu.Unlock()
		close(done)
	}()
	if h.Step == "cancelling" {
		f.resumeCancel(ctx, h)
		return
	}
	if h.Step == "preparing" || h.Step == "prepared" {
		if err := f.prepareAndCommit(&h); err != nil {
			f.abortHandover(h, err)
			return
		}
	}
	f.finishHandover(ctx, h)
}

// handoverFailed keeps why the change of master stopped, for the status.
func (f *Fleet) handoverFailed(err error) {
	f.ho.mu.Lock()
	f.ho.err, f.ho.ended = err.Error(), "failed"
	f.ho.mu.Unlock()
}

// prepareAndCommit runs the steps that can still be undone, then sends commit.
func (f *Fleet) prepareAndCommit(h *handoverOut) error {
	f.mu.Lock()
	st, on := f.master()
	f.mu.Unlock()
	if !on || indexOf(st.Boxes, h.To) < 0 {
		return ErrNoBox
	}
	list := make([]Box, 0, len(st.Boxes)+1)
	for _, b := range st.Boxes {
		if b.Self {
			continue // this box's entry is the one below
		}
		b.Self = b.ID == h.To
		list = append(list, b)
	}
	list = append(list, Box{ID: h.SelfID, Name: h.SelfName, KeyHash: KeyHash(h.SelfKey), CreatedAt: f.Now(), LastSeen: f.Now(), NodeName: h.SelfNode, Caps: []string{CapHandover, CapSwarm}, Hostname: h.SelfName})
	rs, ok := f.loadRelay()
	if !ok {
		return errRelayLost
	}
	res, err := f.control(h.To, "prepare", ctlPrepare{Hid: h.Hid, Gen: h.Gen, From: h.SelfID, FromName: h.SelfName, Relay: rs.Relay, FleetID: rs.FleetID, Boxes: list})
	if err != nil {
		return fmt.Errorf("%s could not get ready: %w", h.ToName, err)
	}
	var ready ctlPrepared
	if json.Unmarshal(res, &ready) != nil || !followable(ready.URL, ready.CertSHA256) {
		return fmt.Errorf("%s gave no address and certificate the boxes could follow", h.ToName)
	}
	h.Step, h.URL, h.CertSHA256 = "prepared", ready.URL, ready.CertSHA256
	if err := f.hsave(f.handoverPath(), *h); err != nil {
		return err
	}
	f.tellNext(*h, st)
	// from the moment commit leaves, only forward: written before it does
	h.Step = "committed"
	if err := f.hsave(f.handoverPath(), *h); err != nil {
		return err
	}
	f.note(JournalEntry{Kind: KindHandoverOut, Box: h.To, Name: h.ToName})
	f.sendCommit(*h) //nolint:errcheck // finishHandover checks N
	return nil
}

// tellNext tells every other box online that knows how where the master goes.
func (f *Fleet) tellNext(h handoverOut, st MasterState) {
	next := NextMaster{URL: h.URL, CertSHA256: h.CertSHA256, Gen: h.Gen, Name: h.ToName}
	var wg sync.WaitGroup
	for _, b := range st.Boxes {
		if b.Self || b.ID == h.To || !slices.Contains(b.Caps, CapHandover) {
			continue
		}
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			if _, err := f.control(id, "next", next); err != nil && !errors.Is(err, ErrOffline) {
				f.Log("fleet: a box was not told of the new master; the post will send it on", err)
			}
		}(b.ID)
	}
	wg.Wait()
}

// sendCommit hands N the secret; what N answers does not matter: finishHandover checks.
func (f *Fleet) sendCommit(h handoverOut) error {
	rs, ok := f.loadRelay()
	if !ok {
		return nil // stepped down already, or the file was lost: N is checked all the same
	}
	_, err := f.control(h.To, "commit", ctlCommit{Hid: h.Hid, Gen: h.Gen, Secret: rs.Secret})
	if err != nil {
		f.Log("fleet: the new master did not confirm the switch yet; this box checks again", err)
	}
	return err
}

// abortHandover ends a change of master before commit: N is told, the file goes.
func (f *Fleet) abortHandover(h handoverOut, cause error) {
	f.control(h.To, "abort", ctlAbort{Hid: h.Hid}) //nolint:errcheck // N drops its file after inKeep anyway
	f.clearNexts(h.To, h.Gen)
	if err := f.hremove(f.handoverPath()); err != nil {
		f.Log("fleet: cannot remove handover.json", err)
	}
	f.handoverFailed(fmt.Errorf("nothing changed: %w", cause))
}

// clearNexts tells every box online but N to forget the next master it was told
// of; a box offline now is told when it comes back (attach).
func (f *Fleet) clearNexts(to string, upto int) {
	f.mu.Lock()
	st, _ := f.master()
	f.mu.Unlock()
	clear := ctlAbort{Gen: st.Gen, Upto: upto}
	var wg sync.WaitGroup
	for _, b := range st.Boxes {
		if b.Self || b.ID == to || !slices.Contains(b.Caps, CapHandover) {
			continue
		}
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			f.control(id, "abort", clear) //nolint:errcheck // offline: told at its next attach
		}(b.ID)
	}
	wg.Wait()
}

// giveUpCommitted ends a change of master N refused to finish because it no
// longer had it prepared (it dropped the prepare, or never kept it): N never
// took the role, so this box stays the master; the secret the commit carried is
// renewed at the relay.
func (f *Fleet) giveUpCommitted(h handoverOut) {
	f.abortHandover(h, fmt.Errorf("%s no longer had the change prepared", h.ToName))
	f.mu.Lock()
	if st, on := f.master(); on {
		st.SecretRotation = "pending"
		if err := f.saveMaster(st); err != nil {
			f.Log("fleet: cannot record the secret's rotation", err)
		}
	}
	f.mu.Unlock()
	go f.rotateSecret()
}

// CancelHandover is the owner's way back from a change of master whose new master
// never confirmed (step committed), when that box is gone for good: this box
// renews the fleet's secret at the relay, then stays the master. withoutRenewal
// is the owner's answer to ErrCancelNoRenewal. A cancel the relay left in doubt
// (step cancelling) goes on in the background, and may be asked again.
func (f *Fleet) CancelHandover(withoutRenewal bool) error {
	h, ok := f.loadOut()
	switch {
	case ok && h.Step == "down":
		return errNewMasterTook
	case !ok || (h.Step != "committed" && h.Step != "cancelling"):
		return errNothingToCancel
	}
	// the run that waits on N stops, and nothing else starts meanwhile
	if !f.stopRun() || !f.claimHandover() {
		return errHandoverBusy
	}
	h, ok = f.loadOut()
	if !ok || (h.Step != "committed" && h.Step != "cancelling") {
		if ok {
			f.goRun(h) // it moved on meanwhile: it goes on
			return errNewMasterTook
		}
		f.releaseHandover()
		return errNothingToCancel
	}
	if f.newMasterUp(h) {
		h.Step = "committed"
		f.goRun(h)
		return errNewMasterTook
	}
	h.Step, h.NoRenewal = "cancelling", h.NoRenewal || withoutRenewal
	err := f.cancelHandover(h)
	if err == nil {
		f.releaseHandover()
		return nil
	}
	if now, ok := f.loadOut(); ok {
		f.goRun(now) // committed: waiting on N, as before; cancelling: tried again every minute
	} else {
		f.releaseHandover()
	}
	return err
}

// stopRun ends the run under way, if any; false when it does not end in time,
// and then it starts again by itself once it did, so that no change of master is
// left without a run.
func (f *Fleet) stopRun() bool {
	f.ho.mu.Lock()
	stop, done := f.ho.stop, f.ho.done
	f.ho.mu.Unlock()
	if stop == nil {
		return true
	}
	stop()
	select {
	case <-done:
		return true
	case <-time.After(ctlWait + relayTimeout):
		go func() {
			<-done
			if h, ok := f.loadOut(); ok && f.claimHandover() {
				f.runHandover(h)
			}
		}()
		return false
	}
}

// newMasterUp says whether N answers as the master, when that still decides
// the way: before this box asked the relay for a new secret. After, the cancel
// goes on: stepping down would leave the fleet with a secret no box holds.
func (f *Fleet) newMasterUp(h handoverOut) bool {
	if h.Renewed {
		return false
	}
	if rs, ok := f.loadRelay(); ok && (rs.NextSecret != "" || rs.RenewedFor == h.Hid) {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), relayTimeout)
	defer cancel()
	return f.probeNext(ctx, h) == nil
}

// resumeCancel finishes a cancel a stop cut or the relay left in doubt, every
// handoverRetry; when the relay says it cannot be done, the change of master
// waits on N again. The caller claimed the run.
func (f *Fleet) resumeCancel(ctx context.Context, h handoverOut) {
	for {
		if f.newMasterUp(h) {
			h.Step = "committed"
			if err := f.hsave(f.handoverPath(), h); err == nil {
				f.finishHandover(ctx, h)
				return
			}
		} else if err := f.cancelHandover(h); err == nil {
			return
		} else {
			f.Log("fleet: the change of master is not cancelled yet", err)
		}
		now, ok := f.loadOut()
		if !ok {
			return
		}
		if now.Step == "committed" {
			f.finishHandover(ctx, now)
			return
		}
		h = now
		select {
		case <-ctx.Done():
			return
		case <-time.After(handoverRetry):
		}
	}
}

// cancelHandover runs the cancel's writes, each behind cutHere: handover.json
// says cancelling, the secret is renewed (relay.json), handover.json says
// renewed, master.json takes the gen of the cancelled change, handover.json
// goes; then the boxes forget N. Only an answer of the relay that says the
// secret did not change puts handover.json back to committed; any doubt keeps
// it at cancelling, for the next try.
func (f *Fleet) cancelHandover(h handoverOut) error {
	f.relayMu.Lock()
	unlocked := false
	defer func() {
		if !unlocked {
			f.relayMu.Unlock()
		}
	}()
	back := func(err error) error {
		h.Step = "committed"
		if serr := f.hsave(f.handoverPath(), h); serr != nil {
			f.Log("fleet: cannot record that the cancel stopped", serr)
		}
		return err
	}
	if err := f.hsave(f.handoverPath(), h); err != nil {
		return err
	}
	if !h.Renewed {
		rs, ok := f.loadRelay()
		if !ok {
			return back(errRelayLost)
		}
		var err error
		if rs.RenewedFor != h.Hid { // else renewed already, by a run a stop cut before it said so here
			err = f.renewSecret(rs, h.Hid)
		}
		switch {
		case err == nil:
		case errors.Is(err, ErrRelayNoRotation) && h.NoRenewal && rs.NextSecret != "":
			// a secret proposed earlier kept N from being checked: N is checked now, before the cancel ends
			return fmt.Errorf("the cancel goes on once the new master is checked: %w", err)
		case errors.Is(err, ErrRelayNoRotation) && h.NoRenewal:
		case errors.Is(err, ErrRelayNoRotation):
			return back(ErrCancelNoRenewal)
		case errors.Is(err, ErrRelayAuth):
			return back(errSecretDead)
		case errors.Is(err, ErrRelayFleetGone), errors.Is(err, errRotateMalformed):
			return back(fmt.Errorf("nothing was cancelled: %w", err))
		default:
			return fmt.Errorf("the relay did not answer for sure: the cancel goes on and is tried again: %w", err)
		}
		h.Renewed, h.Rotation = true, renewState(err)
		if err := f.hsave(f.handoverPath(), h); err != nil {
			return err
		}
	}
	f.mu.Lock()
	st, on := f.master()
	if on {
		st.Gen, st.SecretRotation = max(st.Gen, h.Gen), h.Rotation
		if err := f.hsave(f.masterPath(), st); err != nil {
			f.mu.Unlock()
			return err
		}
	}
	f.mu.Unlock()
	if !on {
		return ErrMasterOff
	}
	rmErr := f.hremove(f.handoverPath())
	if !gone(rmErr) {
		return rmErr
	}
	f.relayMu.Unlock()
	unlocked = true
	f.ho.mu.Lock()
	f.ho.err, f.ho.ended = fmt.Sprintf("the change of master to %s was cancelled: this box stays the master", h.ToName), "cancelled"
	f.ho.mu.Unlock()
	f.control(h.To, "abort", ctlAbort{Hid: h.Hid}) //nolint:errcheck // gone, most likely
	f.clearNexts(h.To, h.Gen)
	return rmErr
}

// finishHandover waits for N to have the role, then steps down: forward only.
func (f *Fleet) finishHandover(ctx context.Context, h handoverOut) {
	for {
		if h.Step == "committed" {
			switch err := f.probeNext(ctx, h); {
			case ctx.Err() != nil:
				return // stopped: a cancel takes over
			case err == nil:
				h.Step = "down"
				if serr := f.hsave(f.handoverPath(), h); serr != nil {
					f.handoverFailed(serr)
					h.Step = "committed" // N has the role: the next round finds it so again
				}
			case errors.Is(err, errNotYet):
				f.handoverFailed(fmt.Errorf("%s has not confirmed yet: this box stays the master and tries again", h.ToName))
				var refused *ctlRefused
				if cerr := f.sendCommit(h); errors.As(cerr, &refused) && refused.Status == http.StatusGone {
					f.giveUpCommitted(h)
					return
				}
			default:
				f.handoverFailed(fmt.Errorf("%s has not confirmed yet: this box stays the master and tries again: %w", h.ToName, err))
			}
		}
		if h.Step == "down" {
			if err := f.stepDown(h); err != nil {
				f.handoverFailed(err)
			} else {
				f.ho.mu.Lock()
				f.ho.err = ""
				f.ho.mu.Unlock()
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(handoverRetry):
		}
	}
}

// probeNext dials N as this box's own entry: a tunnel means N is the master and
// took the list; 401 means it is not yet.
func (f *Fleet) probeNext(ctx context.Context, h handoverOut) error {
	conn, resp, err := f.dial(ctx, MemberState{MasterURL: h.URL, BoxID: h.SelfID, Key: h.SelfKey, MasterCertSHA256: h.CertSHA256})
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusUnauthorized {
			return errNotYet
		}
		return err
	}
	conn.Close()
	return nil
}

// stepDown makes O a member of N; each write is idempotent, so a crash in the
// middle is finished at the next start.
func (f *Fleet) stepDown(h handoverOut) error {
	f.relayMu.Lock()
	defer f.relayMu.Unlock()
	now, ok := f.loadOut()
	if !ok && absent(f.handoverPath()) {
		// removed by an earlier try whose folder sync failed: synced now, the step-down is over
		return f.syncOf(filepath.Dir(f.handoverPath()))
	}
	if !ok || now.Hid != h.Hid || now.Step != "down" {
		return errNothingToCancel // cancelled, or never written as down: nothing to step down from
	}
	f.mu.Lock()
	cur, stillMaster := f.loadMaster()
	f.mu.Unlock()
	if !stillMaster && !absent(f.masterPath()) {
		return errors.New("cannot read master.json: the step-down is tried again") // not known to be gone
	}
	if !stillMaster || cur.Gen > h.Gen {
		// the role went already (a try of the clean-up alone), or came back since: only this change's record goes
		return f.hremove(f.handoverPath())
	}
	// a post of this change is kept as written (a step-down started again); one of an earlier change is replaced
	if p, ok := f.loadPost(); (!ok || p.Gen != h.Gen) && stillMaster && len(h.Keys) > 0 {
		p := post{NextMaster: NextMaster{URL: h.URL, CertSHA256: h.CertSHA256, Gen: h.Gen, Name: h.ToName, Until: f.Now().Add(postKeep)}, Keys: h.Keys, Total: len(h.Keys)}
		if err := f.hsave(f.postPath(), p); err != nil {
			return err
		}
	}
	// the secret first: relay.json alone would read as remote access of a box alone
	if err := f.cutHere("rm relay.json"); err != nil {
		return err
	}
	if err := f.clearRelay(); err != nil {
		return err
	}
	f.mu.Lock()
	m, _ := f.loadMember()
	f.mu.Unlock()
	movedAt := f.Now()
	if m.MasterURL == h.URL && !m.MovedAt.IsZero() {
		movedAt = m.MovedAt
	}
	if err := f.hsave(f.memberPath(), MemberState{MasterURL: h.URL, BoxID: h.SelfID, Key: h.SelfKey, MasterCertSHA256: h.CertSHA256, Relay: h.Relay, FleetID: h.FleetID, Gen: h.Gen, MasterName: h.ToName, MovedAt: movedAt}); err != nil {
		return err
	}
	// the role goes here, once: a later try finds no master.json and only removes handover.json
	tunnels, rmErr := f.leaveRole(func() error { return f.hremove(f.masterPath()) })
	if !gone(rmErr) {
		return rmErr // still the master: its boxes keep their tunnels until the next try
	}
	for _, t := range tunnels {
		t.close()
	}
	for _, b := range cur.Boxes {
		f.forgetBackups(b.ID)
	}
	f.purgeQueue("")
	// a box of N from here: its member loop goes there, whatever the clean-up below
	f.m.drop()
	f.pokeMember()
	if rmErr != nil {
		return rmErr // gone, its folder not synced: the next try syncs it with handover.json's removal
	}
	return f.hremove(f.handoverPath())
}

// leaveRole runs rm, the removal of master.json, between two tenures: no backup
// alert of the master role goes out once it ran. When the file is gone, the
// tunnels are taken from the map for the caller to close. tenureMu is taken
// before f.mu, as alertBackups takes f.mu under it.
func (f *Fleet) leaveRole(rm func() error) (map[string]*tunnel, error) {
	f.tenureMu.Lock()
	defer f.tenureMu.Unlock()
	f.mu.Lock()
	err := rm()
	var tunnels map[string]*tunnel
	if gone(err) {
		tunnels, f.tunnels, f.offline = f.tunnels, map[string]*tunnel{}, map[string]bool{}
	}
	f.mu.Unlock()
	if gone(err) {
		f.backupMu.Lock()
		f.backupTenure++
		f.backupMu.Unlock()
	}
	return tunnels, err
}

// ---------------------------------------------------------------- the master's side of ctl frames

// control sends one ctl frame down box id's tunnel and waits for its answer: the
// body of a 200, else an error with what the box said.
func (f *Fleet) control(boxID, op string, body any) ([]byte, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	t := f.tunnels[boxID]
	f.mu.Unlock()
	if t == nil {
		return nil, ErrOffline
	}
	id, ch, err := t.register()
	if err != nil {
		return nil, err
	}
	defer t.unregister(id)
	if err := t.write(frame{T: "ctl", ID: id, Op: op, Body: data}); err != nil {
		t.close()
		return nil, ErrOffline
	}
	select {
	case res := <-ch:
		if res.Status != http.StatusOK {
			var msg struct {
				Message string `json:"message"`
			}
			json.Unmarshal(res.Body, &msg) //nolint:errcheck // an empty message says the status alone
			return nil, &ctlRefused{Status: res.Status, Message: cut(msg.Message)}
		}
		return res.Body, nil
	case <-t.done:
		return nil, ErrOffline
	case <-time.After(ctlWait):
		return nil, ErrTimeout
	}
}

// movedFor is the post's answer to a tunnel dial the master role no longer
// serves: the header value when the dial carries the key of a box that has not
// followed yet; "" otherwise, and the dial gets the 401 any unknown key gets.
func (f *Fleet) movedFor(header string) string {
	rest, ok := strings.CutPrefix(header, "Fleet ")
	if !ok {
		return ""
	}
	id, key, ok := strings.Cut(rest, ":")
	if !ok || id == "" || key == "" {
		return ""
	}
	p, ok := f.loadPost()
	if !ok {
		return ""
	}
	want, ok := p.Keys[id]
	if !ok || subtle.ConstantTimeCompare([]byte(KeyHash(key)), []byte(want)) != 1 {
		return ""
	}
	next := p.NextMaster
	next.Until = time.Time{}
	data, _ := json.Marshal(next)
	return base64.RawURLEncoding.EncodeToString(data)
}

// followed runs on N when a box attaches: a box seen since the handover leaves
// the pending list, and O is told who it still has to send on. The caller
// holds f.mu and saves st after.
func (f *Fleet) followed(st *MasterState, boxID string) (unpost bool) {
	if st.PostTo == "" {
		return false
	}
	if i := slices.Index(st.Pending, boxID); i >= 0 {
		st.Pending = slices.Delete(st.Pending, i, i+1)
		return true
	}
	return boxID == st.PostTo
}

// sendUnpost tells O which boxes its post still waits for; an empty list ends
// it, and N then stops telling.
func (f *Fleet) sendUnpost() {
	f.mu.Lock()
	st, on := f.master()
	f.mu.Unlock()
	if !on || st.PostTo == "" {
		return
	}
	keep := []string{}
	for _, id := range st.Pending {
		if id != st.PostTo && indexOf(st.Boxes, id) >= 0 {
			keep = append(keep, id)
		}
	}
	if _, err := f.control(st.PostTo, "unpost", ctlUnpost{Keep: keep}); err != nil || len(keep) > 0 {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stopping() { // the service stops: the next attach tells the post again
		return
	}
	if st, on := f.master(); on {
		st.PostTo = ""
		if err := f.saveMaster(st); err != nil {
			f.Log("fleet: cannot record that the post ended", err)
		}
	}
}

// lockRelaySoon takes relayMu if it frees within a few seconds (a minute's tick
// holds it a moment), false when something long holds it (a Join, a Leave): an
// order is then refused rather than left waiting past its master's patience.
func (f *Fleet) lockRelaySoon() bool {
	for deadline := time.Now().Add(ctlWait / 3); ; time.Sleep(20 * time.Millisecond) {
		if f.relayMu.TryLock() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
	}
}

// ctlRefused is a box's refusal of a ctl frame.
type ctlRefused struct {
	Status  int
	Message string
}

func (e *ctlRefused) Error() string { return fmt.Sprintf("refused (%d): %s", e.Status, e.Message) }

// ---------------------------------------------------------------- a box's side of ctl frames

// obey runs one ctl frame of the master this box dialed (st): the answer, and
// what to do once it is sent. Only over a relay, never on a master's own
// self-enrolled tunnel.
func (f *Fleet) obey(st MemberState, req frame) (frame, func()) {
	refuse := func(status int, msg string) (frame, func()) { return problem(status, msg), nil }
	if strings.HasPrefix(req.Op, "swarm_") { // the cluster's orders: a fleet set up by address too (obeySwarm refuses the master's own tunnel)
		return f.obeySwarm(st, req), nil
	}
	if st.Relay == "" || f.namesSelf(st) {
		return refuse(http.StatusForbidden, "this box follows no master over a relay")
	}
	okBody := func(v any) (frame, func()) {
		data, _ := json.Marshal(v)
		return frame{Status: http.StatusOK, Headers: map[string]string{"Content-Type": "application/json"}, Body: data}, nil
	}
	switch req.Op {
	case "prepare":
		var c ctlPrepare
		if json.Unmarshal(req.Body, &c) != nil {
			return refuse(http.StatusBadRequest, "malformed")
		}
		ready, err := f.takePrepare(st, c)
		if errors.Is(err, errHandoverBusy) {
			return refuse(http.StatusServiceUnavailable, err.Error())
		}
		if err != nil {
			return refuse(http.StatusConflict, err.Error())
		}
		return okBody(ready)
	case "next":
		var n NextMaster
		if json.Unmarshal(req.Body, &n) != nil {
			return refuse(http.StatusBadRequest, "malformed")
		}
		if err := f.takeNext(st, n); err != nil {
			return refuse(http.StatusConflict, err.Error())
		}
		return okBody(struct{}{})
	case "commit":
		var c ctlCommit
		if json.Unmarshal(req.Body, &c) != nil {
			return refuse(http.StatusBadRequest, "malformed")
		}
		in, err := f.takeCommit(st, c)
		switch {
		case errors.Is(err, errNothingPrepared):
			return refuse(http.StatusGone, err.Error())
		case errors.Is(err, errHandoverBusy):
			return refuse(http.StatusServiceUnavailable, err.Error())
		case err != nil:
			return refuse(http.StatusConflict, err.Error())
		}
		res, _ := okBody(struct{}{})
		return res, func() {
			if err := f.finishCommit(in); err != nil {
				f.Log("fleet: taking the master role stopped; it goes on at the next start", err)
			}
		}
	case "abort":
		var c ctlAbort
		if json.Unmarshal(req.Body, &c) != nil {
			return refuse(http.StatusBadRequest, "malformed")
		}
		f.takeAbort(st, c)
		return okBody(struct{}{})
	case "unpost":
		var c ctlUnpost
		if json.Unmarshal(req.Body, &c) != nil || len(c.Keep) > maxHandBoxes {
			return refuse(http.StatusBadRequest, "malformed")
		}
		if err := f.takeUnpost(st, c); err != nil {
			f.Log("fleet: cannot update the post", err)
			return refuse(http.StatusInternalServerError, "this box could not update its post: it is told again")
		}
		return okBody(struct{}{})
	}
	return refuse(http.StatusBadRequest, "unknown order")
}

// takePrepare checks a prepare and keeps it in handover-in.json: this box stays
// a member. It answers where the boxes will find it, as a code would.
func (f *Fleet) takePrepare(st MemberState, c ctlPrepare) (ctlPrepared, error) {
	// not while a Join or a Leave changes this box's fleet, and not waiting on one
	if !f.lockRelaySoon() {
		return ctlPrepared{}, errHandoverBusy
	}
	defer f.relayMu.Unlock()
	if st.FleetID == "" { // its code carried no fleet id: it cannot tell this fleet's orders from another's
		return ctlPrepared{}, errNoFleetID
	}
	if c.Hid == "" || len(c.Hid) > 64 || c.Gen <= st.Gen || c.Gen > maxGen || !sameURL(c.Relay, st.Relay) || c.FleetID != st.FleetID {
		return ctlPrepared{}, errors.New("this order is not for the fleet this box is in")
	}
	if err := validHandBoxes(c.Boxes, st); err != nil {
		return ctlPrepared{}, err
	}
	if !validBoxID(c.From) || indexOf(c.Boxes, c.From) < 0 {
		return ctlPrepared{}, errors.New("the master is not in its own list")
	}
	f.mu.Lock()
	_, on := f.master()
	in, pending := f.loadIn()
	cur, member := f.loadMember()
	f.mu.Unlock()
	if on {
		return ctlPrepared{}, errIsMaster
	}
	if !member || !cur.sameMaster(st) {
		return ctlPrepared{}, errors.New("this box follows another master now")
	}
	if pending && in.Step == "committing" {
		return ctlPrepared{}, ErrHandoverPending
	}
	n, err := f.PrivateNet()
	if err != nil {
		return ctlPrepared{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), relayTimeout)
	ns, err := n.State(ctx)
	cancel()
	if err != nil || !ns.Connected || ns.Addr == "" || !sameURL(ns.LoginServer, st.Relay) {
		return ctlPrepared{}, errors.New("this box is not on the relay's private network now")
	}
	info, err := f.Gateway()
	if err != nil {
		return ctlPrepared{}, err
	}
	port, err := httpsPort(info)
	if err != nil {
		return ctlPrepared{}, err
	}
	fp, err := CertFingerprint(info.CertFile)
	if err != nil || fp == "" {
		return ctlPrepared{}, errors.New("this box's gateway has no certificate the boxes could pin")
	}
	ready := ctlPrepared{URL: relayAddress(ns.Addr, port), CertSHA256: fp}
	from := c.Boxes[indexOf(c.Boxes, c.From)]
	in = handoverIn{Hid: c.Hid, Gen: c.Gen, From: c.From, FromName: cut(from.Name), Boxes: c.Boxes, Relay: st.Relay, FleetID: st.FleetID, SelfKey: st.Key,
		URL: ready.URL, CertSHA256: ready.CertSHA256, NetAddr: ns.Addr, Step: "prepared", At: f.Now(), Prev: &cur}
	if err := f.hsave(f.handoverInPath(), in); err != nil {
		return ctlPrepared{}, err
	}
	return ready, nil
}

// validHandBoxes checks the list a prepare carries: well formed, and naming this
// box, with its own key, as the one that takes the role.
func validHandBoxes(boxes []Box, st MemberState) error {
	if len(boxes) == 0 || len(boxes) > maxHandBoxes {
		return errors.New("the list of boxes is empty or too long")
	}
	seen := map[string]bool{}
	selves := 0
	for i := range boxes {
		b := &boxes[i]
		if !validBoxID(b.ID) || seen[b.ID] || !isHex(b.KeyHash, 32) || validLink(b.URL) != nil ||
			(b.NodeName != "" && netHostname(b.NodeName) != b.NodeName) {
			return errors.New("the list of boxes is malformed")
		}
		seen[b.ID] = true
		b.Name, b.Hostname, b.Version = cut(b.Name), cut(b.Hostname), cut(b.Version)
		b.WebScheme, b.WebPort = validWeb(b.WebScheme, b.WebPort)
		b.Caps = knownCaps(b.Caps)
		if b.Self {
			selves++
			if b.ID != st.BoxID || subtle.ConstantTimeCompare([]byte(b.KeyHash), []byte(KeyHash(st.Key))) != 1 {
				return errors.New("the list does not name this box as the new master")
			}
		}
	}
	if selves != 1 {
		return errors.New("the list does not name one new master")
	}
	return nil
}

// takeNext keeps the master this box will follow once it took its key. Not a
// restart of the tunnel: only Next changes.
func (f *Fleet) takeNext(st MemberState, n NextMaster) error {
	if n.Gen <= st.Gen || n.Gen > maxGen || !followable(n.URL, n.CertSHA256) {
		return errors.New("this is not a master this box could follow")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	cur, ok := f.loadMember()
	if !ok || !cur.sameMaster(st) {
		return errors.New("this box follows another master now")
	}
	n.Name, n.Until = cut(n.Name), f.Now().Add(nextKeep)
	cur.Next = &n
	return f.hsave(f.memberPath(), cur)
}

// takeCommit checks a commit against the prepare kept, and records the secret
// before anything else: from here on, the switch only goes forward.
func (f *Fleet) takeCommit(st MemberState, c ctlCommit) (handoverIn, error) {
	if !f.lockRelaySoon() {
		return handoverIn{}, errHandoverBusy
	}
	defer f.relayMu.Unlock()
	f.mu.Lock()
	ms, on := f.master()
	in, pending := f.loadIn()
	f.mu.Unlock()
	if on && !pending && ms.Gen >= c.Gen {
		return handoverIn{}, nil // done already: the commit came again
	}
	if !pending || in.Hid != c.Hid || in.Gen != c.Gen || in.Relay != st.Relay {
		return handoverIn{}, errNothingPrepared
	}
	if !validSecret(c.Secret) {
		return handoverIn{}, errors.New("the fleet's secret is malformed")
	}
	if in.Step != "committing" {
		in.Step, in.Secret = "committing", c.Secret
		if err := f.hsave(f.handoverInPath(), in); err != nil {
			return handoverIn{}, err
		}
	}
	return in, nil
}

// validSecret: a secret as the relay makes it, bounded, printable.
func validSecret(s string) bool {
	return len(s) >= 16 && len(s) <= 512 && strings.IndexFunc(s, func(r rune) bool { return r <= ' ' || r > '~' || unicode.IsControl(r) }) < 0
}

// finishCommit makes this box the master, from handover-in.json: relay.json,
// master.json, then its own member.json; each idempotent, so a crash is finished
// at the next start. An empty in (the commit came again) does nothing.
func (f *Fleet) finishCommit(in handoverIn) error {
	if in.Hid == "" {
		return nil
	}
	f.relayMu.Lock()
	defer f.relayMu.Unlock()
	// read again under the lock: another caller may have finished it, and the
	// secret renewed since must not be put back
	f.mu.Lock()
	now, ok := f.loadIn()
	f.mu.Unlock()
	if !ok || now.Hid != in.Hid || now.Step != "committing" {
		return nil
	}
	in = now
	if err := f.hsave(f.relayPath(), RelayState{Relay: in.Relay, FleetID: in.FleetID, Secret: in.Secret}); err != nil {
		return err
	}
	i := slices.IndexFunc(in.Boxes, func(b Box) bool { return b.Self })
	if i < 0 { // not a file this box wrote: dropped, so that it is not read at every start
		f.Log("fleet: handover-in.json names no new master; it is dropped", f.hremove(f.handoverInPath()))
		return errors.New("handover-in.json names no new master")
	}
	self := in.Boxes[i]
	pending := []string{}
	for _, b := range in.Boxes {
		if !b.Self {
			pending = append(pending, b.ID)
		}
	}
	st := MasterState{Enabled: true, Address: in.URL, Boxes: in.Boxes, Relay: in.Relay, FleetID: in.FleetID, NetAddr: in.NetAddr, Gen: in.Gen,
		Received: &Received{From: in.FromName, At: in.At}, Pending: pending, PostTo: in.From, SecretRotation: "pending"} // renewed once handover-in.json is gone
	// read and written under f.mu: a box attaching meanwhile records its hello in the same file
	f.mu.Lock()
	if cur, on := f.master(); on && cur.Gen == in.Gen {
		st = cur // written already, before a stop: what changed since stays, not written again
	} else if err := f.hsave(f.masterPath(), st); err != nil {
		f.mu.Unlock()
		return err
	}
	f.mu.Unlock()
	code, err := f.code(st, self, in.SelfKey, "")
	if err != nil {
		return err
	}
	if err := f.hsave(f.memberPath(), MemberState{MasterURL: code.MasterURL, BoxID: self.ID, Key: in.SelfKey, MasterCertSHA256: code.CertSHA256, Gen: in.Gen}); err != nil {
		return err
	}
	// the role is taken once handover-in.json is gone, even when its folder could
	// not be synced after: what follows runs then, nothing would run it again
	rmErr := f.hremove(f.handoverInPath())
	if !gone(rmErr) {
		return rmErr
	}
	f.mu.Lock()
	f.started, f.offline = time.Time{}, map[string]bool{} // the boxes come over: the offline alert's grace starts again
	f.mu.Unlock()
	f.backupMu.Lock()
	f.backupGone = nil // a box this one left as master earlier is a box of its again
	f.backupMu.Unlock()
	f.newTenure() // a poll of that earlier time says nothing now
	f.note(JournalEntry{Kind: KindHandoverIn, Name: in.FromName})
	f.m.drop()
	f.pokeMember()
	go f.rotateSecret()
	return rmErr
}

// resumeCommit finishes a commit kept by this box, at a start or a minute after a
// failed step, once the relay says the secret it carried still opens the fleet:
// a sure no means the old master went on without this box (it cancelled the
// change), and the commit is dropped; a doubt waits for the next try.
func (f *Fleet) resumeCommit(in handoverIn) error {
	ctx, cancel := context.WithTimeout(context.Background(), relayTimeout)
	_, err := f.RelayAPI.FleetNodes(ctx, in.Relay, in.FleetID, in.Secret)
	cancel()
	switch {
	case err == nil:
		return f.finishCommit(in)
	case errors.Is(err, ErrRelayAuth), errors.Is(err, ErrRelayFleetGone):
		f.relayMu.Lock()
		defer f.relayMu.Unlock()
		if now, ok := f.loadIn(); ok && now.Hid == in.Hid && now.Step == "committing" {
			return f.dropCommit(now, err)
		}
		return nil
	}
	return fmt.Errorf("the relay did not say whether the commit still holds: %w", err)
}

// dropCommit undoes what finishCommit wrote of a commit the old master
// cancelled: master.json and relay.json of this change go, member.json names the
// old master again, the commit record last. Each step idempotent. The caller
// holds relayMu.
func (f *Fleet) dropCommit(in handoverIn, cause error) error {
	f.Log("fleet: the old master cancelled this change of master; this box stays where it was", cause)
	if in.Prev == nil {
		return errors.New("handover-in.json keeps no master to go back to")
	}
	f.mu.Lock()
	st, on := f.master()
	f.mu.Unlock()
	var errs []error
	if on && st.Gen == in.Gen && st.PostTo == in.From {
		tunnels, err := f.leaveRole(func() error {
			if cur, on := f.master(); !on || cur.Gen != in.Gen || cur.PostTo != in.From {
				return nil // changed meanwhile: not this commit's master.json
			}
			return f.hremove(f.masterPath())
		})
		if !gone(err) {
			return err
		}
		errs = append(errs, err)
		for _, t := range tunnels {
			t.close()
		}
	}
	if rs, ok := f.loadRelay(); ok && rs.Secret == in.Secret {
		err := f.hremove(f.relayPath())
		if !gone(err) {
			return err
		}
		errs = append(errs, err)
	}
	f.mu.Lock()
	m, ok := f.loadMember()
	f.mu.Unlock()
	if !ok || m.MasterURL != in.Prev.MasterURL {
		if err := f.hsave(f.memberPath(), *in.Prev); err != nil {
			return err
		}
	}
	rmErr := f.hremove(f.handoverInPath())
	if !gone(rmErr) {
		return rmErr
	}
	f.m.drop() // gone, even if its folder could not be synced: nothing would wake the member loop again
	f.pokeMember()
	return errors.Join(append(errs, rmErr)...)
}

// takeAbort drops a prepared change of master; with no hid, it only forgets the
// next master this box was told of (a master clearing a pointer gone stale).
func (f *Fleet) takeAbort(st MemberState, c ctlAbort) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if in, ok := f.loadIn(); ok && c.Hid != "" && in.Hid == c.Hid && in.Step == "prepared" {
		if err := f.hremove(f.handoverInPath()); err != nil {
			f.Log("fleet: cannot remove handover-in.json", err)
		}
	}
	cur, ok := f.loadMember()
	if !ok || !cur.sameMaster(st) {
		return
	}
	stale := cur.Next != nil && cur.Next.Gen <= c.Upto
	raise := c.Hid == "" && c.Gen > cur.Gen && c.Gen <= maxGen
	if !stale && !raise {
		return
	}
	if stale {
		cur.Next = nil
	}
	if raise { // the master's gen: a change of master it cancelled is never followed
		cur.Gen = c.Gen
	}
	if err := f.hsave(f.memberPath(), cur); err != nil {
		f.Log("fleet: cannot forget the next master", err)
	}
}

// takeUnpost keeps on the post only the boxes the new master (the one this box
// follows) still waits for; none left, the post goes.
func (f *Fleet) takeUnpost(st MemberState, c ctlUnpost) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	// one read decides: a post that cannot be read is not known, so the new master tells it again
	data, err := os.ReadFile(f.postPath())
	if errors.Is(err, fs.ErrNotExist) {
		return f.syncOf(filepath.Dir(f.postPath())) // gone already: its removal lasts before it is acknowledged
	} else if err != nil {
		return fmt.Errorf("cannot read the post: %w", err)
	}
	var p post
	if json.Unmarshal(data, &p) != nil || ValidMasterURL(p.URL) != nil {
		return nil // not a post a master could have given
	}
	if !p.Until.IsZero() && !f.Now().Before(p.Until) {
		return f.hremove(f.postPath()) // expired: it goes, and the ack waits for that
	}
	if p.URL != st.MasterURL || p.Gen != st.Gen {
		return nil // not this master's: nothing to do
	}
	kept := map[string]string{}
	for _, id := range c.Keep {
		if h, ok := p.Keys[id]; ok {
			kept[id] = h
		}
	}
	if len(kept) == 0 {
		return f.hremove(f.postPath())
	}
	p.Keys = kept
	return f.hsave(f.postPath(), p)
}

// ---------------------------------------------------------------- a box moving to the next master

// nextOf is the next master of st, when it is one to follow: of a higher gen, not expired.
func (f *Fleet) nextOf(st MemberState) *NextMaster {
	if st.Next == nil || st.Next.Gen <= st.Gen || (!st.Next.Until.IsZero() && !f.Now().Before(st.Next.Until)) {
		return nil
	}
	return st.Next
}

// movedTo reads a post's answer: a master to follow, of a higher gen than st's.
func movedTo(st MemberState, resp *http.Response) *NextMaster {
	if resp == nil || resp.StatusCode != http.StatusConflict {
		return nil
	}
	data, err := base64.RawURLEncoding.Strict().DecodeString(resp.Header.Get(movedHeader))
	if err != nil || len(data) > 4096 {
		return nil
	}
	var n NextMaster
	if json.Unmarshal(data, &n) != nil || n.Gen <= st.Gen || n.Gen > maxGen || !followable(n.URL, n.CertSHA256) {
		return nil
	}
	n.Name = cut(n.Name)
	return &n
}

// follow moves this box to next once next took its key: a probe hello there,
// answered once next checked the key, then member.json names next. Anything else leaves the box on
// its master. It says whether member.json changed.
func (f *Fleet) follow(ctx context.Context, st MemberState, next NextMaster) bool {
	probe := st
	probe.MasterURL, probe.MasterCertSHA256 = next.URL, next.CertSHA256
	conn, _, err := f.dial(ctx, probe)
	if err != nil {
		f.Log("fleet: the next master did not take this box's key; it stays where it is", err)
		return false
	}
	hostname, _ := f.Hostname()
	conn.SetWriteDeadline(time.Now().Add(writeWait))
	err = conn.WriteJSON(frame{T: "hello", Hostname: cut(hostname), Version: cut(f.Version()), Caps: []string{CapHandover, CapSwarm}, Probe: true})
	if err == nil { // the move is saved only once next checked the key again and said so
		conn.SetReadDeadline(time.Now().Add(helloWait))
		var ack frame
		if err = conn.ReadJSON(&ack); err == nil && ack.T != "probe" {
			err = errors.New("no confirmation of this box's key")
		}
	}
	conn.Close()
	if err != nil {
		f.Log("fleet: the next master did not confirm this box's key; it stays where it is", err)
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	cur, ok := f.loadMember()
	if !ok || !cur.sameMaster(st) {
		return false
	}
	cur.MasterURL, cur.MasterCertSHA256, cur.Gen, cur.MasterName, cur.MovedAt, cur.Next = next.URL, next.CertSHA256, next.Gen, next.Name, f.Now(), nil
	if err := f.hsave(f.memberPath(), cur); err != nil {
		f.Log("fleet: cannot record the new master", err)
		return false
	}
	f.note(JournalEntry{Kind: KindHandoverFollowed, Name: next.Name})
	return true
}

// ---------------------------------------------------------------- start-up, expiry, secret

// resumeHandover finishes at start-up what a stop cut: O before commit gives up
// (nothing changed), O after commit goes forward; N finishes a commit; a prepare
// never committed is dropped after inKeep.
func (f *Fleet) resumeHandover(ctx context.Context) {
	f.ho.mu.Lock()
	f.ho.ctx = ctx
	f.ho.mu.Unlock()
	if h, ok := f.loadOut(); ok {
		if h.Step == "preparing" || h.Step == "prepared" {
			f.handoverFailed(errors.New("nothing changed: this box restarted before the switch; try again"))
			f.dropStaleOut()
		} else if f.claimHandover() {
			f.goRun(h)
		}
	}
	if in, ok := f.loadIn(); ok && in.Step == "committing" {
		if err := f.resumeCommit(in); err != nil {
			f.Log("fleet: taking the master role stopped; it goes on at the next start", err)
		}
	}
	f.expireIn()
	f.mu.Lock()
	st, on := f.master()
	f.mu.Unlock()
	if on && (st.SecretRotation == "failed" || st.SecretRotation == "pending") {
		go f.rotateSecret()
	}
}

// dropStaleOut removes the handover.json of a change of master that stopped
// before commit and that no run drives: nothing changed, and its file must not
// keep the guards on. Asked at start-up and every minute.
func (f *Fleet) dropStaleOut() {
	if !f.claimHandover() {
		return
	}
	defer f.releaseHandover()
	if h, ok := f.loadOut(); ok && (h.Step == "preparing" || h.Step == "prepared") {
		if err := f.hremove(f.handoverPath()); err != nil {
			f.Log("fleet: cannot remove handover.json", err)
		}
	}
}

// resumeIn finishes a commit a failed step left half done, and asks the relay
// again for a secret it failed to renew: every minute, from the watch.
func (f *Fleet) resumeIn() {
	f.mu.Lock()
	in, ok := f.loadIn()
	st, on := f.master()
	f.mu.Unlock()
	if ok && in.Step == "committing" {
		if err := f.resumeCommit(in); err != nil {
			f.Log("fleet: taking the master role stopped; it goes on in a minute", err)
		}
	}
	if on && st.PostTo != "" && !slices.ContainsFunc(st.Pending, func(id string) bool { return id != st.PostTo && indexOf(st.Boxes, id) >= 0 }) {
		go f.sendUnpost() // every box followed, the post's end not taken yet: told again
	}
	if on && st.SecretRotation == "pending" { // asked, never answered: a stop came first
		go f.rotateSecret()
	} else if on && st.SecretRotation == "failed" {
		f.ho.mu.Lock()
		due := f.Now().Sub(f.ho.rotAt) >= rotateRetry
		if due {
			f.ho.rotAt = f.Now()
		}
		f.ho.mu.Unlock()
		if due {
			go f.rotateSecret()
		}
	}
}

// expireIn drops a prepare never committed, after inKeep.
func (f *Fleet) expireIn() {
	// a commit (under relayMu too) never loses its file to the expiry; a Join that
	// holds the lock is not waited for: the next minute tries again
	if !f.relayMu.TryLock() {
		return
	}
	defer f.relayMu.Unlock()
	f.mu.Lock()
	in, ok := f.loadIn()
	f.mu.Unlock()
	if ok && in.Step == "prepared" && f.Now().Sub(in.At) >= inKeep {
		if err := f.hremove(f.handoverInPath()); err != nil {
			f.Log("fleet: cannot remove handover-in.json", err)
		}
	}
}

// renewSecret has the relay switch the fleet's secret to one this box made and
// wrote in relay.json first (next_secret), so that an answer lost after the relay
// switched is finished by asking again. The caller holds relayMu.
func (f *Fleet) renewSecret(rs RelayState, forHid string) error {
	if rs.NextSecret == "" {
		next, _, err := NewKey()
		if err != nil {
			return err
		}
		rs.NextSecret = next
		if err := f.hsave(f.relayPath(), rs); err != nil {
			return err
		}
	} else if err := f.syncOf(filepath.Dir(f.relayPath())); err != nil {
		return err // a proposal kept from an earlier try, maybe never synced: the relay is asked once it lasts
	}
	ask := func(bearer string) error {
		ctx, cancel := context.WithTimeout(context.Background(), relayTimeout)
		defer cancel()
		return f.RelayAPI.RotateSecret(ctx, rs.Relay, rs.FleetID, bearer, rs.NextSecret)
	}
	err := ask(rs.Secret)
	if errors.Is(err, ErrRelayAuth) {
		// asked before, its answer lost? the new one then opens the fleet already
		switch again := ask(rs.NextSecret); {
		case again == nil:
			err = nil
		case !sureUnchanged(again):
			err = fmt.Errorf("the relay's answer leaves the secret in doubt: %w", again)
		}
	}
	if err != nil {
		if sureUnchanged(err) { // the relay says the secret did not become next: it is not kept
			rs.NextSecret = ""
			if serr := f.hsave(f.relayPath(), rs); serr != nil {
				return fmt.Errorf("%w: %w", errNextSecretKept, serr)
			}
		}
		return err
	}
	rs.Secret, rs.NextSecret, rs.RenewedFor = rs.NextSecret, "", forHid
	return f.hsave(f.relayPath(), rs)
}

// errNextSecretKept: the relay kept the old secret, but this box could not drop
// the one it proposed from relay.json. Not a sure answer: whoever asked tries again.
var errNextSecretKept = errors.New("the relay kept the fleet's secret, but this box could not record it")

// sureUnchanged says the relay's answer is sure the fleet's secret did not become
// the one this box asked for; any other error leaves it in doubt.
func sureUnchanged(err error) bool {
	return errors.Is(err, ErrRelayNoRotation) || errors.Is(err, ErrRelayAuth) || errors.Is(err, ErrRelayFleetGone) || errors.Is(err, errRotateMalformed)
}

// renewState is what a renewal's outcome records in master.json.
func renewState(err error) string {
	switch {
	case err == nil:
		return "done"
	case errors.Is(err, ErrRelayNoRotation):
		return "unsupported"
	}
	return "failed"
}

// rotateSecret asks the relay for a new fleet secret once this box took the
// role: the old master, and its backups, then hold a secret worth nothing.
func (f *Fleet) rotateSecret() {
	f.relayMu.Lock()
	defer f.relayMu.Unlock()
	if f.stopping() { // the service stops: the next start asks again
		return
	}
	// a change of master owns the secret (the one handed over must stay the relay's), and a
	// commit taken but not finished still needs the one it carried: both surely absent, or no renewal
	if !absent(f.handoverPath()) || !absent(f.handoverInPath()) {
		return
	}
	f.mu.Lock()
	st, on := f.master()
	f.mu.Unlock()
	if !on || (st.SecretRotation != "pending" && st.SecretRotation != "failed") {
		return // done already, by another call that held the lock first
	}
	rs, ok := f.loadRelay()
	if !ok {
		return
	}
	err := f.renewSecret(rs, "")
	state := renewState(err)
	if state == "failed" {
		f.Log("fleet: the relay did not give the fleet a new secret; this box tries again", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if st, on := f.master(); on {
		st.SecretRotation = state
		if err := f.saveMaster(st); err != nil {
			f.Log("fleet: cannot record the secret's rotation", err)
		}
	}
}

// stopping says the service is stopping: a background write is left to the next start.
func (f *Fleet) stopping() bool {
	f.ho.mu.Lock()
	defer f.ho.mu.Unlock()
	return f.ho.ctx != nil && f.ho.ctx.Err() != nil
}

// handoverStatus is O's change of master for the status, nil when there is none.
// The caller holds f.mu.
func (f *Fleet) handoverStatus() *HandoverStatus {
	f.ho.mu.Lock()
	msg, ended := f.ho.err, f.ho.ended
	f.ho.mu.Unlock()
	h, ok := f.loadOut()
	if !ok {
		if msg == "" {
			return nil
		}
		return &HandoverStatus{Step: ended, Error: msg}
	}
	return &HandoverStatus{To: h.To, ToName: h.ToName, Step: h.Step, URL: h.URL, Error: msg, Started: h.Started}
}

// movedStatus is O's post, for a member's status.
func (f *Fleet) movedStatus() *MovedStatus {
	p, ok := f.loadPost()
	if !ok {
		return nil
	}
	return &MovedStatus{To: p.Name, URL: p.URL, Waiting: len(p.Keys), Total: p.Total, Until: p.Until}
}

// hostOf is the host of an address, "" when it does not parse.
func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// followable is an address and fingerprint a box may follow: the master's address
// on the relay's private network, an IP, and its certificate's sha256.
func followable(rawURL, fp string) bool {
	if len(rawURL) > 512 || ValidMasterURL(rawURL) != nil || fp != strings.ToLower(fp) || !isHex(fp, 32) {
		return false
	}
	host := hostOf(rawURL)
	return net.ParseIP(host) != nil && !loopbackHost(host)
}
