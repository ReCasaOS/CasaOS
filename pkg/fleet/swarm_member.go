package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
)

// CapSwarm: the box can join the fleet's cluster (the swarm_* ctl frames).
const CapSwarm = "swarm"

// Why a box cannot be a node of the cluster now; "" when it can.
const (
	SwarmOffline     = "offline"        // no tunnel to the master
	SwarmOldCore     = "old_core"       // its core does not say CapSwarm
	SwarmNotAccepted = "not_accepted"   // nobody accepted the cluster on the box itself
	SwarmPodman      = "podman"         // its engine is Podman, which has no swarm
	SwarmNoDocker    = "docker_missing" // Docker does not answer on the box
	SwarmOtherSwarm  = "other_swarm"    // its Docker is in a swarm the fleet did not make
	SwarmEngineError = "engine_error"   // its Docker answered something else
	SwarmNotAMember  = "not_a_member"   // the box follows no master (member routes)
)

// swarmJoinWait bounds a member's join: its answer, and the leave that undoes a
// join cut short, must reach the master before it gives up (ctlWait).
var swarmJoinWait = 20 * time.Second

// swarmAccept is swarm-accept.json on a member: the owner said on this box that
// the master of this fleet may make it a node. It names the box, the fleet and
// the master's certificate it was given for: a code for another box, another
// fleet or another master (a change of master) makes it worth nothing. Never a token.
type swarmAccept struct {
	BoxID      string    `json:"box_id"`
	FleetID    string    `json:"fleet_id,omitempty"`
	MasterCert string    `json:"master_cert_sha256"`
	At         time.Time `json:"accepted_at"`
	// ClusterID and NodeID: the cluster this box joined by the fleet, and its node there; empty before a join.
	ClusterID string `json:"cluster_id,omitempty"`
	NodeID    string `json:"node_id,omitempty"`
}

func (f *Fleet) swarmAcceptPath() string { return filepath.Join(f.Root, StateDir, "swarm-accept.json") }

// loadAccept reads the acceptance, if it is for the master st names.
func (f *Fleet) loadAccept(st MemberState) (swarmAccept, bool) {
	var a swarmAccept
	if !f.loadJSON(f.swarmAcceptPath(), &a) {
		return swarmAccept{}, false
	}
	return a, a.BoxID == st.BoxID && a.FleetID == st.FleetID && a.MasterCert == st.MasterCertSHA256
}

// clearAccept forgets the acceptance: a file that stays would let the master join this box again.
func (f *Fleet) clearAccept() error {
	if err := os.Remove(f.swarmAcceptPath()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// MemberSwarm is GET /v1/fleet/member/swarm: what this box allows, and where its Docker stands.
type MemberSwarm struct {
	Accepted bool      `json:"accepted"`
	At       time.Time `json:"accepted_at,omitzero"`
	Joined   bool      `json:"joined"`  // a node of the fleet's cluster, as this box recorded its join
	Manager  bool      `json:"manager"` // its Docker says it is a manager
	State    string    `json:"state,omitempty"`
	Reason   string    `json:"reason,omitempty"` // why it cannot be a node: podman, docker_missing, other_swarm, engine_error, not_a_member
}

// swarmCtx bounds one call of the engine made for a page.
func swarmCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 10*time.Second)
}

// engineReason says why an engine cannot join the fleet's cluster, a joined
// record (NodeID) aside: a Podman engine, none, or one in another swarm.
func engineReason(info EngineInfo, err error, nodeID string) string {
	switch {
	case errors.Is(err, ErrNoDocker):
		return SwarmNoDocker
	case err != nil:
		return SwarmEngineError
	case info.Podman:
		return SwarmPodman
	case info.State != "inactive" && (nodeID == "" || info.NodeID != nodeID):
		return SwarmOtherSwarm
	}
	return ""
}

// memberFor is this box's member.json when it follows a master that is not itself.
func (f *Fleet) memberFor() (MemberState, error) {
	f.mu.Lock()
	st, ok := f.loadMember()
	_, master := f.master()
	f.mu.Unlock()
	if !ok || master { // a master's own member half: it is the cluster's manager
		return MemberState{}, ErrNotAMember
	}
	return st, nil
}

// ErrNotAMember: the member's cluster routes on a box that follows no master.
var ErrNotAMember = errors.New("this box follows no master")

// MemberSwarmStatus is what this box allows and where its Docker stands.
func (f *Fleet) MemberSwarmStatus() (MemberSwarm, error) {
	st, err := f.memberFor()
	if err != nil {
		return MemberSwarm{Reason: SwarmNotAMember}, nil
	}
	ctx, cancel := swarmCtx()
	defer cancel()
	return f.memberSwarm(ctx, st), nil
}

func (f *Fleet) memberSwarm(ctx context.Context, st MemberState) MemberSwarm {
	a, accepted := f.loadAccept(st)
	info, err := f.Swarm.Probe(ctx)
	out := MemberSwarm{Accepted: accepted, State: info.State, Manager: info.Manager}
	if accepted {
		out.At = a.At
		out.Joined = a.NodeID != "" && err == nil && info.NodeID == a.NodeID
	}
	if !out.Joined {
		out.Reason = engineReason(info, err, "")
	}
	return out
}

// AcceptSwarm records, on this box, that its master may make it a node of the
// fleet's cluster: the owner saw the warning that the master can then do
// anything on this box. Refused when the box could not be a node anyway.
func (f *Fleet) AcceptSwarm() (MemberSwarm, error) {
	f.swarmMu.Lock() // before memberFor: enrol changes the master under swarmMu
	defer f.swarmMu.Unlock()
	st, err := f.memberFor()
	if err != nil {
		return MemberSwarm{}, err
	}
	ctx, cancel := swarmCtx()
	defer cancel()
	if _, ok := f.loadAccept(st); ok {
		return f.memberSwarm(ctx, st), nil
	}
	info, perr := f.Swarm.Probe(ctx)
	if r := engineReason(info, perr, ""); r != "" {
		return MemberSwarm{}, &SwarmRefusal{Reason: r}
	}
	if err := saveJSON(f.swarmAcceptPath(), swarmAccept{BoxID: st.BoxID, FleetID: st.FleetID, MasterCert: st.MasterCertSHA256, At: f.Now()}); err != nil {
		return MemberSwarm{}, err
	}
	logger.Info("fleet: the owner accepted on this box that its master may make it a node of the fleet's cluster")
	return f.memberSwarm(ctx, st), nil
}

// LeaveSwarm takes this box out of the fleet's cluster now, from the box
// itself, and withdraws the acceptance: it always works without the master. A
// swarm this box did not join by the fleet is left alone. The tunnel is cut
// so that the master, when it comes back, sees the box left and drops its node.
//
// forget withdraws the acceptance when this box's Docker cannot be reached
// (gone for good), without the leave Docker would have confirmed. Refused
// while Docker answers.
func (f *Fleet) LeaveSwarm(forget bool) error {
	f.swarmMu.Lock() // before memberFor: enrol changes the master under swarmMu
	defer f.swarmMu.Unlock()
	st, err := f.memberFor()
	if err != nil {
		return err
	}
	err = f.leaveOwnSwarm(st, forget)
	f.m.drop()
	return err
}

// leaveOwnSwarm leaves the cluster this box joined by the fleet, if its Docker
// is still that node, and forgets the acceptance. The caller holds swarmMu.
func (f *Fleet) leaveOwnSwarm(st MemberState, forget bool) error {
	a, ok := f.loadAccept(st)
	if !ok {
		return f.clearAccept() // an acceptance for another master is worth nothing
	}
	if forget { // whether this box joined or not: a forget is only for a Docker that cannot be reached
		ctx, cancel := swarmCtx()
		err := forgetRefused(func() error { _, err := f.Swarm.Probe(ctx); return err }())
		cancel()
		if err != nil {
			return err
		}
	} else if a.NodeID != "" {
		ctx, cancel := swarmCtx()
		defer cancel()
		// the record stays until Docker is seen out of that node: one that does not answer, or is stopped, is asked again later
		info, err := f.Swarm.Probe(ctx)
		if err != nil {
			return err
		}
		if info.State != "inactive" && info.NodeID == a.NodeID {
			// a manager leaves only by force: the box's right to leave comes first
			if err := f.Swarm.Leave(ctx, info.Manager); err != nil {
				return err
			}
		}
	}
	if err := f.clearAccept(); err != nil {
		return err
	}
	if forget {
		logger.Info("fleet: this box forgot the fleet's cluster, its Docker unreachable, and withdrew its acceptance")
		return nil
	}
	logger.Info("fleet: this box left the fleet's cluster and withdrew its acceptance")
	return nil
}

// SwarmRefusal is a refusal with one of the Swarm* reasons.
type SwarmRefusal struct {
	Reason  string
	Message string
}

func (e *SwarmRefusal) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return swarmReasonText[e.Reason]
}

var swarmReasonText = map[string]string{
	SwarmOffline:     "the box is offline",
	SwarmOldCore:     "the box's ReCasaOS is too old for the cluster: update it",
	SwarmNotAccepted: "the cluster was not accepted on the box itself: accept it in that box's Fleet page",
	SwarmPodman:      "the box runs Podman, which cannot be a node of a Docker swarm",
	SwarmNoDocker:    "Docker does not answer on the box",
	SwarmOtherSwarm:  "the box's Docker is already in another swarm",
	SwarmEngineError: "the box's Docker answered an error",
	SwarmNotAMember:  "this box follows no master",
}

// The bodies of the swarm_* ctl frames.
type ctlSwarmJoin struct {
	ClusterID string `json:"cluster_id"`
	Token     string `json:"token"`
	Remote    string `json:"remote"` // the manager, ip:2377
}

type ctlSwarmJoined struct {
	NodeID string `json:"node_id"`
}

type ctlSwarmLeave struct {
	ClusterID string `json:"cluster_id"`
}

// ctlSwarmState is what a box answers swarm_state: its acceptance and its engine.
type ctlSwarmState struct {
	Accepted  bool   `json:"accepted"`
	ClusterID string `json:"cluster_id,omitempty"` // the cluster it joined by the fleet
	NodeID    string `json:"node_id,omitempty"`    // its node there, as its Docker still says it
	Reason    string `json:"reason,omitempty"`
}

// obeySwarm runs one swarm_* ctl frame of the master this box dialed. Never on
// a master's own tunnel: the master is the cluster's manager already.
func (f *Fleet) obeySwarm(st MemberState, req frame) frame {
	if _, err := f.memberFor(); err != nil {
		return problem(http.StatusForbidden, "this tunnel is the master's own")
	}
	okBody := func(v any) frame {
		data, _ := json.Marshal(v)
		return frame{Status: http.StatusOK, Headers: map[string]string{"Content-Type": "application/json"}, Body: data}
	}
	refuse := func(reason string) frame {
		body, _ := json.Marshal(map[string]string{"message": swarmReasonText[reason], "reason": reason})
		return frame{Status: http.StatusConflict, Headers: map[string]string{"Content-Type": "application/json"}, Body: body}
	}
	f.swarmMu.Lock()
	defer f.swarmMu.Unlock()
	// what the tunnel was opened for must still be what this box follows: enrol changes it under swarmMu only
	if cur, err := f.memberFor(); err != nil || !cur.sameMaster(st) {
		return problem(http.StatusConflict, "this box follows another master now")
	}
	ctx, cancel := context.WithTimeout(context.Background(), swarmJoinWait+5*time.Second)
	defer cancel()
	switch req.Op {
	case "swarm_state":
		a, accepted := f.loadAccept(st)
		info, err := f.Swarm.Probe(ctx)
		out := ctlSwarmState{Accepted: accepted}
		if accepted && a.NodeID != "" {
			out.ClusterID = a.ClusterID
			// an engine it cannot read is no departure: the node is said as recorded
			if err != nil || (info.State != "inactive" && info.NodeID == a.NodeID) {
				out.NodeID = a.NodeID
			}
		}
		if out.NodeID == "" {
			out.Reason = engineReason(info, err, "")
			if out.Reason == "" && !accepted {
				out.Reason = SwarmNotAccepted
			}
		}
		return okBody(out)
	case "swarm_join":
		var c ctlSwarmJoin
		if json.Unmarshal(req.Body, &c) != nil || c.Token == "" || c.ClusterID == "" || len(c.ClusterID) > 64 || len(c.Token) > 256 {
			return problem(http.StatusBadRequest, "malformed")
		}
		host, port, err := net.SplitHostPort(c.Remote)
		if err != nil || port != swarmPort || net.ParseIP(host) == nil {
			return problem(http.StatusBadRequest, "malformed")
		}
		a, accepted := f.loadAccept(st)
		if !accepted {
			return refuse(SwarmNotAccepted)
		}
		info, err := f.Swarm.Probe(ctx)
		if r := engineReason(info, err, ""); r != "" {
			return refuse(r)
		}
		addr, err := localAddrTo(c.Remote)
		if err != nil {
			return problem(http.StatusBadGateway, "this box has no route to the cluster's manager")
		}
		jctx, jcancel := context.WithTimeout(ctx, swarmJoinWait)
		err = f.Swarm.Join(jctx, addr, c.Remote, c.Token)
		jcancel()
		if err == nil {
			info, err = f.Swarm.Probe(ctx)
			if err == nil && (info.State != "active" || info.NodeID == "") {
				err = errors.New("the box's Docker did not end up in the cluster")
			}
		}
		if err == nil {
			a.ClusterID, a.NodeID = c.ClusterID, info.NodeID
			err = saveJSON(f.swarmAcceptPath(), a) // without it, neither side could make this box leave
		}
		if err != nil {
			// this box was in no swarm before (engineReason above): leaving undoes a join cut short, and nothing
			// else; not when Docker refused because something joined it to a swarm meanwhile
			if !isInSwarm(err) {
				cctx, ccancel := context.WithTimeout(context.Background(), 15*time.Second)
				if lerr := f.Swarm.Leave(cctx, true); lerr != nil && !isNotInSwarm(lerr) {
					f.Log("fleet: cannot undo a join of the cluster cut short", redact(lerr, c.Token))
				}
				ccancel()
			}
			return problem(http.StatusBadGateway, "the box could not join the cluster: "+redact(err, c.Token).Error())
		}
		return okBody(ctlSwarmJoined{NodeID: info.NodeID})
	case "swarm_leave":
		var c ctlSwarmLeave
		if json.Unmarshal(req.Body, &c) != nil || c.ClusterID == "" {
			return problem(http.StatusBadRequest, "malformed")
		}
		a, ok := f.loadAccept(st)
		if !ok || a.ClusterID != c.ClusterID {
			return okBody(struct{}{}) // not in that cluster by the fleet: nothing to leave
		}
		if err := f.leaveOwnSwarm(st, false); err != nil {
			return problem(http.StatusBadGateway, "the box could not leave the cluster: "+err.Error())
		}
		return okBody(struct{}{})
	}
	return problem(http.StatusBadRequest, "unknown order")
}

// isInSwarm is the engine's refusal to join while it is in a swarm already.
func isInSwarm(err error) bool {
	var ee *engineError
	return errors.As(err, &ee) && strings.Contains(strings.ToLower(ee.Message), "already part of a swarm")
}

// isNotInSwarm is the engine's refusal to leave a swarm it is not in.
func isNotInSwarm(err error) bool {
	var ee *engineError
	return errors.As(err, &ee) && ee.Status == http.StatusServiceUnavailable
}

// localAddrTo is the address this box reaches remote from: the fleet's private
// address when the manager is on that network, the box's LAN address when it is
// on the LAN. Nothing is sent: a UDP socket only picks its route.
var localAddrTo = func(remote string) (string, error) {
	c, err := net.Dial("udp", remote)
	if err != nil {
		return "", err
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).IP.String(), nil
}
