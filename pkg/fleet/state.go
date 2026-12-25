package fleet

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/ReCasaOS/CasaOS/pkg/utils/file"
)

// StateDir holds master.json, member.json, relay.json and boxkey.json, under Root.
const StateDir = "/var/lib/casaos/fleet"

// Box is one enrolled box as the master keeps it: its key only hashed.
type Box struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	URL       string    `json:"url"`
	KeyHash   string    `json:"key_sha256"`
	Self      bool      `json:"self"`
	CreatedAt time.Time `json:"created_at,omitzero"`
	LastSeen  time.Time `json:"last_seen,omitzero"`
	Hostname  string    `json:"hostname"`
	Version   string    `json:"version"`
	// WebScheme and WebPort: where the box says its dashboard listens (validated hello), empty if unknown.
	WebScheme string `json:"web_scheme,omitempty"`
	WebPort   string `json:"web_port,omitempty"`
	// NeedsRecode: the master changed relay since this box's code was made, so the box
	// still looks for it on the old relay's network; cleared by RotateCode.
	NeedsRecode bool `json:"needs_recode,omitempty"`
	// Caps are what the box's core said it can do in its last hello (CapHandover, CapSwarm), known ones only.
	Caps []string `json:"caps,omitempty"`
	// NodeName is the box's name on the relay's private network when it is not
	// nodeName(ID): a box that was the fleet's master keeps the name it took then
	// (its hostname). Set from the master's own word only, never from a hello: a
	// box naming its node could make "remove this box" take another one off.
	NodeName string `json:"node_name,omitempty"`
}

// CapHandover: the box follows a change of master (the ctl frames, and the next master it is told of).
const CapHandover = "handover"

// knownCaps keeps the caps a hello says that this core knows, each once.
func knownCaps(said []string) []string {
	var out []string
	for _, c := range said {
		if (c == CapHandover || c == CapSwarm) && !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	return out
}

// node is the box's name on the relay's private network.
func (b Box) node() string {
	if b.NodeName != "" {
		return b.NodeName
	}
	return nodeName(b.ID, "")
}

// MasterState is master.json. Over a relay, it names the relay and the fleet
// there, and this box's address on the private network; the fleet's secret is
// in relay.json only.
type MasterState struct {
	Enabled bool   `json:"enabled"`
	Address string `json:"address"`
	Boxes   []Box  `json:"boxes"`
	Relay   string `json:"relay,omitempty"`
	FleetID string `json:"fleet_id,omitempty"`
	NetAddr string `json:"net_addr,omitempty"`
	// Gen counts the changes of master of this fleet: each handover gives the new
	// master one more. A box follows only a master of a higher gen.
	Gen int `json:"gen,omitempty"`
	// Received: this box took the role from another one (handover).
	Received *Received `json:"received,omitempty"`
	// Pending are the boxes not seen here since this box took the role, and
	// PostTo the box that gave it, told each time the list shrinks.
	Pending []string `json:"pending,omitempty"`
	PostTo  string   `json:"post_to,omitempty"`
	// SecretRotation says what became of the fleet's secret after this box took
	// the role: "done", "unsupported" (the relay has no such route) or "failed".
	SecretRotation string `json:"secret_rotation,omitempty"`
}

// Received is when, and from which box, a master took its role.
type Received struct {
	From string    `json:"from"`
	At   time.Time `json:"at"`
}

// MemberState is member.json: the code the owner pasted, kept, without its
// join key (spent on joining the relay's private network).
type MemberState struct {
	MasterURL        string `json:"master_url"`
	BoxID            string `json:"box_id"`
	Key              string `json:"key"`
	MasterCertSHA256 string `json:"master_cert_sha256"`
	Relay            string `json:"relay,omitempty"`
	// FleetID is the code's fleet at the relay: another fleet's code makes this
	// box leave this one first. Empty for a code of an older master.
	FleetID string `json:"fleet_id,omitempty"`
	// Gen is the gen of the master this box follows (MasterState.Gen).
	Gen int `json:"gen,omitempty"`
	// Next is the master this box was told the role is moving to: it goes
	// there only once that master took its key (handover.go).
	Next *NextMaster `json:"next,omitempty"`
	// MasterName and MovedAt: the master this box follows since a handover, and when it moved there.
	MasterName string    `json:"master_name,omitempty"`
	MovedAt    time.Time `json:"moved_at,omitzero"`
}

// NextMaster is a master a box may move to, as the current master said it.
type NextMaster struct {
	URL        string    `json:"u"`
	CertSHA256 string    `json:"f"`
	Gen        int       `json:"g"`
	Name       string    `json:"n,omitempty"`
	Until      time.Time `json:"until,omitzero"`
}

// sameMaster says whether two member.json name the same master with the same
// key: what the member loop must redial for. Next and the rest are not.
func (m MemberState) sameMaster(o MemberState) bool {
	return m.MasterURL == o.MasterURL && m.BoxID == o.BoxID && m.Key == o.Key &&
		m.MasterCertSHA256 == o.MasterCertSHA256 && m.Relay == o.Relay && m.FleetID == o.FleetID
}

// netOwn is netown.json: the relay whose private network this box joined (or is
// about to join) as a member. It exists only between the start of Join and the
// moment member.json says the same, so a crash in between leaves a network that
// Leave and the next Join still know to be this box's own.
type netOwn struct {
	Relay string `json:"relay"`
}

func (f *Fleet) netOwnPath() string { return filepath.Join(f.Root, StateDir, "netown.json") }

func (f *Fleet) loadNetOwn() (string, bool) {
	var s netOwn
	if !f.loadJSON(f.netOwnPath(), &s) || ValidMasterURL(s.Relay) != nil {
		return "", false
	}
	return s.Relay, true
}

func (f *Fleet) saveNetOwn(relay string) error { return saveJSON(f.netOwnPath(), netOwn{Relay: relay}) }

func (f *Fleet) clearNetOwn() {
	if err := os.Remove(f.netOwnPath()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		f.Log("fleet: cannot remove netown.json", err)
	}
}

func (f *Fleet) masterPath() string { return filepath.Join(f.Root, StateDir, "master.json") }
func (f *Fleet) memberPath() string { return filepath.Join(f.Root, StateDir, "member.json") }

// loadMaster reads master.json. No file is "role off"; a file that cannot be
// read or parsed, or whose address the code rule refuses, is "role off" too,
// said once in the log.
func (f *Fleet) loadMaster() (MasterState, bool) {
	var s MasterState
	if !f.loadJSON(f.masterPath(), &s) {
		return MasterState{}, false
	}
	if err := ValidMasterURL(s.Address); err != nil {
		f.Log("fleet: master.json has an address this box would not use, master off", err)
		return MasterState{}, false
	}
	return s, true
}

// saveMaster writes master.json atomically and 0600.
func (f *Fleet) saveMaster(s MasterState) error { return saveJSON(f.masterPath(), s) }

// loadMember reads member.json; the same rules as loadMaster.
func (f *Fleet) loadMember() (MemberState, bool) {
	var s MemberState
	if !f.loadJSON(f.memberPath(), &s) {
		return MemberState{}, false
	}
	if err := ValidMasterURL(s.MasterURL); err != nil {
		f.Log("fleet: member.json names a master this box would not dial, member off", err)
		return MemberState{}, false
	}
	return s, true
}

// saveMember writes member.json atomically and 0600.
func (f *Fleet) saveMember(s MemberState) error { return saveJSON(f.memberPath(), s) }

// clearMember forgets the master: no file, no role.
func (f *Fleet) clearMember() error {
	if err := os.Remove(f.memberPath()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func (f *Fleet) loadJSON(path string, v any) bool {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false
	}
	if err == nil {
		err = json.Unmarshal(data, v)
	}
	if err != nil {
		f.Log("fleet: cannot read "+filepath.Base(path)+", role off", err)
		return false
	}
	return true
}

func saveJSON(path string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return file.WriteFileAtomic(path, data)
}
