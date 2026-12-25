package fleet

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeCluster is one swarm the fake engines of a test share: a member's Join
// adds the node the master's engine then lists.
type fakeCluster struct {
	mu        sync.Mutex
	id        string
	token     string
	rotations int
	seq       int
	nodes     map[string]*EngineNode
	joins     []fakeJoin
	joinErr   func(token string) error // a join that fails, with an error that may quote the token
	rotateErr error
	mtu       []string
}

type fakeJoin struct{ addr, remote, token string }

func newCluster() *fakeCluster { return &fakeCluster{nodes: map[string]*EngineNode{}} }

func (c *fakeCluster) rotated() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.rotations
}

func (c *fakeCluster) node(id string) EngineNode {
	c.mu.Lock()
	defer c.mu.Unlock()
	if n := c.nodes[id]; n != nil {
		return *n
	}
	return EngineNode{}
}

// fakeEngine is one box's Docker.
type fakeEngine struct {
	c        *fakeCluster
	mu       sync.Mutex
	info     EngineInfo
	noDocker bool
	tokenErr error // WorkerToken fails
	initLost error // Init makes the swarm, then answers this error
	probeErr error // Probe fails with this
	leaveErr error // Leave fails
	hostname string
	engine   string // the Docker Engine version its node reports
	leaves   int
}

func newEngine(c *fakeCluster, hostname string) *fakeEngine {
	return &fakeEngine{c: c, hostname: hostname, info: EngineInfo{State: "inactive", Arch: "aarch64"}}
}

func (e *fakeEngine) Probe(context.Context) (EngineInfo, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.noDocker {
		return EngineInfo{}, ErrNoDocker
	}
	if e.probeErr != nil {
		return EngineInfo{}, e.probeErr
	}
	i := e.info
	if i.Manager {
		i.ClusterID = e.c.id
	}
	return i, nil
}

func (e *fakeEngine) addNode(role string) string {
	e.c.mu.Lock()
	e.c.seq++
	id := fmt.Sprintf("node%d", e.c.seq)
	e.c.nodes[id] = &EngineNode{ID: id, Hostname: e.hostname, Arch: e.info.Arch, Engine: e.engine, State: "ready", Spec: NodeSpec{Role: role, Availability: "active", Labels: map[string]string{}}}
	e.c.mu.Unlock()
	e.info.State, e.info.NodeID, e.info.Manager = "active", id, role == "manager"
	return id
}

func (e *fakeEngine) Init(_ context.Context, addr string) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.c.mu.Lock()
	e.c.id, e.c.token = "cluster-1", "SWMTKN-1-first"
	e.c.mu.Unlock()
	id := e.addNode("manager")
	if e.initLost != nil {
		return "", e.initLost
	}
	return id, nil
}

func (e *fakeEngine) WorkerToken(context.Context) (string, string, error) {
	e.mu.Lock()
	terr := e.tokenErr
	e.mu.Unlock()
	if terr != nil {
		return "", "", terr
	}
	e.c.mu.Lock()
	defer e.c.mu.Unlock()
	return e.c.id, e.c.token, nil
}

func (e *fakeEngine) RotateTokens(context.Context) error {
	e.c.mu.Lock()
	defer e.c.mu.Unlock()
	if e.c.rotateErr != nil {
		return e.c.rotateErr
	}
	e.c.rotations++
	e.c.token = fmt.Sprintf("SWMTKN-1-rotated%d", e.c.rotations)
	return nil
}

func (e *fakeEngine) Join(_ context.Context, addr, remote, token string) error {
	e.c.mu.Lock()
	e.c.joins = append(e.c.joins, fakeJoin{addr, remote, token})
	good, fail := token == e.c.token, e.c.joinErr
	e.c.mu.Unlock()
	if fail != nil {
		return fail(token)
	}
	if !good {
		return &engineError{Status: 400, Message: "invalid join token"}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.addNode("worker")
	return nil
}

func (e *fakeEngine) Leave(_ context.Context, force bool) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.leaveErr != nil {
		return e.leaveErr
	}
	if e.info.State == "inactive" {
		return &engineError{Status: 503, Message: "This node is not part of a swarm"}
	}
	e.c.mu.Lock()
	if n := e.c.nodes[e.info.NodeID]; n != nil {
		n.State = "down"
	}
	e.c.mu.Unlock()
	e.info.State, e.info.NodeID, e.info.Manager = "inactive", "", false
	e.leaves++
	return nil
}

func (e *fakeEngine) left() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.leaves
}

func (e *fakeEngine) Nodes(context.Context) ([]EngineNode, error) {
	e.c.mu.Lock()
	defer e.c.mu.Unlock()
	var out []EngineNode
	for _, n := range e.c.nodes {
		out = append(out, *n)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (e *fakeEngine) UpdateNode(_ context.Context, id string, change func(*NodeSpec)) error {
	e.c.mu.Lock()
	defer e.c.mu.Unlock()
	n := e.c.nodes[id]
	if n == nil {
		return &engineError{Status: 404, Message: "node not found"}
	}
	labels := map[string]string{}
	for k, v := range n.Spec.Labels {
		labels[k] = v
	}
	n.Spec.Labels = labels
	change(&n.Spec)
	return nil
}

func (e *fakeEngine) RemoveNode(_ context.Context, id string) error {
	e.c.mu.Lock()
	defer e.c.mu.Unlock()
	delete(e.c.nodes, id)
	return nil
}

func (e *fakeEngine) RecreateIngress(_ context.Context, mtu string) error {
	e.c.mu.Lock()
	defer e.c.mu.Unlock()
	e.c.mtu = append(e.c.mtu, mtu)
	return nil
}

// logs records every line a Fleet logs.
type logs struct {
	mu    sync.Mutex
	lines []string
}

func (l *logs) log(msg string, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err != nil {
		msg += ": " + err.Error()
	}
	l.lines = append(l.lines, msg)
}

func (l *logs) all() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

// swarmLab is a master and its members, each with its own Docker on one cluster.
type swarmLab struct {
	t       *testing.T
	c       *fakeCluster
	master  *Fleet
	srv     *httptest.Server
	engine  *fakeEngine
	logs    *logs
	members map[string]*Fleet
	engines map[string]*fakeEngine
	codes   map[string]Code
}

// newSwarmLab is newMasterHook with the engine and the clocks set before any goroutine starts.
func newSwarmLab(t *testing.T) *swarmLab {
	t.Helper()
	shortWaits(t)
	old := localAddrTo
	localAddrTo = func(remote string) (string, error) { return "100.64.0.9", nil }
	t.Cleanup(func() { localAddrTo = old })
	l := &swarmLab{t: t, c: newCluster(), logs: &logs{}, members: map[string]*Fleet{}, engines: map[string]*fakeEngine{}, codes: map[string]Code{}}
	f := New(t.TempDir())
	leaf, _ := makeCert(t, "localhost", false, nil, nil)
	certFile := filepath.Join(t.TempDir(), "gateway.crt")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leaf.Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	f.Gateway = func() (GatewayInfo, error) {
		return GatewayInfo{Public: mustURL(t, "http://127.0.0.1:80"), HTTPS: mustURL(t, "https://127.0.0.1:443"), CertFile: certFile}, nil
	}
	l.engine = newEngine(l.c, "master")
	l.engine.info.Arch = "x86_64"
	f.Swarm = l.engine
	f.Log = l.logs.log
	f.LocalAddrs = func() ([]net.Addr, error) {
		return []net.Addr{&net.IPNet{IP: net.ParseIP("192.168.1.10"), Mask: net.CIDRMask(24, 32)}}, nil
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/fleet/tunnel", tunnelHandler(t, f, func() {}))
	l.srv = httptest.NewServer(mux)
	t.Cleanup(l.srv.Close)
	if err := f.EnableMaster(l.srv.URL); err != nil {
		t.Fatal(err)
	}
	l.master = f
	return l
}

// add joins a member box with its own Docker, its loop running.
func (l *swarmLab) add(name string, change func(*fakeEngine)) *Fleet {
	t := l.t
	t.Helper()
	e := newEngine(l.c, name)
	if change != nil {
		change(e)
	}
	f := New(t.TempDir())
	f.Swarm, f.Log = e, l.logs.log
	f.Gateway = func() (GatewayInfo, error) { return GatewayInfo{Public: mustURL(t, "http://127.0.0.1:1")}, nil }
	f.Hostname = func() (string, error) { return name, nil }
	f.backupFirst, f.backupEvery, f.backupSettle = time.Hour, time.Hour, time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { f.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	code := addBox(t, l.master, name)
	if err := f.Join(code.String()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, name+" online", func() bool { return online(l.master, code.BoxID)() && l.hasCap(code.BoxID) })
	l.members[name], l.engines[name], l.codes[name] = f, e, code
	return f
}

func (l *swarmLab) hasCap(id string) bool {
	st, _ := l.master.MasterStatus()
	for _, b := range st.Boxes {
		if b.ID == id {
			return slices.Contains(b.Caps, CapSwarm)
		}
	}
	return false
}

func (l *swarmLab) id(name string) string { return l.codes[name].BoxID }

func (l *swarmLab) on() {
	l.t.Helper()
	if err := l.master.EnableSwarm("192.168.1.10"); err != nil {
		l.t.Fatal(err)
	}
}

func (l *swarmLab) accept(name string) {
	l.t.Helper()
	if _, err := l.members[name].AcceptSwarm(); err != nil {
		l.t.Fatal(err)
	}
}

func (l *swarmLab) box(name string) SwarmBoxView {
	l.t.Helper()
	v, err := l.master.SwarmStatus()
	if err != nil {
		l.t.Fatal(err)
	}
	for _, b := range v.Boxes {
		if b.ID == l.id(name) {
			return b
		}
	}
	l.t.Fatalf("no box %s in the state", name)
	return SwarmBoxView{}
}

func (l *swarmLab) kinds() []string {
	entries, _, _ := l.master.Journal(0, 200, "")
	var out []string
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		if strings.HasPrefix(e.Kind, "swarm_") {
			out = append(out, e.Kind+":"+e.Result)
		}
	}
	return out
}

func reasonOf(err error) string {
	var r *SwarmRefusal
	if errors.As(err, &r) {
		return r.Reason
	}
	return ""
}

func TestKnownCapsKeepsSwarm(t *testing.T) {
	got := knownCaps([]string{"swarm", "handover", "swarm", "future"})
	if !slices.Equal(got, []string{CapSwarm, CapHandover}) {
		t.Fatalf("caps %v", got)
	}
}

func TestAnOldCoreCannotJoin(t *testing.T) {
	l := newSwarmLab(t)
	l.on()
	code := addBox(t, l.master, "old")
	fakeMember(t, l.srv, code, okJSON) // its hello says no caps
	waitFor(t, "online", online(l.master, code.BoxID))
	if err := l.master.SwarmJoin(code.BoxID); reasonOf(err) != SwarmOldCore {
		t.Fatalf("join of an old core: %v", err)
	}
	v, _ := l.master.SwarmStatus()
	for _, b := range v.Boxes {
		if b.ID == code.BoxID && b.Reason != SwarmOldCore {
			t.Fatalf("reason %q", b.Reason)
		}
	}
}

func TestAJoinNeedsTheAcceptanceOnTheBoxAndRotatesTheToken(t *testing.T) {
	l := newSwarmLab(t)
	l.add("nas", nil)
	l.on()
	if b := l.box("nas"); b.Reason != SwarmNotAccepted || b.Accepted {
		t.Fatalf("before acceptance: %+v", b)
	}
	err := l.master.SwarmJoin(l.id("nas"))
	if reasonOf(err) != SwarmNotAccepted {
		t.Fatalf("join without acceptance: %v", err)
	}
	if l.c.rotated() != 1 {
		t.Fatalf("a refused join must rotate the token too: %d rotations", l.c.rotated())
	}
	if len(l.c.joins) != 0 {
		t.Fatal("the box's Docker was asked to join without acceptance")
	}
	if k := l.kinds(); !slices.Equal(k, []string{"swarm_on:", "swarm_join:not_accepted"}) {
		t.Fatalf("journal %v", k)
	}
}

func TestAnAcceptedBoxJoinsWithItsLabelsAndTheTokenIsSpent(t *testing.T) {
	l := newSwarmLab(t)
	l.add("nas", nil)
	l.on()
	l.accept("nas")
	if b := l.box("nas"); !b.Accepted || b.Reason != "" || b.Node != nil {
		t.Fatalf("accepted, not joined: %+v", b)
	}
	if err := l.master.SwarmJoin(l.id("nas")); err != nil {
		t.Fatal(err)
	}
	j := l.c.joins[0]
	if j.token != "SWMTKN-1-first" || j.remote != "192.168.1.10:2377" || j.addr != "100.64.0.9" {
		t.Fatalf("join %+v", j)
	}
	if l.c.rotated() != 1 {
		t.Fatalf("%d rotations after a join", l.c.rotated())
	}
	// spent: the token it was given no longer joins anything
	other := newEngine(l.c, "thief")
	if err := other.Join(context.Background(), "100.64.0.66", j.remote, j.token); err == nil {
		t.Fatal("the spent token still joins")
	}
	b := l.box("nas")
	if b.Node == nil || b.Node.Role != "worker" || b.Node.State != "ready" || b.Node.Availability != "active" {
		t.Fatalf("node %+v", b.Node)
	}
	if b.Node.System[LabelBoxID] != l.id("nas") || b.Node.System[LabelBoxName] != "nas" || b.Node.System[LabelArch] != "arm64" {
		t.Fatalf("our labels %v", b.Node.System)
	}
	// nothing of the token on the member's disk, in the journal, in a log
	data, err := os.ReadFile(l.members["nas"].swarmAcceptPath())
	if err != nil || strings.Contains(string(data), "SWMTKN") || !strings.Contains(string(data), b.Node.ID) {
		t.Fatalf("swarm-accept.json %s (%v)", data, err)
	}
	journal, _ := os.ReadFile(l.master.journalPath())
	if strings.Contains(string(journal), "SWMTKN") || strings.Contains(l.logs.all(), "SWMTKN") {
		t.Fatal("the token reached the journal or a log")
	}
	if err := l.master.SwarmJoin(l.id("nas")); err == nil {
		t.Fatal("a second join of the same box")
	}
}

func TestARotationThatFailsIsOwedToTheNextJoin(t *testing.T) {
	l := newSwarmLab(t)
	l.add("nas", nil)
	l.add("pi", nil)
	l.on()
	l.accept("nas")
	l.accept("pi")
	l.c.mu.Lock()
	l.c.rotateErr = errors.New("raft is busy")
	l.c.mu.Unlock()
	if err := l.master.SwarmJoin(l.id("nas")); err == nil {
		t.Fatal("a join whose token stays good says nothing")
	}
	l.c.mu.Lock()
	l.c.rotateErr = nil
	l.c.mu.Unlock()
	if err := l.master.SwarmJoin(l.id("pi")); err != nil {
		t.Fatal(err)
	}
	// the owed rotation came first: pi was not given the token nas was given
	if j := l.c.joins; len(j) != 2 || j[1].token == j[0].token || l.c.rotated() != 2 {
		t.Fatalf("joins %+v, %d rotations", j, l.c.rotated())
	}
}

func TestAFailedJoinNeverTellsTheToken(t *testing.T) {
	l := newSwarmLab(t)
	l.add("nas", nil)
	l.on()
	l.accept("nas")
	l.c.mu.Lock()
	l.c.joinErr = func(token string) error { return errors.New("dial 192.168.1.10:2377 with " + token + ": i/o timeout") }
	l.c.mu.Unlock()
	err := l.master.SwarmJoin(l.id("nas"))
	if err == nil || strings.Contains(err.Error(), "SWMTKN") {
		t.Fatalf("error %v", err)
	}
	journal, _ := os.ReadFile(l.master.journalPath())
	if strings.Contains(string(journal), "SWMTKN") || strings.Contains(l.logs.all(), "SWMTKN") {
		t.Fatalf("the token was told: %s\n%s", journal, l.logs.all())
	}
	if l.c.rotated() != 1 {
		t.Fatal("no rotation after a failed join")
	}
	if b := l.box("nas"); b.Node != nil {
		t.Fatal("a node after a failed join")
	}
}

func TestBoxesThatCannotBeNodesSayWhy(t *testing.T) {
	l := newSwarmLab(t)
	l.add("pod", func(e *fakeEngine) { e.info = EngineInfo{Podman: true} })
	l.add("bare", func(e *fakeEngine) { e.noDocker = true })
	l.add("rack", func(e *fakeEngine) { e.info.State, e.info.NodeID = "active", "theirs" })
	l.on()
	for name, want := range map[string]string{"pod": SwarmPodman, "bare": SwarmNoDocker, "rack": SwarmOtherSwarm} {
		if b := l.box(name); b.Reason != want {
			t.Errorf("%s: reason %q, want %q", name, b.Reason, want)
		}
		if _, err := l.members[name].AcceptSwarm(); reasonOf(err) != want {
			t.Errorf("%s: accept %v", name, err)
		}
	}
	// accepted before its Docker changed: the join is still refused, and its swarm untouched
	l.engines["rack"].mu.Lock()
	l.engines["rack"].info.State = "inactive"
	l.engines["rack"].mu.Unlock()
	l.accept("rack")
	l.engines["rack"].mu.Lock()
	l.engines["rack"].info.State = "active"
	l.engines["rack"].mu.Unlock()
	if err := l.master.SwarmJoin(l.id("rack")); reasonOf(err) != SwarmOtherSwarm {
		t.Fatalf("join into another swarm: %v", err)
	}
	if l.engines["rack"].left() != 0 {
		t.Fatal("a swarm the fleet did not make was left")
	}
}

func TestTheMasterChecksWhereItRunsTheCluster(t *testing.T) {
	l := newSwarmLab(t)
	if err := l.master.EnableSwarm(""); err == nil {
		t.Fatal("no private network and no address")
	}
	if err := l.master.EnableSwarm("10.9.9.9"); err == nil {
		t.Fatal("an address that is not this box's")
	}
	if err := l.master.EnableSwarm("127.0.0.1"); err == nil {
		t.Fatal("loopback")
	}
	l.on()
	if len(l.c.mtu) != 0 {
		t.Fatal("the LAN's ingress was recreated at the private network's MTU")
	}
	if err := l.master.EnableSwarm("192.168.1.10"); err == nil {
		t.Fatal("on twice")
	}
	v, _ := l.master.SwarmStatus()
	if !v.On || v.Mode != "local" || v.Addr != "192.168.1.10" || len(v.Boxes) != 1 || v.Boxes[0].Node == nil || v.Boxes[0].Node.Role != "manager" {
		t.Fatalf("state %+v", v)
	}
	if v.Boxes[0].Node.System[LabelArch] != "amd64" {
		t.Fatalf("master's labels %v", v.Boxes[0].Node.System)
	}
	if err := l.master.DisableMaster(); !errors.Is(err, ErrSwarmOn) {
		t.Fatalf("the fleet turned off under its cluster: %v", err)
	}
	if err := l.master.Handover("x"); !errors.Is(err, ErrSwarmOn) {
		t.Fatalf("a handover with the cluster on: %v", err)
	}
}

func TestOnTheFleetsNetworkTheIngressGetsItsMTU(t *testing.T) {
	l := newSwarmLab(t)
	l.master.mu.Lock()
	st, _ := l.master.master()
	st.NetAddr = "100.64.0.1"
	if err := l.master.saveMaster(st); err != nil {
		t.Fatal(err)
	}
	l.master.mu.Unlock()
	if err := l.master.EnableSwarm(""); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(l.c.mtu, []string{"1280"}) {
		t.Fatalf("ingress MTU %v", l.c.mtu)
	}
	if v, _ := l.master.SwarmStatus(); v.Mode != "fleet" || v.Addr != "100.64.0.1" {
		t.Fatalf("state %+v", v)
	}
}

func TestAPodmanMasterIsRefused(t *testing.T) {
	l := newSwarmLab(t)
	l.engine.info = EngineInfo{Podman: true}
	if err := l.master.EnableSwarm("192.168.1.10"); reasonOf(err) != SwarmPodman {
		t.Fatalf("on with Podman: %v", err)
	}
	if v, _ := l.master.SwarmStatus(); v.On || v.Reason != SwarmPodman {
		t.Fatalf("state %+v", v)
	}
}

func TestFreeLabels(t *testing.T) {
	for _, bad := range []map[string]string{{"recasaos.box.id": "x"}, {"Upper": "x"}, {"a b": "x"}, {"ok": "line\nbreak"}, {"": "x"}} {
		if validLabels(bad) == nil {
			t.Errorf("%v accepted", bad)
		}
	}
	many := map[string]string{}
	for i := 0; i <= maxFreeLabels; i++ {
		many[fmt.Sprintf("l%d", i)] = "v"
	}
	if validLabels(many) == nil {
		t.Error("33 labels accepted")
	}
	l := newSwarmLab(t)
	l.add("nas", nil)
	l.on()
	l.accept("nas")
	if err := l.master.SwarmJoin(l.id("nas")); err != nil {
		t.Fatal(err)
	}
	if err := l.master.SwarmLabels(l.id("nas"), map[string]string{"site": "home", "disk": "ssd"}); err != nil {
		t.Fatal(err)
	}
	if err := l.master.SwarmLabels(l.id("nas"), map[string]string{"site": "office"}); err != nil {
		t.Fatal(err)
	}
	b := l.box("nas")
	if len(b.Node.Labels) != 1 || b.Node.Labels["site"] != "office" || b.Node.System[LabelBoxID] != l.id("nas") {
		t.Fatalf("labels %v, ours %v", b.Node.Labels, b.Node.System)
	}
}

func TestManagersAreTheMasterAloneOrThree(t *testing.T) {
	l := newSwarmLab(t)
	for _, n := range []string{"a", "b", "c"} {
		l.add(n, nil)
	}
	l.on()
	for _, n := range []string{"a", "b", "c"} {
		l.accept(n)
		if err := l.master.SwarmJoin(l.id(n)); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.master.SwarmManagers([]string{l.id("a")}); err == nil {
		t.Fatal("two managers")
	}
	if err := l.master.SwarmManagers([]string{l.id("a"), l.id("a")}); err == nil {
		t.Fatal("the same box twice")
	}
	if err := l.master.SwarmManagers([]string{l.id("a"), l.id("b")}); err != nil {
		t.Fatal(err)
	}
	if l.box("a").Node.Role != "manager" || l.box("b").Node.Role != "manager" || l.box("c").Node.Role != "worker" {
		t.Fatal("roles after promotion")
	}
	if err := l.master.SwarmManagers(nil); err != nil {
		t.Fatal(err)
	}
	if l.box("a").Node.Role != "worker" || l.box("b").Node.Role != "worker" {
		t.Fatal("roles after demotion")
	}
}

func TestABoxLeavesFromItselfAndTheMasterSeesIt(t *testing.T) {
	l := newSwarmLab(t)
	l.add("nas", nil)
	l.on()
	l.accept("nas")
	if err := l.master.SwarmJoin(l.id("nas")); err != nil {
		t.Fatal(err)
	}
	node := l.box("nas").Node.ID
	if err := l.members["nas"].LeaveSwarm(false); err != nil {
		t.Fatal(err)
	}
	if l.engines["nas"].left() != 1 {
		t.Fatal("the box's Docker did not leave")
	}
	if ms, _ := l.members["nas"].MemberSwarmStatus(); ms.Accepted || ms.Joined {
		t.Fatalf("after leaving: %+v", ms)
	}
	// its tunnel came back: the master drops the node
	waitFor(t, "node dropped", func() bool { return slices.Contains(l.kinds(), "swarm_left:") })
	if l.c.node(node).ID != "" {
		t.Fatal("the node is still listed")
	}
	if b := l.box("nas"); b.Node != nil || b.Reason != SwarmNotAccepted {
		t.Fatalf("after: %+v", b)
	}
}

func TestABoxRemovedWhileAwayLeavesWhenItComesBack(t *testing.T) {
	l := newSwarmLab(t)
	l.add("nas", nil)
	l.on()
	l.accept("nas")
	if err := l.master.SwarmJoin(l.id("nas")); err != nil {
		t.Fatal(err)
	}
	back := l.away("nas")
	if err := l.master.SwarmRemove(l.id("nas")); err != nil {
		t.Fatal(err)
	}
	if l.engines["nas"].left() != 0 {
		t.Fatal("a box away was reached")
	}
	back()
	if l.engines["nas"].left() != 1 || !slices.Contains(l.kinds(), "swarm_told_leave:") {
		t.Fatalf("the box back was not told: %v", l.kinds())
	}
}

// away hides a box's tunnel from the master, as if it were offline; the func
// returned brings it back and runs what an attach runs for the cluster.
func (l *swarmLab) away(name string) func() {
	id := l.id(name)
	l.master.mu.Lock()
	t := l.master.tunnels[id]
	delete(l.master.tunnels, id)
	l.master.mu.Unlock()
	return func() {
		l.master.mu.Lock()
		l.master.tunnels[id] = t
		l.master.mu.Unlock()
		l.master.reconcileSwarm(id)
	}
}

func TestTurningOffTellsTheBoxesOnlineAndLaterTheOthers(t *testing.T) {
	l := newSwarmLab(t)
	l.add("a", nil)
	l.add("b", nil)
	l.on()
	for _, n := range []string{"a", "b"} {
		l.accept(n)
		if err := l.master.SwarmJoin(l.id(n)); err != nil {
			t.Fatal(err)
		}
	}
	back := l.away("b")
	if err := l.master.DisableSwarm(false); err != nil {
		t.Fatal(err)
	}
	if l.engines["a"].left() != 1 || l.engine.left() != 1 || l.master.SwarmOn() || l.engines["b"].left() != 0 {
		t.Fatal("a box online or the master did not leave")
	}
	back()
	if l.engines["b"].left() != 1 {
		t.Fatal("b not told on its return")
	}
	if ms, _ := l.members["b"].MemberSwarmStatus(); ms.Accepted {
		t.Fatal("b still accepts after leaving")
	}
	if err := l.master.DisableMaster(); err != nil {
		t.Fatalf("the fleet off once the cluster is: %v", err)
	}
}

func TestLeavingTheFleetLeavesTheCluster(t *testing.T) {
	l := newSwarmLab(t)
	nas := l.add("nas", nil)
	l.on()
	l.accept("nas")
	if err := l.master.SwarmJoin(l.id("nas")); err != nil {
		t.Fatal(err)
	}
	if err := nas.Leave(); err != nil {
		t.Fatal(err)
	}
	if l.engines["nas"].left() != 1 {
		t.Fatal("a box out of the fleet stayed in its cluster")
	}
	if _, err := os.Stat(nas.swarmAcceptPath()); !os.IsNotExist(err) {
		t.Fatal("the acceptance outlived the fleet")
	}
}

func TestRemovingABoxFromTheFleetTakesItsNode(t *testing.T) {
	l := newSwarmLab(t)
	l.add("nas", nil)
	l.on()
	l.accept("nas")
	if err := l.master.SwarmJoin(l.id("nas")); err != nil {
		t.Fatal(err)
	}
	node := l.box("nas").Node.ID
	if err := l.master.RemoveBox(l.id("nas")); err != nil {
		t.Fatal(err)
	}
	if l.c.node(node).ID != "" || l.engines["nas"].left() != 1 {
		t.Fatal("the removed box is still a node")
	}
}

func TestTheAcceptanceIsForOneMaster(t *testing.T) {
	f := New(t.TempDir())
	st := MemberState{BoxID: "b1", FleetID: "f1", MasterCertSHA256: "aa"}
	if err := saveJSON(f.swarmAcceptPath(), swarmAccept{BoxID: "b1", FleetID: "f1", MasterCert: "aa"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.loadAccept(st); !ok {
		t.Fatal("its own master")
	}
	for _, other := range []MemberState{{BoxID: "b2", FleetID: "f1", MasterCertSHA256: "aa"}, {BoxID: "b1", FleetID: "f2", MasterCertSHA256: "aa"}, {BoxID: "b1", FleetID: "f1", MasterCertSHA256: "bb"}} {
		if _, ok := f.loadAccept(other); ok {
			t.Errorf("an acceptance for %+v", other)
		}
	}
}

func TestTheMasterCannotAcceptInTheBoxsPlace(t *testing.T) {
	for _, route := range []string{"/v1/fleet/member/swarm", "/v1/fleet/swarm", "/v1/fleet/member"} {
		for _, m := range []string{"GET", "PUT", "POST", "DELETE"} {
			if _, ok := Allowed(m, route); ok {
				t.Errorf("%s %s is relayed", m, route)
			}
		}
	}
	// the master's own tunnel takes no cluster order
	l := newSwarmLab(t)
	if _, _, err := l.master.AddBox("this box", "", true); err != nil {
		t.Fatal(err)
	}
	self, _ := l.master.loadMember()
	res := l.master.obeySwarm(self, frame{Op: "swarm_join"})
	if res.Status != http.StatusForbidden {
		t.Fatalf("self tunnel: %d", res.Status)
	}
}

func TestAJoinOrderIsChecked(t *testing.T) {
	f := New(t.TempDir())
	f.Swarm = newEngine(newCluster(), "x")
	st := MemberState{MasterURL: "https://100.64.0.1", BoxID: "b1"}
	if err := f.saveMember(st); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{`{}`, `{"cluster_id":"c","token":"t","remote":"example.com:2377"}`, `{"cluster_id":"c","token":"t","remote":"10.0.0.1:22"}`, `nope`} {
		if res := f.obeySwarm(st, frame{Op: "swarm_join", Body: []byte(body)}); res.Status != http.StatusBadRequest {
			t.Errorf("%s: %d", body, res.Status)
		}
	}
	res := f.obeySwarm(st, frame{Op: "swarm_join", Body: []byte(`{"cluster_id":"c","token":"t","remote":"10.0.0.1:2377"}`)})
	if res.Status != http.StatusConflict || !strings.Contains(string(res.Body), SwarmNotAccepted) {
		t.Fatalf("not accepted: %d %s", res.Status, res.Body)
	}
}

func (e *fakeEngine) state() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.info.State
}

func (e *fakeEngine) set(change func(*fakeEngine)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	change(e)
}

func TestAStoppedDockerKeepsTheClusterOnBothSides(t *testing.T) {
	l := newSwarmLab(t)
	l.add("nas", nil)
	l.on()
	l.accept("nas")
	if err := l.master.SwarmJoin(l.id("nas")); err != nil {
		t.Fatal(err)
	}
	// the box's socket is gone (Docker stopped): the box is still a node for all it knows
	nas := l.engines["nas"]
	nas.set(func(e *fakeEngine) { e.noDocker = true })
	if err := l.members["nas"].LeaveSwarm(false); !errors.Is(err, ErrNoDocker) {
		t.Fatalf("a leave without Docker: %v", err)
	}
	if _, err := os.Stat(l.members["nas"].swarmAcceptPath()); err != nil {
		t.Fatal("the acceptance went with a Docker that was only stopped")
	}
	waitFor(t, "nas back online", online(l.master, l.id("nas")))
	nas.set(func(e *fakeEngine) { e.noDocker = false })
	if err := l.members["nas"].LeaveSwarm(false); err != nil {
		t.Fatal(err)
	}
	if nas.state() != "inactive" {
		t.Fatal("Docker came back and the box is still a node")
	}
	// the same on the master
	l.engine.set(func(e *fakeEngine) { e.noDocker = true })
	if err := l.master.DisableSwarm(false); !errors.Is(err, ErrNoDocker) || !l.master.SwarmOn() {
		t.Fatalf("turning off without Docker: %v, on %v", err, l.master.SwarmOn())
	}
	l.engine.set(func(e *fakeEngine) { e.noDocker = false })
	if err := l.master.DisableSwarm(false); err != nil || l.master.SwarmOn() || l.engine.state() != "inactive" {
		t.Fatalf("turning off with Docker back: %v, on %v, %s", err, l.master.SwarmOn(), l.engine.state())
	}
}

func TestAClusterMadeAndNotUndoneIsStillOursToTurnOff(t *testing.T) {
	l := newSwarmLab(t)
	l.engine.set(func(e *fakeEngine) { e.tokenErr, e.leaveErr = errors.New("busy"), errors.New("busy") })
	if err := l.master.EnableSwarm("192.168.1.10"); err == nil {
		t.Fatal("an enable that failed says nothing")
	}
	if !l.master.SwarmOn() {
		t.Fatal("a cluster left behind is forgotten: off could not finish it")
	}
	l.engine.set(func(e *fakeEngine) { e.tokenErr, e.leaveErr = nil, nil })
	if err := l.master.DisableSwarm(false); err != nil || l.master.SwarmOn() || l.engine.state() != "inactive" {
		t.Fatalf("off after a failed undo: %v, on %v, %s", err, l.master.SwarmOn(), l.engine.state())
	}
	// undone at once: nothing is left on disk of a master that never ran a cluster
	l2 := newSwarmLab(t)
	l2.engine.set(func(e *fakeEngine) { e.tokenErr = errors.New("busy") })
	if err := l2.master.EnableSwarm("192.168.1.10"); err == nil || l2.master.SwarmOn() || l2.engine.state() != "inactive" {
		t.Fatalf("an undone enable: %v, on %v, %s", err, l2.master.SwarmOn(), l2.engine.state())
	}
	if _, err := os.Stat(l2.master.swarmPath()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("swarm.json after an undone enable: %v", err)
	}
}

func TestNoTokenLeavesBeforeItsRotationIsOwedOnDisk(t *testing.T) {
	l := newSwarmLab(t)
	l.add("nas", nil)
	l.on()
	l.accept("nas")
	l.master.cut = func(what string) error {
		if what == "swarm.json" {
			return errors.New("disk full")
		}
		return nil
	}
	if err := l.master.SwarmJoin(l.id("nas")); err == nil {
		t.Fatal("a join whose owed rotation cannot be recorded")
	}
	l.c.mu.Lock()
	joins := len(l.c.joins)
	l.c.mu.Unlock()
	if joins != 0 {
		t.Fatal("the token left while its rotation was not recorded")
	}
	l.master.cut = nil
	if err := l.master.SwarmJoin(l.id("nas")); err != nil {
		t.Fatal(err)
	}
	if rec, _ := l.master.loadSwarm(); rec.RotateOwed {
		t.Fatal("still owed after a join whose rotation went through")
	}
}

func TestForgettingTheClusterWhenDockerIsGoneForGood(t *testing.T) {
	l := newSwarmLab(t)
	l.add("nas", nil)
	l.on()
	l.accept("nas")
	if err := l.master.SwarmJoin(l.id("nas")); err != nil {
		t.Fatal(err)
	}
	if err := l.master.DisableSwarm(true); !errors.Is(err, ErrDockerAnswers) || !l.master.SwarmOn() {
		t.Fatalf("a forget while Docker answers: %v, on %v", err, l.master.SwarmOn())
	}
	l.engine.set(func(e *fakeEngine) { e.noDocker = true })
	if err := l.master.DisableSwarm(false); !errors.Is(err, ErrNoDocker) {
		t.Fatalf("off without Docker: %v", err)
	}
	if err := l.master.DisableSwarm(true); err != nil || l.master.SwarmOn() {
		t.Fatalf("forget without Docker: %v, on %v", err, l.master.SwarmOn())
	}
	// the box online was told all the same
	if l.engines["nas"].state() != "inactive" {
		t.Fatal("the node box was not told to leave")
	}
	waitFor(t, "the forget journaled apart from an off", func() bool {
		entries, _, _ := l.master.Journal(0, 200, "")
		return slices.ContainsFunc(entries, func(e JournalEntry) bool {
			return e.Kind == KindSwarmOff && strings.HasPrefix(e.Text, "forgotten")
		})
	})
	// the fleet can now be changed again
	if err := l.master.Handover(l.id("nas")); errors.Is(err, ErrSwarmOn) {
		t.Fatal("a handover is still refused after the forget")
	}
}

func TestABoxForgetsTheClusterWhenItsDockerIsGoneForGood(t *testing.T) {
	l := newSwarmLab(t)
	l.add("nas", nil)
	l.on()
	l.accept("nas")
	if err := l.master.SwarmJoin(l.id("nas")); err != nil {
		t.Fatal(err)
	}
	nas := l.members["nas"]
	if err := nas.LeaveSwarm(true); !errors.Is(err, ErrDockerAnswers) {
		t.Fatalf("a forget while Docker answers: %v", err)
	}
	l.engines["nas"].set(func(e *fakeEngine) { e.noDocker = true })
	if err := nas.LeaveSwarm(true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(nas.swarmAcceptPath()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the acceptance after a forget: %v", err)
	}
}

func TestAnInitWhoseAnswerIsLostIsStillOurs(t *testing.T) {
	// undone at once when it can be
	l := newSwarmLab(t)
	l.engine.set(func(e *fakeEngine) { e.initLost = ErrTimeout })
	if err := l.master.EnableSwarm("192.168.1.10"); err == nil || l.master.SwarmOn() || l.engine.state() != "inactive" {
		t.Fatalf("a lost init: %v, on %v, %s", err, l.master.SwarmOn(), l.engine.state())
	}
	// recorded when the undo fails: off finishes it
	l2 := newSwarmLab(t)
	l2.engine.set(func(e *fakeEngine) { e.initLost, e.leaveErr = ErrTimeout, errors.New("busy") })
	if err := l2.master.EnableSwarm("192.168.1.10"); err == nil || !l2.master.SwarmOn() {
		t.Fatalf("a lost init not undone: %v, on %v", err, l2.master.SwarmOn())
	}
	l2.engine.set(func(e *fakeEngine) { e.initLost, e.leaveErr = nil, nil })
	if err := l2.master.DisableSwarm(false); err != nil || l2.master.SwarmOn() || l2.engine.state() != "inactive" {
		t.Fatalf("off after a lost init: %v, on %v, %s", err, l2.master.SwarmOn(), l2.engine.state())
	}
}

func TestAnEmptyClusterIDNeverMatchesAnotherSwarm(t *testing.T) {
	l := newSwarmLab(t)
	// a record of a cluster whose id was never read; Docker is now a worker of someone else's swarm
	if err := l.master.saveSwarm(swarmRecord{SelfNode: "node-gone", Nodes: map[string]string{}}); err != nil {
		t.Fatal(err)
	}
	l.engine.set(func(e *fakeEngine) { e.info = EngineInfo{State: "active", NodeID: "theirs", Arch: "x86_64"} })
	if err := l.master.DisableSwarm(false); err != nil || l.master.SwarmOn() {
		t.Fatalf("off: %v, on %v", err, l.master.SwarmOn())
	}
	if l.engine.state() != "active" || l.engine.leaves != 0 {
		t.Fatal("this box left a swarm that is not the fleet's")
	}
}

func TestAForgetIsOnlyForADockerNothingAnswersOn(t *testing.T) {
	l := newSwarmLab(t)
	l.add("nas", nil)
	l.on()
	l.accept("nas") // accepted, not joined
	if err := l.members["nas"].LeaveSwarm(true); !errors.Is(err, ErrDockerAnswers) {
		t.Fatalf("a forget of an acceptance while Docker answers: %v", err)
	}
	for _, c := range []struct {
		err  error
		want error
	}{
		{&engineError{Status: 500, Message: "boom"}, ErrDockerAnswers}, // it answered
		{ErrTimeout, ErrTimeout}, // slow, maybe busy: asked again
		{ErrDockerDown, nil},
	} {
		l.engine.set(func(e *fakeEngine) { e.probeErr = c.err })
		err := l.master.DisableSwarm(true)
		if !errors.Is(err, c.want) || (c.want == nil && err != nil) {
			t.Fatalf("forget after %v: %v, want %v", c.err, err, c.want)
		}
	}
	if l.master.SwarmOn() {
		t.Fatal("still on after a forget with nothing on the socket")
	}
}

func TestAnInitRefusedNeverLeavesAnotherSwarm(t *testing.T) {
	l := newSwarmLab(t)
	l.engine.set(func(e *fakeEngine) {
		e.initLost = &engineError{Status: 503, Message: "This node is already part of a swarm"}
	})
	if err := l.master.EnableSwarm("192.168.1.10"); err == nil || l.master.SwarmOn() {
		t.Fatalf("a refused init: %v, on %v", err, l.master.SwarmOn())
	}
	if l.engine.state() == "inactive" || l.engine.leaves != 0 {
		t.Fatal("the swarm Docker refused for was left")
	}
}

func TestTheStateAnswersEachNodesDockerVersion(t *testing.T) {
	l := newSwarmLab(t)
	l.add("a", func(e *fakeEngine) { e.engine = "29.8.2" })
	l.add("b", nil) // Docker gave no version
	l.on()
	for _, n := range []string{"a", "b"} {
		l.accept(n)
		if err := l.master.SwarmJoin(l.id(n)); err != nil {
			t.Fatal(err)
		}
	}
	l.c.mu.Lock()
	l.c.nodes["stray"] = &EngineNode{ID: "stray", Hostname: "stray", State: "ready", Engine: "28.0.1", Spec: NodeSpec{Role: "worker", Availability: "active"}}
	l.c.mu.Unlock()
	if v := l.box("a").Node.Engine; v != "29.8.2" {
		t.Fatalf("box a engine %q", v)
	}
	if v := l.box("b").Node.Engine; v != "" {
		t.Fatalf("box b engine %q, want none", v)
	}
	v, err := l.master.SwarmStatus()
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Others) != 1 || v.Others[0].Engine != "28.0.1" {
		t.Fatalf("others %+v", v.Others)
	}
	raw, _ := json.Marshal(v.Others[0])
	if !strings.Contains(string(raw), `"engine":"28.0.1"`) {
		t.Fatalf("json %s", raw)
	}
}
