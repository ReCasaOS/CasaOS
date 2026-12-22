package ipv4conf

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	yaml "go.yaml.in/yaml/v3"
)

// Files of the journal, in Manager.Dir.
const (
	pendingFile   = "pending.json"   // a trial is open
	keptFile      = "kept.json"      // keep won; removed once kept is recorded
	revertingFile = "reverting.json" // a revert won; removed once the old setting is back
	lastFile      = "last.json"      // how the last trial ended
	lockFile      = "lock"
)

// journal is a trial on disk: everything a revert needs, taken before anything is applied.
type journal struct {
	ID        string    `json:"id"`
	Iface     string    `json:"iface"`
	Manager   string    `json:"manager"`
	NetplanID string    `json:"netplan_id,omitempty"`
	NMUUID    string    `json:"nm_uuid,omitempty"`
	NMFile    string    `json:"nm_file,omitempty"`
	NMYAML    string    `json:"nm_yaml,omitempty"`
	Client    string    `json:"client,omitempty"` // ifupdown: the DHCP client it starts
	Copies    []copied  `json:"copies"`
	Created   []string  `json:"created"`
	Listing   []string  `json:"listing,omitempty"`
	Old       Setting   `json:"old"`
	New       Setting   `json:"new"`
	Started   time.Time `json:"started"`
	Deadline  time.Time `json:"deadline"`
	CodeHash  string    `json:"code_hash"`
	// Applied is set once the manager applied the new setting: keep is refused before
	Applied bool `json:"applied,omitempty"`
	// Touched is set just before ifupdown takes the card down: until then there is nothing to put back
	Touched bool `json:"touched,omitempty"`
	// Cause is why the apply failed, for the record: the revert that works may come tries, or a restart, later
	Cause string `json:"cause,omitempty"`
	// Note goes in the record of the trial's end
	Note string `json:"note,omitempty"`
}

// copied is a file the change touches, copied byte for byte before.
type copied struct {
	Path   string      `json:"path"`
	Mode   os.FileMode `json:"mode"`
	Backup string      `json:"backup"`
	New    string      `json:"new,omitempty"` // ifupdown: the new text, put in place once the card is down
}

// Manager runs the trials of the machine. One trial at a time.
type Manager struct {
	Dir string // the journal: /var/lib/casaos/network
	// Self is the program the backup timer starts: "<Self> network revert <id>"
	Self string
	// Busy says whether another job is changing the box (an OS upgrade, a package or Docker update, a module job)
	Busy func() (string, bool)

	sys   *system
	now   func() time.Time
	after func(d time.Duration) <-chan time.Time
	mu    sync.Mutex
	// say tells the person at the shell what a long wait is for; nil when nobody reads it
	say func(string)
}

// Default is the machine's manager.
var Default = &Manager{
	Dir:  "/var/lib/casaos/network",
	Self: "/usr/bin/casaos",
	sys:  &system{run: ExecRunner, addrs: kernelAddrs, probe: arpProbe("")},
}

func (m *Manager) clock() time.Time {
	if m.now != nil {
		return m.now()
	}
	return time.Now()
}

func (m *Manager) wait(d time.Duration) <-chan time.Time {
	if m.after != nil {
		return m.after(d)
	}
	return time.After(d)
}

func (m *Manager) file(name string) string { return filepath.Join(m.Dir, name) }

// Open says whether a trial is open or a revert is not finished: other jobs that change the box wait.
func (m *Manager) Open() bool {
	for _, name := range []string{pendingFile, revertingFile, keptFile} {
		if _, err := os.Stat(m.file(name)); err == nil || !errors.Is(err, os.ErrNotExist) {
			return true
		}
	}
	return false
}

// List is GET /v1/sys/network/ipv4.
func (m *Manager) List(ctx context.Context) ([]Iface, *TrialView) {
	list := m.sys.list(ctx)
	var view *TrialView
	// a trial being kept or going back is still shown, until its setting is in place
	for _, name := range []string{pendingFile, revertingFile, keptFile} {
		if j, err := m.readJournal(name); err == nil {
			view = &TrialView{ID: j.ID, Iface: j.Iface, Deadline: j.Deadline, SecondsLeft: m.secondsLeft(j), Old: j.Old, New: j.New}
			if name != pendingFile {
				view.SecondsLeft = 0
			}
			break
		}
	}
	// the trial shown decides; a journal that cannot be read still keeps the cards from a change
	if view != nil || m.Open() {
		for i := range list {
			if list[i].Editable {
				list[i].Editable, list[i].Reason = false, ReasonTrialOpen
			}
		}
	}
	return list, view
}

func (m *Manager) secondsLeft(j *journal) int {
	left := int(j.Deadline.Sub(m.clock()).Round(time.Second) / time.Second)
	if left < 0 {
		return 0
	}
	return left
}

// LastTrial is GET /v1/sys/network/ipv4/last.
func (m *Manager) LastTrial() *Last {
	var last Last
	b, err := os.ReadFile(m.file(lastFile))
	if err != nil || json.Unmarshal(b, &last) != nil {
		return nil
	}
	return &last
}

// Apply starts a trial on a card. With async (the dashboard's call) it answers once the files are
// written and the journal is on disk, and applies a second later in the background, so that the
// answer reaches the browser before the address changes. Without (the command line), it applies first.
func (m *Manager) Apply(ctx context.Context, iface string, body []byte, async bool) (*Started, error) {
	started, err := m.begin(ctx, iface, body, async)
	if err != nil {
		return nil, err
	}
	if async {
		go func() {
			<-m.wait(time.Second)
			m.applyAndWatch(context.Background(), started.ID)
		}()
		return started, nil
	}
	if err := m.applyNow(ctx, started.ID); err != nil {
		if m.Open() { // the revert failed too
			if m.say != nil {
				m.say("the change failed and the old setting is not back yet: trying again, which can take ten minutes or more. If you stop this command, the backup timer goes on.")
			}
			m.watch(ctx, started.ID, EndApplyFailed)
		}
		r := conflict("apply_failed")
		r.Detail = err.Error()
		return nil, r
	}
	if j, err := m.readJournal(pendingFile); err == nil && j.ID == started.ID {
		started.Deadline = j.Deadline
	}
	return started, nil
}

// begin checks the request, writes the journal and the new files, and starts the backup timer: all
// that comes before the manager applies, under the lock.
func (m *Manager) begin(ctx context.Context, iface string, body []byte, async bool) (*Started, error) {
	setting, st, err := ParseRequest(body)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	unlock, err := m.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	if m.Open() {
		return nil, conflict("trial_open")
	}
	if m.Busy != nil {
		if reason, busy := m.Busy(); busy {
			r := conflict("busy")
			r.Reason = reason
			return nil, r
		}
	}
	var card *Iface
	for _, it := range m.sys.list(ctx) {
		if it.Name == iface {
			it := it
			card = &it
		}
	}
	if card == nil {
		return nil, &Refusal{Status: http.StatusNotFound, Code: "no_such_interface"}
	}
	if !card.Editable {
		r := conflict("not_editable")
		r.Reason = card.Reason
		return nil, r
	}
	if setting.Method == MethodDHCP && !card.CanDHCP {
		return nil, conflict("dhcp_not_possible")
	}
	checked := true
	if st != nil {
		if hit := overlap(st.prefix, m.sys.otherNetworks()); hit != "" {
			r := conflict("overlaps")
			r.Network = hit
			return nil, r
		}
		if st.addr.String() != card.Address && m.sys.probe != nil {
			taken, ok := m.sys.probe(ctx, iface, st.addr)
			if taken {
				return nil, conflict("address_in_use")
			}
			checked = ok
		}
	}

	code, j, err := m.prepare(ctx, card, setting)
	if err != nil {
		return nil, err
	}
	if err := m.write(ctx, card, j, st); err != nil {
		var refusal *Refusal
		if errors.As(err, &refusal) && refusal.Code == "merge_mismatch" {
			if _, rerr := m.restoreFiles(j); rerr != nil {
				// the journal stays: the next start puts the files back
				_ = os.Rename(m.file(pendingFile), m.file(revertingFile))
				r := conflict("apply_failed")
				r.Detail = rerr.Error()
				return nil, r
			}
			m.dropJournal(j, pendingFile)
			return nil, refusal
		}
		m.revertLocked(context.Background(), j, pendingFile, EndApplyFailed, err)
		r := conflict("apply_failed")
		r.Detail = err.Error()
		return nil, r
	}
	if err := m.startTimer(ctx, j, async); err != nil {
		m.revertLocked(context.Background(), j, pendingFile, EndApplyFailed, err)
		r := conflict("apply_failed")
		r.Detail = err.Error()
		return nil, r
	}
	return &Started{ID: j.ID, Code: code, Deadline: j.Deadline, Seconds: TrialSeconds, Iface: iface, Old: j.Old, New: j.New, AddressChecked: checked}, nil
}

// prepare copies what the change touches and writes the journal, synced, before anything changes.
func (m *Manager) prepare(ctx context.Context, card *Iface, setting Setting) (string, *journal, error) {
	idBytes := make([]byte, 6)
	codeBytes := make([]byte, 32)
	if _, err := rand.Read(idBytes); err != nil {
		return "", nil, err
	}
	if _, err := rand.Read(codeBytes); err != nil {
		return "", nil, err
	}
	code := base64.RawURLEncoding.EncodeToString(codeBytes)
	now := m.clock()
	j := &journal{
		ID: "t-" + hex.EncodeToString(idBytes), Iface: card.Name, Manager: card.Manager,
		Old: currentSetting(card), New: setting, Started: now,
		Deadline: now.Add(time.Second + TrialSeconds*time.Second), CodeHash: hashCode(code), Created: []string{},
	}
	var touch []string
	switch card.Manager {
	case ManagerNetplan:
		j.NetplanID = card.netplanID
		ours := ourNetplanFile(card.Name)
		if m.sys.exists(ours) {
			touch = append(touch, ours)
		} else {
			j.Created = append(j.Created, ours)
		}
	case ManagerNetworkManager:
		j.NMUUID, j.NMFile, j.NMYAML = card.nm.UUID, card.nm.File, card.nm.NetplanYAML
		touch = append(touch, card.nm.File)
		if card.nm.NetplanYAML != "" {
			touch = append(touch, card.nm.NetplanYAML)
		}
		j.Listing = m.nmListing()
	case ManagerIfupdown:
		j.Client = card.ifup.client
		touch = append(touch, card.ifup.file)
		if !card.ifup.resolvconf {
			touch = append(touch, resolvConf) // a DHCP client that stops empties it
		}
	default:
		return "", nil, conflict("not_editable")
	}
	dir := m.file(j.ID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", nil, err
	}
	for i, p := range touch {
		b, err := os.ReadFile(m.sys.path(p))
		if err != nil {
			return "", nil, fmt.Errorf("copy %s: %w", p, err)
		}
		info, err := os.Stat(m.sys.path(p))
		if err != nil {
			return "", nil, err
		}
		backup := strconv.Itoa(i) + ".bak"
		if err := writeAtomic(filepath.Join(dir, backup), b, 0o600); err != nil {
			return "", nil, err
		}
		j.Copies = append(j.Copies, copied{Path: p, Mode: info.Mode().Perm(), Backup: backup})
	}
	if err := m.writeJournal(pendingFile, j); err != nil {
		return "", nil, err
	}
	return code, j, nil
}

func currentSetting(card *Iface) Setting {
	s := Setting{Method: card.Method, Address: card.Address, Prefix: card.Prefix, Gateway: card.Gateway, DNS: card.DNS}
	if s.Method == "" {
		s.Method = MethodDHCP
	}
	return s
}

func hashCode(code string) string {
	sum := sha256.Sum256([]byte(code))
	return hex.EncodeToString(sum[:])
}

// nmListing is the files of NetworkManager's and netplan's folders now.
func (m *Manager) nmListing() []string {
	var out []string
	for _, dir := range []string{nmEtcDir, nmRunDir, netplanDir} {
		entries, _ := os.ReadDir(m.sys.path(dir))
		for _, e := range entries {
			if !e.IsDir() {
				out = append(out, dir+"/"+e.Name())
			}
		}
	}
	sort.Strings(out)
	return out
}

// write puts the new setting in the manager's files, without applying it.
func (m *Manager) write(ctx context.Context, card *Iface, j *journal, st *static) error {
	switch j.Manager {
	case ManagerNetplan:
		ours := m.sys.path(ourNetplanFile(card.Name))
		if st == nil {
			if err := os.Remove(ours); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			return nil
		}
		b, err := netplanYAML(card.netplanID, *st)
		if err != nil {
			return err
		}
		if err := writeAtomic(ours, b, 0o600); err != nil {
			return err
		}
		// what netplan makes of our file with the others: exactly our values, or nothing is applied
		got, err := m.sys.netplanGet(ctx, card.netplanID)
		if err != nil {
			return err
		}
		want := st.setting()
		gateway, extra := got.gatewayAndExtra()
		if got.DHCP4 == nil || *got.DHCP4 || extra || gateway != want.Gateway ||
			!equalStrings(got.v4Addresses(), []string{fmt.Sprintf("%s/%d", want.Address, want.Prefix)}) || !equalStrings(got.v4DNS(), want.DNS) {
			return &Refusal{Status: http.StatusConflict, Code: "merge_mismatch"}
		}
		return nil
	case ManagerNetworkManager:
		args := []string{"connection", "modify", j.NMUUID}
		if st == nil {
			args = append(args, "ipv4.method", "auto", "ipv4.addresses", "", "ipv4.gateway", "", "ipv4.dns", "")
		} else {
			s := st.setting()
			args = append(args, "ipv4.method", "manual", "ipv4.addresses", fmt.Sprintf("%s/%d", s.Address, s.Prefix), "ipv4.gateway", s.Gateway, "ipv4.dns", strings.Join(s.DNS, ","))
		}
		_, err := m.sys.run(ctx, "nmcli", args...)
		return err
	case ManagerIfupdown:
		return m.writeIfupdown(ctx, card, j, st)
	}
	return conflict("not_editable")
}

// netplanYAML is our file: the card under the id netplan already gives it.
func netplanYAML(id string, st static) ([]byte, error) {
	s := st.setting()
	dhcp := false
	type route struct {
		To  string `yaml:"to"`
		Via string `yaml:"via"`
	}
	type card struct {
		DHCP4       *bool    `yaml:"dhcp4"`
		Addresses   []string `yaml:"addresses"`
		Routes      []route  `yaml:"routes"`
		Nameservers struct {
			Addresses []string `yaml:"addresses"`
		} `yaml:"nameservers"`
	}
	c := card{DHCP4: &dhcp, Addresses: []string{fmt.Sprintf("%s/%d", s.Address, s.Prefix)}, Routes: []route{{To: "default", Via: s.Gateway}}}
	c.Nameservers.Addresses = s.DNS
	doc := map[string]any{"network": map[string]any{"version": 2, "ethernets": map[string]card{id: c}}}
	b, err := yaml.Marshal(doc)
	if err != nil {
		return nil, err
	}
	return append([]byte("# Written by ReCasaOS (Settings › System › Access › IP address). Delete this file to go back to the setting of the other files.\n"), b...), nil
}

// applyNow has the manager apply the files, then starts the countdown from the end of it.
func (m *Manager) applyNow(ctx context.Context, id string) error {
	m.mu.Lock()
	j, err := m.readJournal(pendingFile)
	m.mu.Unlock()
	if err != nil || j.ID != id {
		return nil // kept or reverted meanwhile
	}
	switch j.Manager {
	case ManagerNetplan:
		if _, err = m.sys.run(ctx, "netplan", "generate"); err == nil {
			_, err = m.sys.run(ctx, "netplan", "apply")
		}
	case ManagerNetworkManager:
		_, err = m.sys.run(ctx, "nmcli", "connection", "up", j.NMUUID)
	case ManagerIfupdown:
		if err = m.applyIfupdown(ctx, id); err == nil {
			return nil
		}
	}
	if err != nil {
		_ = m.Revert(context.Background(), id, EndApplyFailed, err)
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	unlock, err := m.lock()
	if err != nil {
		return err
	}
	defer unlock()
	if j, rerr := m.readJournal(pendingFile); rerr == nil && j.ID == id {
		j.Deadline = m.clock().Add(TrialSeconds * time.Second)
		j.Applied = true
		return m.writeJournal(pendingFile, j)
	}
	return nil
}

// applyAndWatch applies, then reverts at the deadline unless the trial was kept.
func (m *Manager) applyAndWatch(ctx context.Context, id string) {
	reason := EndTimeout
	if err := m.applyNow(ctx, id); err != nil {
		reason = EndApplyFailed // it went back at once; if that failed, again until it does
	}
	m.watch(ctx, id, reason)
}

// watch waits for the deadline of the trial that is open and reverts it; a revert that fails is tried again. After an
// apply that failed (EndApplyFailed) there is no deadline to wait for.
func (m *Manager) watch(ctx context.Context, id, reason string) {
	for attempt := 0; attempt < 30; attempt++ {
		j, err := m.readJournal(pendingFile)
		if err != nil || j.ID != id {
			if _, err := os.Stat(m.file(revertingFile)); err != nil {
				return // kept, or reverted
			}
		} else if left := j.Deadline.Sub(m.clock()); left > 0 && reason == EndTimeout {
			<-m.wait(left)
			continue
		}
		if err := m.Revert(ctx, id, reason, nil); err == nil || errors.Is(err, errNoTrial) {
			return
		}
		<-m.wait(20 * time.Second)
	}
}

// Keep keeps the new setting: the code of the trial is the proof.
func (m *Manager) Keep(ctx context.Context, id, code string) (*Status, error) {
	// a request that names no open trial is answered from the files alone, without the lock
	st, err := m.TrialStatus(id, code)
	if err != nil {
		return nil, err
	}
	if st.State == "reverted" {
		return nil, tooLate(st)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	unlock, err := m.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	j, err := m.readJournal(pendingFile)
	if err != nil || !m.matches(j.ID, j.CodeHash, id, code) {
		st, err := m.TrialStatus(id, code)
		if err != nil {
			return nil, err
		}
		if st.State == "kept" {
			return &Status{State: "kept"}, nil
		}
		return nil, tooLate(st)
	}
	if !j.Applied {
		return nil, conflict("applying")
	}
	if err := os.Rename(m.file(pendingFile), m.file(keptFile)); err != nil {
		return nil, err
	}
	m.stopTimer(ctx, j.ID)
	m.record(j, "kept", EndKept)
	m.dropJournal(j, keptFile)
	return &Status{State: "kept"}, nil
}

// tooLate is the answer to a keep once the trial went back, or is going back.
func tooLate(st *Status) *Refusal {
	r := conflict("reverted")
	r.Reason = st.Reason
	return r
}

// matches compares an id and a code with a trial's, the code in constant time.
func (m *Manager) matches(trialID, trialHash, id, code string) bool {
	hashOK := subtle.ConstantTimeCompare([]byte(trialHash), []byte(hashCode(code))) == 1
	idOK := subtle.ConstantTimeCompare([]byte(trialID), []byte(id)) == 1
	return hashOK && idOK && id != "" && code != ""
}

// TrialStatus is what the confirm page reads. A trial that keep or a revert has claimed is told as ended at once:
// nothing can win it back, and the page may not reach the box once the old setting is in place.
func (m *Manager) TrialStatus(id, code string) (*Status, error) {
	if j, err := m.readJournal(pendingFile); err == nil && m.matches(j.ID, j.CodeHash, id, code) {
		return &Status{State: "open", SecondsLeft: m.secondsLeft(j), Iface: j.Iface, OldAddress: j.Old.Address, NewAddress: j.New.Address}, nil
	}
	if j, err := m.readJournal(revertingFile); err == nil && m.matches(j.ID, j.CodeHash, id, code) {
		return &Status{State: "reverted", Iface: j.Iface}, nil
	}
	if j, err := m.readJournal(keptFile); err == nil && m.matches(j.ID, j.CodeHash, id, code) {
		return &Status{State: "kept", Iface: j.Iface}, nil
	}
	if last := m.LastTrial(); last != nil && m.matches(last.ID, last.CodeHash, id, code) {
		return &Status{State: last.State, Reason: last.Reason, Iface: last.Iface}, nil
	}
	return nil, errNoTrial
}

// Revert goes back to the old setting: id "" is the trial that is open, whatever its id. cause is
// the error that made an apply fail, for the record.
func (m *Manager) Revert(ctx context.Context, id, reason string, cause error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	unlock, err := m.lock()
	if err != nil {
		return err
	}
	defer unlock()
	name := pendingFile
	j, err := m.readJournal(pendingFile)
	if err != nil {
		name = revertingFile
		if j, err = m.readJournal(revertingFile); err != nil {
			return errNoTrial
		}
	}
	if id != "" && j.ID != id {
		return errNoTrial
	}
	if reason == EndTimeout && name == pendingFile && m.clock().Before(j.Deadline) {
		return errNotDue // the apply ended while this waited for the lock
	}
	return m.revertLocked(ctx, j, name, reason, cause)
}

// revertLocked claims the journal (one rename: keep cannot win after it), puts the files back and has
// the manager apply them. The journal stays until the old setting is back: a revert that fails is done
// again by the next try, the backup timer or the next start.
func (m *Manager) revertLocked(ctx context.Context, j *journal, from, reason string, cause error) error {
	if from != revertingFile {
		if err := os.Rename(m.file(from), m.file(revertingFile)); err != nil {
			return err
		}
	}
	if cause != nil && j.Cause == "" {
		j.Cause = cause.Error()
		_ = m.writeJournal(revertingFile, j) // without it only the record is poorer
	}
	if err := m.restore(ctx, j); err != nil {
		return err
	}
	m.stopTimer(ctx, j.ID)
	m.record(j, "reverted", reason)
	m.dropJournal(j, revertingFile)
	return nil
}

// restoreFiles puts the copies back byte for byte and removes what the change made; it goes on past a
// failure and returns them all, so that the journal stays for the next try.
func (m *Manager) restoreFiles(j *journal) ([]string, error) {
	var created []string
	created = append(created, j.Created...)
	if j.Manager == ManagerNetworkManager {
		before := map[string]bool{}
		for _, p := range j.Listing {
			before[p] = true
		}
		for _, p := range m.nmListing() {
			if !before[p] && m.madeForProfile(p, j.NMUUID) {
				created = append(created, p)
			}
		}
	}
	var errs []error
	for _, c := range j.Copies {
		b, err := os.ReadFile(filepath.Join(m.file(j.ID), c.Backup))
		if err == nil {
			err = writeAtomic(m.sys.path(c.Path), b, c.Mode)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("putting back %s: %w", c.Path, err))
		}
	}
	var removed []string
	for _, p := range created {
		if err := os.Remove(m.sys.path(p)); err == nil || errors.Is(err, os.ErrNotExist) {
			removed = append(removed, p)
		} else {
			errs = append(errs, fmt.Errorf("removing %s: %w", p, err))
		}
	}
	return removed, errors.Join(errs...)
}

// madeForProfile says whether a file that appeared during the trial is the profile's: NetworkManager's
// own file of it, or the netplan file NetworkManager writes for it.
// NetworkManager's netplan plugin writes both a 90-NM yaml and, through netplan, a netplan-NM profile in /run.
func (m *Manager) madeForProfile(p, uuid string) bool {
	if p == netplanDir+"/90-NM-"+uuid+".yaml" || p == nmRunDir+"/netplan-NM-"+uuid+".nmconnection" {
		return true
	}
	if strings.HasPrefix(p, nmEtcDir+"/") {
		b, err := os.ReadFile(m.sys.path(p))
		return err == nil && strings.Contains(string(b), "uuid="+uuid)
	}
	return false
}

// restore is the revert proper, by manager.
func (m *Manager) restore(ctx context.Context, j *journal) error {
	if j.Manager == ManagerIfupdown { // the card goes down before its files change
		return m.restoreIfupdown(ctx, j)
	}
	removed, err := m.restoreFiles(j)
	if err != nil {
		return err
	}
	switch j.Manager {
	case ManagerNetplan:
		if _, err := m.sys.run(ctx, "netplan", "generate"); err != nil {
			return err
		}
		_, err := m.sys.run(ctx, "netplan", "apply")
		return err
	case ManagerNetworkManager:
		if err := m.waitNM(ctx); err != nil {
			return err
		}
		// NetworkManager forgets a profile file that is gone only when told of its path
		for _, p := range removed {
			_, _ = m.sys.run(ctx, "nmcli", "connection", "load", p)
		}
		rendered := j.NMYAML != ""
		for _, p := range removed {
			rendered = rendered || strings.HasPrefix(p, netplanDir+"/90-NM-")
		}
		// netplan renders the profile again (or no more), then NetworkManager reads what it rendered
		if rendered {
			if _, err := m.sys.run(ctx, "netplan", "generate"); err != nil {
				return err
			}
			if _, err := m.sys.run(ctx, "nmcli", "connection", "reload"); err != nil {
				return err
			}
		}
		if _, err := m.sys.run(ctx, "nmcli", "connection", "load", j.NMFile); err != nil {
			return err
		}
		_, err := m.sys.run(ctx, "nmcli", "connection", "up", j.NMUUID)
		return err
	}
	return fmt.Errorf("unknown manager %q", j.Manager)
}

// waitNM waits up to 90 seconds for NetworkManager to run (at boot the core may start before it).
func (m *Manager) waitNM(ctx context.Context) error {
	var err error
	for i := 0; i < 30; i++ {
		var out string
		out, err = m.sys.run(ctx, "nmcli", "-t", "-f", "RUNNING", "general")
		if err == nil && strings.TrimSpace(out) == "running" {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-m.wait(3 * time.Second):
		}
	}
	return fmt.Errorf("NetworkManager is not running: %v", err)
}

// RecoverAtStart reverts a trial the core finds at its start: a restart (of the core or the machine)
// during a trial always goes back (D7). It tries again for ten minutes.
func (m *Manager) RecoverAtStart(ctx context.Context) {
	for attempt := 0; attempt < 30; attempt++ {
		if !m.Open() {
			return
		}
		if _, err := os.Stat(m.file(keptFile)); err == nil {
			m.finishKept()
			return
		}
		err := m.Revert(ctx, "", EndRestart, nil)
		if err == nil || errors.Is(err, errNoTrial) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-m.wait(20 * time.Second):
		}
	}
}

// finishKept ends a keep that was cut before its record.
func (m *Manager) finishKept() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if j, err := m.readJournal(keptFile); err == nil {
		m.record(j, "kept", EndKept)
		m.dropJournal(j, keptFile)
	}
}

// ReverterRun is the backup timer's process: it waits for the deadline if it is not passed yet, then
// reverts, unless the trial was kept meanwhile.
func (m *Manager) ReverterRun(ctx context.Context, id string) error {
	var err error
	for attempt := 0; attempt < 30; attempt++ {
		if j, rerr := m.readJournal(pendingFile); rerr == nil && j.ID == id {
			if left := j.Deadline.Sub(m.clock()); left > 0 {
				<-m.wait(left)
			}
		}
		if err = m.Revert(ctx, id, EndTimeout, nil); err == nil || errors.Is(err, errNoTrial) {
			return nil
		}
		if !errors.Is(err, errNotDue) {
			<-m.wait(20 * time.Second)
		}
	}
	return err
}

func (m *Manager) record(j *journal, state, reason string) {
	last := Last{ID: j.ID, Iface: j.Iface, State: state, Reason: reason, At: m.clock().UTC(), Old: j.Old, New: j.New, CodeHash: j.CodeHash}
	last.Error = strings.TrimSpace(j.Cause + " " + j.Note)
	if b, err := json.Marshal(last); err == nil {
		_ = writeAtomic(m.file(lastFile), b, 0o600)
	}
}

func (m *Manager) dropJournal(j *journal, name string) {
	_ = os.Remove(m.file(name))
	_ = os.RemoveAll(m.file(j.ID))
	_ = syncDir(m.Dir)
}

func (m *Manager) readJournal(name string) (*journal, error) {
	b, err := os.ReadFile(m.file(name))
	if err != nil {
		return nil, err
	}
	var j journal
	if err := json.Unmarshal(b, &j); err != nil {
		return nil, err
	}
	return &j, nil
}

func (m *Manager) writeJournal(name string, j *journal) error {
	b, err := json.Marshal(j)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(m.Dir, 0o700); err != nil {
		return err
	}
	return writeAtomic(m.file(name), b, 0o600)
}

// timerUnit is the name of the backup timer of a trial.
func timerUnit(id string) string { return "casaos-network-revert-" + id }

// startTimer has systemd start "<Self> network revert-at <id>" in a process of its own, which waits for the
// deadline and goes back. Behind the core's own watch it starts 90 seconds after the deadline, should the
// core be stuck by then; when nothing else watches (the shell's apply), at the deadline.
func (m *Manager) startTimer(ctx context.Context, j *journal, backup bool) error {
	if m.Self == "" {
		return nil
	}
	after := TrialSeconds
	if backup {
		after += 90
	}
	_, err := m.sys.run(ctx, "systemd-run", "--unit="+timerUnit(j.ID), "--on-active="+strconv.Itoa(after)+"s",
		"--timer-property=AccuracySec=1s", m.Self, "network", "revert-at", j.ID)
	return err
}

func (m *Manager) stopTimer(ctx context.Context, id string) {
	if m.Self == "" {
		return
	}
	_, _ = m.sys.run(ctx, "systemctl", "stop", timerUnit(id)+".timer")
}
