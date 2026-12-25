package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// The fleet's cluster (Docker swarm), optional: the master turns it on and is its
// manager, alone by default; a box becomes a node only once its owner accepted
// it on the box itself (swarm_member.go). Only the worker's join token ever
// travels, through the box's tunnel, and it is rotated after each join, whatever
// came of it; a manager is made by promoting a node from the master.

// swarmMTU is the overlay's MTU on the fleet's private network (MTU 1280): the
// default 1450 loses large packets silently, measured (S0).
const swarmMTU = "1280"

// Our labels on a node; the owner's free labels may not start with swarmLabelPrefix.
const (
	swarmLabelPrefix = "recasaos."
	LabelBoxID       = "recasaos.box.id"
	LabelBoxName     = "recasaos.box.name"
	LabelArch        = "recasaos.arch"
)

// swarmRecord is swarm.json on the master: the cluster it made, and the node of each box.
type swarmRecord struct {
	ClusterID string            `json:"cluster_id"`
	Mode      string            `json:"mode"` // fleet: on the private network's address; local: on an address the owner chose
	Addr      string            `json:"addr"`
	SelfNode  string            `json:"self_node"`
	Nodes     map[string]string `json:"nodes,omitempty"` // box id -> node id
	// RotateOwed: a rotation of the join tokens failed; the next join rotates before anything else
	RotateOwed bool `json:"rotate_owed,omitempty"`
}

// swarmCleanupCtx is a fresh deadline for undoing a step whose own deadline may be spent.
func swarmCleanupCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 30*time.Second)
}

func (f *Fleet) swarmPath() string { return filepath.Join(f.Root, StateDir, "swarm.json") }

func (f *Fleet) loadSwarm() (swarmRecord, bool) {
	var r swarmRecord
	// a record with the master's node alone is on too: a cluster made whose id could not be read, to turn off
	if !f.loadJSON(f.swarmPath(), &r) || (r.ClusterID == "" && r.SelfNode == "") {
		return swarmRecord{}, false
	}
	if r.Nodes == nil {
		r.Nodes = map[string]string{}
	}
	return r, true
}

func (f *Fleet) saveSwarm(r swarmRecord) error {
	if err := f.cutHere("swarm.json"); err != nil {
		return err
	}
	return saveJSON(f.swarmPath(), r)
}

// SwarmOn says whether this master runs the fleet's cluster.
func (f *Fleet) SwarmOn() bool {
	_, on := f.loadSwarm()
	return on
}

// ErrDockerAnswers refuses a forget: Docker answers, so the cluster is turned off the normal way.
var ErrDockerAnswers = errors.New("Docker answers on this box: turn the cluster off instead of forgetting it")

// forgetRefused says whether a forget may go on after the probe's err: only
// when nothing answers on Docker's socket (gone, or refusing connections). A
// Docker that answered, even with an error, is turned off the normal way; one
// too slow may be busy, and is asked again.
func forgetRefused(err error) error {
	var ee *engineError
	switch {
	case err == nil, errors.As(err, &ee):
		return ErrDockerAnswers
	case errors.Is(err, ErrNoDocker), errors.Is(err, ErrDockerDown):
		return nil
	}
	return err
}

// ErrSwarmOn is a change of the fleet the cluster must be turned off for first.
var ErrSwarmOn = errors.New("the fleet's cluster is on: turn it off first")

// ErrSwarmOff is a cluster route while the cluster is off.
var ErrSwarmOff = errors.New("the fleet's cluster is off")

// SwarmView is GET /v1/fleet/swarm.
type SwarmView struct {
	On          bool   `json:"on"`
	Mode        string `json:"mode,omitempty"`
	Addr        string `json:"addr,omitempty"`
	DefaultAddr string `json:"default_addr,omitempty"` // the master's address on the fleet's private network: what turning on takes when no address is given
	// Reason: why this master cannot run a cluster now (podman, docker_missing, other_swarm, engine_error)
	Reason string         `json:"reason,omitempty"`
	Error  string         `json:"error,omitempty"` // the engine failed to list the nodes
	Boxes  []SwarmBoxView `json:"boxes"`
	// Others are nodes of the cluster that are no box of the fleet: joined by hand, or a box removed while away
	Others []SwarmNodeView `json:"others,omitempty"`
}

// SwarmBoxView is one box of the fleet and its place in the cluster.
type SwarmBoxView struct {
	ID       string         `json:"id"`
	Name     string         `json:"name"`
	Self     bool           `json:"self"`
	Online   bool           `json:"online"`
	Accepted bool           `json:"accepted"` // as the box said it just now; the master itself needs none
	Node     *SwarmNodeView `json:"node,omitempty"`
	Reason   string         `json:"reason,omitempty"` // why it cannot join now; "" when it can, or is a node
}

// SwarmNodeView is one node as the master's engine lists it.
type SwarmNodeView struct {
	ID           string            `json:"id"`
	Hostname     string            `json:"hostname"`
	Role         string            `json:"role"`         // manager | worker
	Availability string            `json:"availability"` // active | pause | drain
	State        string            `json:"state"`        // ready | down | unknown | disconnected
	Addr         string            `json:"addr,omitempty"`
	Arch         string            `json:"arch,omitempty"`
	Engine       string            `json:"engine"` // the node's Docker Engine version as Docker reports it; "" when unknown
	Leader       bool              `json:"leader,omitempty"`
	Reachability string            `json:"reachability,omitempty"` // a manager's
	Labels       map[string]string `json:"labels"`                 // the owner's free labels
	System       map[string]string `json:"system_labels"`          // ours: box id, box name, architecture
}

func nodeView(n EngineNode) *SwarmNodeView {
	v := &SwarmNodeView{ID: n.ID, Hostname: n.Hostname, Role: n.Spec.Role, Availability: n.Spec.Availability, State: n.State, Addr: n.Addr,
		Arch: archOf(n.Arch), Engine: n.Engine, Leader: n.Leader, Reachability: n.Reachability, Labels: map[string]string{}, System: map[string]string{}}
	for k, val := range n.Spec.Labels {
		if strings.HasPrefix(k, swarmLabelPrefix) {
			v.System[k] = val
		} else {
			v.Labels[k] = val
		}
	}
	return v
}

// archOf is an engine's architecture as image platforms name it.
func archOf(a string) string {
	switch a {
	case "x86_64":
		return "amd64"
	case "aarch64":
		return "arm64"
	case "armv7l", "armhf":
		return "arm"
	}
	return a
}

// swarmMaster is the master's state for a cluster route.
func (f *Fleet) swarmMaster() (MasterState, error) {
	st, on := f.snapshot()
	if !on {
		return MasterState{}, ErrMasterOff
	}
	return st, nil
}

// SwarmStatus is the one read the Fleet page needs: whether the cluster is on,
// each box's node (role, availability, state) or why it cannot join.
func (f *Fleet) SwarmStatus() (SwarmView, error) {
	st, err := f.swarmMaster()
	if err != nil {
		return SwarmView{}, err
	}
	ctx, cancel := swarmCtx()
	defer cancel()
	rec, on := f.loadSwarm()
	v := SwarmView{On: on, DefaultAddr: st.NetAddr, Boxes: []SwarmBoxView{}}
	info, perr := f.Swarm.Probe(ctx)
	nodes := map[string]EngineNode{}
	if on {
		v.Mode, v.Addr = rec.Mode, rec.Addr
		list, err := f.Swarm.Nodes(ctx)
		if err != nil {
			v.Error = err.Error()
		}
		for _, n := range list {
			nodes[n.ID] = n
		}
	} else {
		v.Reason = engineReason(info, perr, "")
	}
	asked := f.askSwarmStates(st)
	seen := map[string]bool{}
	for _, b := range st.Boxes {
		bv := SwarmBoxView{ID: b.ID, Name: b.Name, Self: b.Self, Online: b.Self || f.online(b.ID)}
		id := rec.Nodes[b.ID]
		if b.Self {
			id = rec.SelfNode
		}
		if n, ok := nodes[id]; ok && id != "" {
			bv.Node, seen[id] = nodeView(n), true
		}
		switch {
		case b.Self:
			bv.Accepted = true
			if bv.Node == nil {
				bv.Reason = engineReason(info, perr, "")
			}
		case !bv.Online:
			bv.Reason = SwarmOffline
		case !slices.Contains(b.Caps, CapSwarm):
			bv.Reason = SwarmOldCore
		default:
			a := asked[b.ID]
			bv.Accepted = a.Accepted
			if bv.Node == nil {
				bv.Reason = a.Reason
			}
			if a.ClusterID != "" && (!on || a.ClusterID != rec.ClusterID) { // a leave it missed: told again now
				bv.Reason = SwarmOtherSwarm
				go f.reconcileSwarm(b.ID)
			}
		}
		v.Boxes = append(v.Boxes, bv)
	}
	if on && rec.SelfNode != "" && !seen[rec.SelfNode] && !hasSelf(st.Boxes) {
		if n, ok := nodes[rec.SelfNode]; ok { // a master that is no box of its own fleet
			v.Boxes = append(v.Boxes, SwarmBoxView{Self: true, Online: true, Accepted: true, Node: nodeView(n)})
			seen[rec.SelfNode] = true
		}
	}
	for id, n := range nodes {
		if !seen[id] {
			v.Others = append(v.Others, *nodeView(n))
		}
	}
	sort.Slice(v.Others, func(i, j int) bool { return v.Others[i].ID < v.Others[j].ID })
	return v, nil
}

func hasSelf(boxes []Box) bool {
	return slices.ContainsFunc(boxes, func(b Box) bool { return b.Self })
}

func (f *Fleet) online(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tunnels[id] != nil
}

// swarmAskWait bounds the state read's question to each box.
var swarmAskWait = 8 * time.Second

// askSwarmStates asks every online box that can be a node where it stands, all at once.
func (f *Fleet) askSwarmStates(st MasterState) map[string]ctlSwarmState {
	out := map[string]ctlSwarmState{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, b := range st.Boxes {
		if b.Self || !slices.Contains(b.Caps, CapSwarm) || !f.online(b.ID) {
			continue
		}
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			s, err := f.swarmState(id)
			if err != nil {
				s = ctlSwarmState{Reason: SwarmEngineError}
				if errors.Is(err, ErrOffline) {
					s.Reason = SwarmOffline
				}
			}
			mu.Lock()
			out[id] = s
			mu.Unlock()
		}(b.ID)
	}
	wg.Wait()
	return out
}

// swarmState asks one box, swarmAskWait at most.
func (f *Fleet) swarmState(id string) (ctlSwarmState, error) {
	type answer struct {
		s   ctlSwarmState
		err error
	}
	ch := make(chan answer, 1)
	go func() {
		var s ctlSwarmState
		body, err := f.control(id, "swarm_state", struct{}{})
		if err == nil {
			err = json.Unmarshal(body, &s)
		}
		ch <- answer{s, err}
	}()
	select {
	case a := <-ch:
		return a.s, a.err
	case <-time.After(swarmAskWait):
		return ctlSwarmState{}, ErrTimeout
	}
}

// EnableSwarm turns the cluster on: this master alone its manager, listening and
// advertising on addr only; addr "" is the master's address on the fleet's
// private network, where the overlay's MTU is set to fit it. Any other address
// must be one of this box's own (its LAN, for boxes on one site).
func (f *Fleet) EnableSwarm(addr string) error {
	// under relayMu, as turning the fleet off or changing master are: neither can slip in between this read and the end
	f.relayMu.Lock()
	defer f.relayMu.Unlock()
	st, err := f.swarmMaster()
	if err != nil {
		return err
	}
	if f.handoverPending() {
		return ErrHandoverPending
	}
	f.swarmMu.Lock()
	defer f.swarmMu.Unlock()
	if _, on := f.loadSwarm(); on {
		return errors.New("the fleet's cluster is on already")
	}
	mode := "local"
	if addr == "" || addr == st.NetAddr {
		if st.NetAddr == "" {
			return errors.New("this fleet has no private network: give one of this box's own addresses to run the cluster on")
		}
		addr, mode = st.NetAddr, "fleet"
	} else if err := f.ownAddr(addr); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	info, perr := f.Swarm.Probe(ctx)
	if r := engineReason(info, perr, ""); r != "" {
		return &SwarmRefusal{Reason: r, Message: strings.Replace(swarmReasonText[r], "the box", "this box", 1)}
	}
	_, serr := os.Stat(f.swarmPath())
	ranOne := serr == nil
	// recorded at once: a cluster this master made and could not undo is still its own to turn off
	rec := swarmRecord{Mode: mode, Addr: addr, Nodes: map[string]string{}}
	undo := func(cause error) error {
		cctx, ccancel := swarmCleanupCtx()
		defer ccancel()
		if lerr := f.Swarm.Leave(cctx, true); lerr != nil { // the cluster made a moment ago, and nothing else
			f.Log("fleet: cannot undo the cluster just made; turn the cluster off to finish", lerr)
			return cause
		}
		var rerr error
		if ranOne {
			rerr = f.saveSwarm(swarmRecord{})
		} else if err := os.Remove(f.swarmPath()); err != nil && !errors.Is(err, fs.ErrNotExist) {
			rerr = err
		}
		if rerr != nil {
			f.Log("fleet: cannot forget the cluster undone", rerr)
		}
		return cause
	}
	nodeID, err := f.Swarm.Init(ctx, addr)
	if err != nil {
		// the answer may be lost while the swarm was made: Docker was in none a moment ago, so one now is this call's
		var ee *engineError
		if errors.As(err, &ee) { // Docker answered a refusal: it made nothing, and a swarm there now is someone else's
			return err
		}
		pctx, pcancel := swarmCleanupCtx()
		i, perr := f.Swarm.Probe(pctx)
		pcancel()
		if perr != nil || i.State == "inactive" || !i.Manager || i.NodeID == "" {
			return err
		}
		rec.ClusterID, rec.SelfNode = i.ClusterID, i.NodeID
		if serr := f.saveSwarm(rec); serr != nil {
			f.Log("fleet: cannot record the cluster made by an init that failed", serr)
		}
		return undo(err)
	}
	rec.SelfNode = nodeID
	if i, err := f.Swarm.Probe(ctx); err == nil && i.NodeID == nodeID {
		rec.ClusterID = i.ClusterID
	}
	if err := f.saveSwarm(rec); err != nil {
		return undo(err)
	}
	if mode == "fleet" {
		if err := f.Swarm.RecreateIngress(ctx, swarmMTU); err != nil {
			return undo(err)
		}
	}
	clusterID, _, err := f.Swarm.WorkerToken(ctx)
	if err != nil {
		return undo(err)
	}
	if rec.ClusterID != "" && clusterID != rec.ClusterID {
		return undo(errors.New("this box's Docker answered for another cluster than the one just made"))
	}
	rec.ClusterID = clusterID
	name, _ := f.Hostname()
	selfID := ""
	for _, b := range st.Boxes {
		if b.Self {
			name, selfID = b.Name, b.ID
		}
	}
	if err := f.labelNode(ctx, nodeID, selfID, name, info.Arch, nil); err != nil {
		f.Log("fleet: cannot label the master's node", err)
	}
	if err := f.saveSwarm(rec); err != nil {
		return undo(err)
	}
	f.note(JournalEntry{Kind: KindSwarmOn, Box: selfID, Name: name, Text: mode + " " + addr})
	return nil
}

// ownAddr checks that addr is an IP address of one of this box's interfaces.
func (f *Fleet) ownAddr(addr string) error {
	ip := net.ParseIP(addr)
	if ip == nil || ip.IsLoopback() || ip.IsUnspecified() || ip.IsMulticast() {
		return errors.New("give an IP address of this box, as its network settings show it")
	}
	addrs, err := f.LocalAddrs()
	if err != nil {
		return err
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
			return nil
		}
	}
	return errors.New("this address is none of this box's own")
}

// labelNode sets our labels on a node, and the owner's free ones when free is not nil.
func (f *Fleet) labelNode(ctx context.Context, nodeID, boxID, name, arch string, free map[string]string) error {
	return f.Swarm.UpdateNode(ctx, nodeID, func(s *NodeSpec) {
		if free != nil {
			for k := range s.Labels {
				if !strings.HasPrefix(k, swarmLabelPrefix) {
					delete(s.Labels, k)
				}
			}
			for k, v := range free {
				s.Labels[k] = v
			}
		}
		if boxID != "" {
			s.Labels[LabelBoxID] = boxID
		}
		s.Labels[LabelBoxName] = cut(name)
		if arch != "" {
			s.Labels[LabelArch] = archOf(arch)
		}
	})
}

// DisableSwarm turns the cluster off: each node box online is told to leave,
// then the master leaves (by force, as the last manager). A box offline now is
// told when its tunnel comes back (reconcileSwarm). A swarm this master's
// Docker is in that is not the one it made is left alone, and only forgotten.
//
// forget drops the record when this box's Docker cannot be reached (gone for
// good): nothing is left on the master's side, the boxes online are still told
// to leave. Refused while Docker answers.
func (f *Fleet) DisableSwarm(forget bool) error {
	st, err := f.swarmMaster()
	if err != nil {
		return err
	}
	f.swarmMu.Lock()
	defer f.swarmMu.Unlock()
	rec, on := f.loadSwarm()
	if !on {
		return nil
	}
	pctx, pcancel := swarmCtx()
	defer pcancel()
	// a Docker that does not answer, its socket gone included (stopped): the record stays, the owner asks again or forgets
	info, err := f.Swarm.Probe(pctx)
	if forget {
		if rerr := forgetRefused(err); rerr != nil {
			return rerr
		}
	} else if err != nil {
		return err
	}
	for boxID := range rec.Nodes {
		if f.online(boxID) {
			if _, err := f.control(boxID, "swarm_leave", ctlSwarmLeave{ClusterID: rec.ClusterID}); err != nil {
				// asked again when it comes back, or when the page reads the state (SwarmStatus)
				f.note(JournalEntry{Kind: KindSwarmLeaveFailed, Box: boxID, Name: boxName(st, boxID), Text: cut(err.Error())})
			}
		}
	}
	// never on an empty cluster id: a worker of another swarm reports none either
	ours := (rec.ClusterID != "" && info.ClusterID == rec.ClusterID) || (rec.SelfNode != "" && info.NodeID == rec.SelfNode)
	if !forget && info.State != "inactive" && ours {
		// its own deadline: the boxes above may have taken 30 s each
		ctx, cancel := swarmCleanupCtx()
		defer cancel()
		if err := f.Swarm.Leave(ctx, true); err != nil {
			return err
		}
	}
	// kept, empty: a master that ran a cluster asks each box back whether it left it (reconcileSwarm)
	if err := f.saveSwarm(swarmRecord{}); err != nil {
		return err
	}
	name, selfID := selfName(st, f)
	text := ""
	if forget {
		text = "forgotten: Docker could not be reached"
	}
	f.note(JournalEntry{Kind: KindSwarmOff, Box: selfID, Name: name, Text: text})
	return nil
}

func selfName(st MasterState, f *Fleet) (string, string) {
	for _, b := range st.Boxes {
		if b.Self {
			return b.Name, b.ID
		}
	}
	h, _ := f.Hostname()
	return h, ""
}

// SwarmJoin makes box id a worker of the cluster. The box must have accepted it
// on itself; the master cannot. The worker token goes through the box's tunnel
// only, and both tokens are rotated afterwards whatever came of it. The box's
// node is the one that appeared in the master's own list: what the box says of
// its node id must match it, never stand for it.
func (f *Fleet) SwarmJoin(id string) (err error) {
	st, err := f.swarmMaster()
	if err != nil {
		return err
	}
	i := indexOf(st.Boxes, id)
	if i < 0 {
		return ErrNoBox
	}
	b := st.Boxes[i]
	f.swarmMu.Lock()
	defer f.swarmMu.Unlock()
	rec, on := f.loadSwarm()
	switch {
	case !on:
		return ErrSwarmOff
	case b.Self:
		return errors.New("the master is the cluster's manager already")
	case !f.online(id):
		return &SwarmRefusal{Reason: SwarmOffline}
	case !slices.Contains(b.Caps, CapSwarm):
		return &SwarmRefusal{Reason: SwarmOldCore}
	}
	ctx, cancel := context.WithTimeout(context.Background(), ctlWait+30*time.Second)
	defer cancel()
	info, err := f.Swarm.Probe(ctx)
	if err != nil {
		return err
	}
	if info.ClusterID != rec.ClusterID { // this box's Docker is in another swarm now: never touched
		return errors.New("this box's Docker is no longer the manager of the fleet's cluster")
	}
	if rec.RotateOwed { // the token a box was given last must be worth nothing before another one leaves
		if err := f.Swarm.RotateTokens(ctx); err != nil {
			return fmt.Errorf("the join tokens could not be renewed since the last join: %w", err)
		}
		rec.RotateOwed = false
		if err := f.saveSwarm(rec); err != nil {
			return err
		}
	}
	before, err := f.Swarm.Nodes(ctx)
	if err != nil {
		return err
	}
	if n, ok := rec.Nodes[id]; ok && slices.ContainsFunc(before, func(e EngineNode) bool { return e.ID == n }) {
		return errors.New("this box is a node of the cluster already")
	}
	clusterID, token, err := f.Swarm.WorkerToken(ctx)
	if err != nil {
		return err
	}
	if clusterID != rec.ClusterID {
		return errors.New("this box's Docker is no longer the manager of the fleet's cluster")
	}
	// owed on disk before the token leaves: a master stopped in between renews it before the next join
	rec.RotateOwed = true
	if err := f.saveSwarm(rec); err != nil {
		return err
	}
	defer func() {
		rctx, rcancel := swarmCleanupCtx()
		defer rcancel()
		if rerr := f.Swarm.RotateTokens(rctx); rerr != nil {
			f.note(JournalEntry{Kind: KindSwarmJoin, Box: b.ID, Name: b.Name, Result: "rotation_failed"})
			if err == nil {
				err = errors.New("the box joined, but the join tokens could not be renewed: they are renewed before the next join")
			}
			return
		}
		if r, ok := f.loadSwarm(); ok && r.RotateOwed {
			r.RotateOwed = false
			if serr := f.saveSwarm(r); serr != nil {
				f.Log("fleet: cannot record the renewed join tokens; they are renewed again before the next join", serr)
			}
		}
	}()
	body, err := f.control(id, "swarm_join", ctlSwarmJoin{ClusterID: clusterID, Token: token, Remote: net.JoinHostPort(rec.Addr, swarmPort)})
	token = ""
	if err != nil {
		err = swarmRefused(err)
		f.note(JournalEntry{Kind: KindSwarmJoin, Box: b.ID, Name: b.Name, Result: resultOf(err), Text: err.Error()})
		return err
	}
	var joined ctlSwarmJoined
	json.Unmarshal(body, &joined) //nolint:errcheck // checked against the list below
	// From here the box is in the cluster: a step that fails asks it to leave again, and drops the node.
	undo := func(cause error) error {
		f.control(id, "swarm_leave", ctlSwarmLeave{ClusterID: clusterID}) //nolint:errcheck // else told when it comes back
		cctx, ccancel := swarmCleanupCtx()
		defer ccancel()
		if joined.NodeID != "" {
			f.Swarm.RemoveNode(cctx, joined.NodeID) //nolint:errcheck // listed in the state's others if it stays
		}
		f.note(JournalEntry{Kind: KindSwarmJoin, Box: b.ID, Name: b.Name, Result: "failed", Text: cut(cause.Error())})
		return cause
	}
	after, err := f.Swarm.Nodes(ctx)
	if err != nil {
		joined.NodeID = "" // the box's word, never checked against the list: never removed on it
		return undo(err)
	}
	var fresh []EngineNode
	for _, n := range after {
		if !slices.ContainsFunc(before, func(e EngineNode) bool { return e.ID == n.ID }) {
			fresh = append(fresh, n)
		}
	}
	if len(fresh) != 1 || fresh[0].ID != joined.NodeID {
		joined.NodeID = "" // not a node this master can tell is the box's: never removed on its word
		return undo(errors.New("the box's node could not be told apart in the cluster: check the nodes the cluster lists"))
	}
	node := fresh[0]
	rec.Nodes[id] = node.ID
	if err := f.saveSwarm(rec); err != nil {
		return undo(err)
	}
	if err := f.labelNode(ctx, node.ID, b.ID, b.Name, node.Arch, nil); err != nil {
		f.Log("fleet: cannot label a box's node", err)
	}
	f.note(JournalEntry{Kind: KindSwarmJoin, Box: b.ID, Name: b.Name, Status: 200})
	return nil
}

func boxName(st MasterState, id string) string {
	if i := indexOf(st.Boxes, id); i >= 0 {
		return st.Boxes[i].Name
	}
	return id
}

// swarmRefused turns a box's refusal back into its reason, when it said one of ours.
func swarmRefused(err error) error {
	var r *ctlRefused
	if !errors.As(err, &r) {
		return err
	}
	for reason, text := range swarmReasonText {
		if r.Message == text {
			return &SwarmRefusal{Reason: reason}
		}
	}
	return errors.New(r.Message)
}

// resultOf is a journal Result for a join that did not go through.
func resultOf(err error) string {
	var r *SwarmRefusal
	switch {
	case errors.As(err, &r):
		return r.Reason
	case errors.Is(err, ErrOffline):
		return "offline"
	case errors.Is(err, ErrTimeout):
		return "timeout"
	}
	return "failed"
}

// SwarmRemove takes box id out of the cluster: told to leave when online (its
// acceptance goes with it), its node demoted and removed on the master. A box
// offline now is told when its tunnel comes back.
func (f *Fleet) SwarmRemove(id string) error {
	st, err := f.swarmMaster()
	if err != nil {
		return err
	}
	f.swarmMu.Lock()
	defer f.swarmMu.Unlock()
	rec, on := f.loadSwarm()
	if _, box := rec.Nodes[id]; on && !box && indexOf(st.Boxes, id) < 0 {
		return f.removeOther(rec, id)
	}
	return f.swarmForget(st, id, true, KindSwarmRemoved)
}

// removeOther removes a node that is no box of the fleet (the state's others):
// one joined by hand, or left by a box removed while its node could not be. Never
// the master's own. The caller holds swarmMu.
func (f *Fleet) removeOther(rec swarmRecord, nodeID string) error {
	if nodeID == rec.SelfNode {
		return errors.New("the master's own node is removed by turning the cluster off")
	}
	ctx, cancel := swarmCtx()
	defer cancel()
	info, err := f.Swarm.Probe(ctx)
	if err != nil {
		return err
	}
	if info.ClusterID != rec.ClusterID { // this box's Docker is in another swarm now: never touched
		return errors.New("this box's Docker is no longer the manager of the fleet's cluster")
	}
	nodes, err := f.Swarm.Nodes(ctx)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(nodes, func(n EngineNode) bool { return n.ID == nodeID }) {
		return ErrNoBox
	}
	f.Swarm.UpdateNode(ctx, nodeID, func(s *NodeSpec) { s.Role = "worker" }) //nolint:errcheck // a node already gone has no role to drop
	if err := f.Swarm.RemoveNode(ctx, nodeID); err != nil {
		return err
	}
	for box, n := range rec.Nodes {
		if n == nodeID {
			delete(rec.Nodes, box)
		}
	}
	if err := f.saveSwarm(rec); err != nil {
		return err
	}
	f.note(JournalEntry{Kind: KindSwarmRemoved, Text: nodeID})
	return nil
}

// swarmForget drops box id's node, demoted first while it may still answer; tell
// says whether to tell the box, kind what the journal says. The caller holds swarmMu.
func (f *Fleet) swarmForget(st MasterState, id string, tell bool, kind string) error {
	rec, on := f.loadSwarm()
	if !on {
		return ErrSwarmOff
	}
	nodeID, ok := rec.Nodes[id]
	if !ok {
		return errors.New("this box is no node of the cluster")
	}
	ctx, cancel := context.WithTimeout(context.Background(), ctlWait+20*time.Second)
	defer cancel()
	f.Swarm.UpdateNode(ctx, nodeID, func(s *NodeSpec) { s.Role = "worker" }) //nolint:errcheck // a node already gone has no role to drop
	if tell && f.online(id) {
		if _, err := f.control(id, "swarm_leave", ctlSwarmLeave{ClusterID: rec.ClusterID}); err != nil {
			f.Log("fleet: a box did not leave the cluster; it is told again when it comes back", err)
		}
	}
	if err := f.Swarm.RemoveNode(ctx, nodeID); err != nil {
		return err
	}
	delete(rec.Nodes, id)
	if err := f.saveSwarm(rec); err != nil {
		return err
	}
	name := id
	if i := indexOf(st.Boxes, id); i >= 0 {
		name = st.Boxes[i].Name
	}
	f.note(JournalEntry{Kind: kind, Box: id, Name: name})
	return nil
}

// dropFromSwarm takes a box the owner removes from the fleet out of the cluster,
// best-effort: the removal itself never fails for it. The caller holds relayMu.
func (f *Fleet) dropFromSwarm(id string) {
	rec, on := f.loadSwarm()
	if _, node := rec.Nodes[id]; !on || !node {
		return
	}
	st, err := f.swarmMaster()
	if err != nil {
		return
	}
	f.swarmMu.Lock()
	defer f.swarmMu.Unlock()
	if err := f.swarmForget(st, id, true, KindSwarmRemoved); err != nil {
		f.Log("fleet: cannot take a removed box out of the cluster", err)
	}
}

// maxFreeLabels bounds the owner's labels on one node.
const maxFreeLabels = 32

var labelKey = regexp.MustCompile(`^[a-z0-9]([a-z0-9._-]{0,62}[a-z0-9])?$`)

// validLabels checks the owner's free labels: Docker's key shape, ours left out.
func validLabels(labels map[string]string) error {
	if len(labels) > maxFreeLabels {
		return errors.New("32 labels at most")
	}
	for k, v := range labels {
		if !labelKey.MatchString(k) || strings.HasPrefix(k, swarmLabelPrefix) {
			return errors.New("a label's name is lower-case letters, digits, dot, dash or underscore, and never starts with recasaos.")
		}
		if len(v) > 256 || strings.IndexFunc(v, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
			return errors.New("a label's value is 256 plain characters at most")
		}
	}
	return nil
}

// SwarmLabels replaces the owner's free labels on box id's node; ours stay.
func (f *Fleet) SwarmLabels(id string, labels map[string]string) error {
	if err := validLabels(labels); err != nil {
		return err
	}
	st, err := f.swarmMaster()
	if err != nil {
		return err
	}
	i := indexOf(st.Boxes, id)
	if i < 0 {
		return ErrNoBox
	}
	f.swarmMu.Lock()
	defer f.swarmMu.Unlock()
	rec, on := f.loadSwarm()
	if !on {
		return ErrSwarmOff
	}
	nodeID := rec.Nodes[id]
	if st.Boxes[i].Self {
		nodeID = rec.SelfNode
	}
	if nodeID == "" {
		return errors.New("this box is no node of the cluster")
	}
	ctx, cancel := swarmCtx()
	defer cancel()
	if err := f.labelNode(ctx, nodeID, id, st.Boxes[i].Name, "", labels); err != nil {
		return err
	}
	f.note(JournalEntry{Kind: KindSwarmLabels, Box: id, Name: st.Boxes[i].Name})
	return nil
}

// SwarmManagers sets the cluster's managers: the master and exactly the boxes
// given, none (the default: the master alone) or two (three managers, which
// survive one lost). Every other node is a worker.
func (f *Fleet) SwarmManagers(ids []string) error {
	if len(ids) != 0 && len(ids) != 2 {
		return errors.New("choose no box (the master alone) or two boxes (three managers)")
	}
	st, err := f.swarmMaster()
	if err != nil {
		return err
	}
	f.swarmMu.Lock()
	defer f.swarmMu.Unlock()
	rec, on := f.loadSwarm()
	if !on {
		return ErrSwarmOff
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	nodes, err := f.Swarm.Nodes(ctx)
	if err != nil {
		return err
	}
	state := map[string]EngineNode{}
	for _, n := range nodes {
		state[n.ID] = n
	}
	want := map[string]bool{}
	for _, id := range ids {
		nodeID, ok := rec.Nodes[id]
		if !ok || want[nodeID] {
			return errors.New("each manager must be a different box that is a node of the cluster, not the master")
		}
		if n := state[nodeID]; n.State != "ready" {
			return errors.New("a box to make a manager must be a node that is ready now")
		}
		want[nodeID] = true
	}
	type change struct {
		box, node, role string
		rank            int // 0: demote a manager that is not ready, 1: promote, 2: demote a ready one
	}
	var changes []change
	for boxID, nodeID := range rec.Nodes {
		n, ok := state[nodeID]
		if !ok {
			continue
		}
		role, rank := "worker", 2
		if want[nodeID] {
			role, rank = "manager", 1
		} else if n.State != "ready" {
			rank = 0
		}
		if n.Spec.Role != role {
			changes = append(changes, change{boxID, nodeID, role, rank})
		}
	}
	// a demotion of a reachable manager while another is down would lose the quorum Docker guards
	sort.Slice(changes, func(i, j int) bool {
		if changes[i].rank != changes[j].rank {
			return changes[i].rank < changes[j].rank
		}
		return changes[i].box < changes[j].box
	})
	for _, c := range changes {
		if err := f.Swarm.UpdateNode(ctx, c.node, func(s *NodeSpec) { s.Role = c.role }); err != nil {
			return err
		}
		f.note(JournalEntry{Kind: KindSwarmRole, Box: c.box, Name: boxName(st, c.box), Text: c.role})
	}
	return nil
}

// reconcileSwarm runs when a box's tunnel attaches: a box that joined a cluster
// by the fleet that is not this master's now (turned off, or the box removed,
// while it was away) is told to leave; a box this master counts as a node and
// that left on its own has its node removed here.
func (f *Fleet) reconcileSwarm(id string) {
	if _, err := os.Stat(f.swarmPath()); err != nil { // this master never ran a cluster: no box is in one by it
		return
	}
	st, err := f.swarmMaster()
	if err != nil {
		return
	}
	i := indexOf(st.Boxes, id)
	if i < 0 || st.Boxes[i].Self || !slices.Contains(st.Boxes[i].Caps, CapSwarm) {
		return
	}
	f.swarmMu.Lock()
	defer f.swarmMu.Unlock()
	s, err := f.swarmState(id)
	if err != nil {
		return
	}
	rec, on := f.loadSwarm()
	_, counted := rec.Nodes[id]
	switch {
	case s.ClusterID != "" && (!on || s.ClusterID != rec.ClusterID || !counted):
		if _, err := f.control(id, "swarm_leave", ctlSwarmLeave{ClusterID: s.ClusterID}); err == nil {
			f.note(JournalEntry{Kind: KindSwarmToldLeave, Box: id, Name: st.Boxes[i].Name})
		}
	case on && counted && s.NodeID == "" && s.Reason != SwarmEngineError && s.Reason != SwarmNoDocker:
		f.swarmForget(st, id, false, KindSwarmLeft) //nolint:errcheck // tried again at the next attach
	}
}
