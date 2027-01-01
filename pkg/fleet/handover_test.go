package fleet

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// A lab of boxes over one fake relay. Each box serves its tunnel over TLS with
// its own certificate, on a loopback port the lab maps its private-network
// address to (100.64.0.x:443), and its own gateway (127.0.0.1:443) to: no
// address a box follows is a loopback one, as on a real fleet.
type lab struct {
	t     *testing.T
	relay *fakeRelay
	mu    sync.Mutex
	ports map[string]string // "ip:443" -> the listener of the box at ip
	boxes map[string]*labBox
	// the cut: the k-th handover write of any box fails, and that run of the box writes nothing more (a crash)
	cutAt, writes int
	hit           *labBox
	gone          string // a box gone for good: settled does not wait for it
	// hook sees every handover write of every box, under mu; an error fails that write alone
	hook func(box, what string) error
	// unreachable: the private-network addresses no box can dial now
	unreachable map[string]bool
	// dials: the private-network dials made, by address
	dials map[string]int
}

// reach makes the box at ip unreachable (false) or reachable again.
func (l *lab) reach(ip string, yes bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.unreachable == nil {
		l.unreachable = map[string]bool{}
	}
	l.unreachable[ip] = !yes
}

// setHook installs h as the lab's hook.
func (l *lab) setHook(h func(box, what string) error) {
	l.mu.Lock()
	l.hook = h
	l.mu.Unlock()
}

type labBox struct {
	name, ip, root string
	f              *Fleet
	srv            *httptest.Server
	conns          *connList
	cancel         context.CancelFunc
	done           chan struct{}
	cert           *x509.Certificate
	key            any
}

var (
	errCut   = errors.New("cut")
	labWaits sync.Once
)

func newLab(t *testing.T) *lab {
	t.Helper()
	shortWaits(t)
	// set once for the whole run, never put back: a ctl frame a master sent in a
	// goroutine of its own may still read them as a test ends
	labWaits.Do(func() { ctlWait, handoverRetry = 3*time.Second, 100*time.Millisecond })
	silentMaster.Store(int64(time.Hour))
	t.Cleanup(func() { watchEvery.Store(int64(time.Minute)) })
	watchEvery.Store(int64(200 * time.Millisecond))
	return &lab{t: t, relay: newFakeRelay(t), ports: map[string]string{}, boxes: map[string]*labBox{}}
}

// box starts (or starts again, on the same disk) the box name at ip.
func (l *lab) box(name, ip string) *labBox {
	t := l.t
	t.Helper()
	l.mu.Lock()
	b := l.boxes[name]
	l.mu.Unlock()
	if b == nil {
		cert, key := makeCert(t, name, false, nil, nil)
		b = &labBox{name: name, ip: ip, root: labRoot(t), cert: cert, key: key}
		certFile := filepath.Join(b.root, "gateway.crt")
		if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}), 0o600); err != nil {
			t.Fatal(err)
		}
		l.mu.Lock()
		l.boxes[name] = b
		l.mu.Unlock()
	}
	f := New(b.root)
	f.Gateway = func() (GatewayInfo, error) {
		return GatewayInfo{Public: mustURL(t, "http://127.0.0.1:80"), HTTPS: mustURL(t, "https://127.0.0.1:443"), CertFile: filepath.Join(b.root, "gateway.crt")}, nil
	}
	f.Hostname = func() (string, error) { return name, nil }
	f.Log = func(msg string, err error) { t.Logf("%s: %s %v", name, msg, err) }
	// on the relay's network once it joined (a master's Up, a member's enrol), and on it again at a restart
	on := exists(t, filepath.Join(b.root, StateDir, "master.json")) || exists(t, filepath.Join(b.root, StateDir, "member.json"))
	f.Net = &fakeNet{after: NetState{Connected: true, Addr: ip, LoginServer: l.relay.URL}, up: on}
	f.RelayAPI.HTTP = l.relay.Client()
	f.backupFirst, f.backupEvery, f.backupSettle = time.Hour, time.Hour, time.Hour
	f.dialNet = func(ctx context.Context, network, addr string) (net.Conn, error) {
		l.mu.Lock()
		to, ok := l.ports[addr]
		if addr == "127.0.0.1:443" {
			to, ok = l.ports[ip+":443"]
		}
		host, _, _ := net.SplitHostPort(addr)
		if l.dials == nil {
			l.dials = map[string]int{}
		}
		l.dials[host]++
		if l.unreachable[host] {
			ok = false
		}
		l.mu.Unlock()
		if !ok {
			return nil, fmt.Errorf("no route to %s", addr)
		}
		return (&net.Dialer{}).DialContext(ctx, network, to)
	}
	dead := false // this run of the box crashed: it writes nothing more
	f.cut = func(what string) error {
		l.mu.Lock()
		defer l.mu.Unlock()
		if dead {
			return errCut
		}
		if l.hook != nil {
			if err := l.hook(name, what); err != nil {
				return err
			}
		}
		l.writes++
		if l.writes == l.cutAt {
			dead, l.hit = true, b
			l.t.Logf("cut %d: %s, before %s", l.cutAt, name, what)
			return errCut
		}
		return nil
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/fleet/tunnel", func(w http.ResponseWriter, r *http.Request) { f.HandleTunnel(w, r) })
	srv := httptest.NewUnstartedServer(mux)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{b.cert.Raw}, PrivateKey: b.key}}}
	conns := &connList{Listener: srv.Listener}
	srv.Listener = conns
	srv.StartTLS()
	ctx, cancel := context.WithCancel(context.Background())
	b.f, b.srv, b.conns, b.cancel, b.done = f, srv, conns, cancel, make(chan struct{})
	l.mu.Lock()
	l.ports[ip+":443"] = srv.Listener.Addr().String()
	l.mu.Unlock()
	go func() { defer close(b.done); f.Run(ctx) }()
	t.Cleanup(b.stop)
	return b
}

// stop is the box going down: its loop, its server, its tunnels.
func (b *labBox) stop() {
	b.cancel()
	b.srv.CloseClientConnections()
	b.srv.Close()
	b.f.dropTunnels()
	// as a dead process would: a tunnel attached after dropTunnels would keep its box on this one for good
	b.conns.closeAll()
	<-b.done
	// a renewal of the secret, or a write under f.mu, under way ends before the box's files are let go
	b.f.relayMu.Lock()
	b.f.relayMu.Unlock() //nolint:staticcheck // an empty section: waiting is the point
	b.f.mu.Lock()
	b.f.mu.Unlock() //nolint:staticcheck // as above
}

// connList keeps every connection its server accepted: httptest forgets the hijacked ones.
type connList struct {
	net.Listener
	mu    sync.Mutex
	conns []net.Conn
}

func (c *connList) Accept() (net.Conn, error) {
	conn, err := c.Listener.Accept()
	if err == nil {
		c.mu.Lock()
		c.conns = append(c.conns, conn)
		c.mu.Unlock()
	}
	return conn, err
}

func (c *connList) closeAll() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, conn := range c.conns {
		conn.Close()
	}
}

// labRoot is a box's disk. A box stopped by the lab is a process that would be
// dead: a goroutine of it may still write a moment, so the disk goes with a
// few tries, and what stays is the system's temp folder's to clean.
func labRoot(t *testing.T) string {
	root, err := os.MkdirTemp("", "fleetlab")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for range 20 {
			if os.RemoveAll(root) == nil {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
	})
	return root
}

// restart is the crash of a box and its next start, on the same disk.
func (l *lab) restart(b *labBox) *labBox {
	b.stop()
	return l.box(b.name, b.ip)
}

// fp is a box's certificate fingerprint, what its boxes pin.
func (b *labBox) fp() string { return Fingerprint(b.cert) }

// enrol makes b a member of master m with a code of m, as Join over a relay would leave it.
func (l *lab) enrol(m, b *labBox, name string) {
	l.t.Helper()
	box, code, err := m.f.AddBox(name, "", false)
	if err != nil {
		l.t.Fatal(err)
	}
	b.f.Net.(*fakeNet).up = true
	if err := b.f.enrol(MemberState{MasterURL: code.MasterURL, BoxID: box.ID, Key: code.Key, MasterCertSHA256: code.CertSHA256, Relay: code.Relay, FleetID: code.Fleet}); err != nil {
		l.t.Fatal(err)
	}
}

// fleetOf sets up master O (self-enrolled) and members N, M over the relay.
func fleetOf(t *testing.T) (*lab, *labBox, *labBox, *labBox) {
	l := newLab(t)
	o := l.box("salon", "100.64.0.7")
	if err := o.f.EnableMasterRelay(context.Background(), l.relay.URL); err != nil {
		t.Fatal(err)
	}
	if _, _, err := o.f.AddBox("salon", "", true); err != nil {
		t.Fatal(err)
	}
	n, m := l.box("grenier", "100.64.0.8"), l.box("cave", "100.64.0.9")
	l.enrol(o, n, "grenier")
	l.enrol(o, m, "cave")
	waitAll(t, "every box on O", func() bool { return allOnline(o.f) })
	// the relay's network: the master under its hostname, the members under b-<id>
	l.relay.set(func(r *fakeRelay) {
		r.nodes = []map[string]any{
			{"hostname": "salon", "ip": "100.64.0.7", "online": true},
			{"hostname": "b-" + boxID(o.f, "grenier"), "ip": "100.64.0.8", "online": true},
			{"hostname": "b-" + boxID(o.f, "cave"), "ip": "100.64.0.9", "online": true},
		}
	})
	return l, o, n, m
}

func allOnline(f *Fleet) bool {
	st, on := f.MasterStatus()
	if !on {
		return false
	}
	for _, b := range st.Boxes {
		if !b.Online {
			return false
		}
	}
	return true
}

func boxID(f *Fleet, name string) string {
	st, _ := f.MasterStatus()
	for _, b := range st.Boxes {
		if b.Name == name {
			return b.ID
		}
	}
	return ""
}

func waitAll(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// settled says the lab has one master, holding the only secret, every other box
// following it with its key in the master's list and its tunnel up.
func (l *lab) settled() (string, bool) {
	var master *labBox
	l.mu.Lock()
	boxes := make([]*labBox, 0, len(l.boxes))
	for _, b := range l.boxes {
		if b.name != l.gone {
			boxes = append(boxes, b)
		}
	}
	l.mu.Unlock()
	for _, b := range boxes {
		if _, on := b.f.MasterStatus(); on {
			if master != nil {
				return "two masters", false
			}
			master = b
		}
	}
	if master == nil {
		return "no master", false
	}
	for _, b := range boxes {
		if _, ok := b.f.loadRelay(); ok != (b == master) {
			return "the secret is on " + b.name, false
		}
		if b.f.handoverPending() {
			if in, ok := b.f.loadIn(); !ok || in.Step != "prepared" || in.Secret != "" {
				return "a handover file left on " + b.name, false
			}
		}
	}
	st, _ := master.f.loadMaster()
	for _, b := range boxes {
		m, ok := b.f.loadMember()
		if !ok {
			return b.name + " follows nobody", false
		}
		i := indexOf(st.Boxes, m.BoxID)
		if i < 0 || st.Boxes[i].KeyHash != KeyHash(m.Key) {
			return b.name + "'s key is not in the master's list", false
		}
		if b != master && (m.MasterURL != "https://"+master.ip || m.MasterCertSHA256 != master.fp()) {
			return b.name + " follows another address", false
		}
		if !online(master.f, m.BoxID)() {
			return b.name + " is not connected", false
		}
		if b != master && m.Next != nil {
			return b.name + " still keeps a next master", false
		}
	}
	return master.name, true
}

func waitSettled(t *testing.T, l *lab) string {
	t.Helper()
	var why string
	deadline := time.Now().Add(20 * time.Second)
	for {
		name, ok := l.settled()
		if ok {
			return name
		}
		why = name
		if time.Now().After(deadline) {
			t.Fatalf("the fleet did not settle: %s", why)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// The role moves to N; every box online follows it, O becomes a box of N, the
// secret moves and the fleet is never deleted at the relay.
func TestHandoverMovesTheRoleAndEveryBoxFollows(t *testing.T) {
	l, o, n, m := fleetOf(t)
	nID := boxID(o.f, "grenier")
	waitAll(t, "N's caps", func() bool { return boxStatus(t, o.f, nID).Caps != nil })
	if err := o.f.Handover(nID); err != nil {
		t.Fatal(err)
	}
	if got := waitSettled(t, l); got != "grenier" {
		t.Fatalf("master is %s", got)
	}
	st, _ := n.f.MasterStatus()
	if st.Gen != 1 || st.Received == nil || st.Received.From != "salon" || st.Address != "https://100.64.0.8" {
		t.Fatalf("%+v", st)
	}
	om, _ := o.f.MemberStatus()
	if om.MasterName != "grenier" || om.MovedAt.IsZero() {
		t.Fatalf("O: %+v", om)
	}
	mm, _ := m.f.loadMember()
	if mm.Gen != 1 || mm.MasterName != "grenier" || mm.Next != nil {
		t.Fatalf("M: %+v", mm)
	}
	if l.relay.count(&l.relay.deletes) != 0 || l.relay.count(&l.relay.creates) != 1 {
		t.Fatal("the relay was asked to delete or create a fleet")
	}
	// the master-only calls work on N with the secret it got
	// its codes carry the fleet's gen, which a box that joins with one keeps
	_, code, err := n.f.AddBox("garage", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if back, err := ParseCode(code.String()); err != nil || back.Gen != 1 {
		t.Fatalf("code gen: %+v %v", back, err)
	}
	// and the old master refuses them now
	if _, _, err := o.f.AddBox("x", "", false); !errors.Is(err, ErrMasterOff) {
		t.Fatalf("O: %v", err)
	}
	// every box followed: no post left on O
	waitAll(t, "the post to end", func() bool { _, ok := o.f.loadPost(); return !ok })
}

// A commit finished twice (the order's own run and the minute's retry) never
// puts back the secret the relay renewed in between.
func TestAFinishedCommitKeepsTheRenewedSecret(t *testing.T) {
	l, o, n, _ := fleetOf(t)
	nID := boxID(o.f, "grenier")
	waitAll(t, "N's caps", func() bool { return boxStatus(t, o.f, nID).Caps != nil })
	var in handoverIn
	first := n
	l.setHook(func(box, what string) error { // N's handover-in.json as its commit wrote it; under l.mu
		if got, ok := first.f.loadIn(); box == "grenier" && ok && got.Step == "committing" {
			in = got
		}
		return nil
	})
	if err := o.f.Handover(nID); err != nil {
		t.Fatal(err)
	}
	if got := waitSettled(t, l); got != "grenier" {
		t.Fatalf("master is %s", got)
	}
	l.mu.Lock()
	l.hook = nil
	seen := in
	l.mu.Unlock()
	in = seen
	if in.Hid == "" {
		t.Fatal("no commit seen")
	}
	// N's own renewal first, then the test's, under the lock N renews under
	waitAll(t, "N's renewal", func() bool {
		time.Sleep(100 * time.Millisecond) // on Windows, a read while N renames the file fails the rename
		st, _ := n.f.loadMaster()
		return st.SecretRotation != "" && st.SecretRotation != "pending"
	})
	n.f.relayMu.Lock()
	rs, _ := n.f.loadRelay()
	rs.Secret = "renewed-secret-0123456789"
	err := n.f.saveRelay(rs)
	n.f.relayMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if err := n.f.finishCommit(in); err != nil {
		t.Fatal(err)
	}
	if now, _ := n.f.loadRelay(); now.Secret != rs.Secret {
		t.Fatal("the old secret came back")
	}
}

// A second change of master, N to M: N's entry in M's list carries the name N
// has on the relay's network (b-<id>, as it joined it as a member), so that M
// removing N takes the right node off it.
func TestASecondHandoverKeepsTheRelayNodeNames(t *testing.T) {
	l, o, n, m := fleetOf(t)
	nID, mID := boxID(o.f, "grenier"), boxID(o.f, "cave")
	waitAll(t, "N's caps", func() bool { return boxStatus(t, o.f, nID).Caps != nil })
	if err := o.f.Handover(nID); err != nil {
		t.Fatal(err)
	}
	if got := waitSettled(t, l); got != "grenier" {
		t.Fatalf("master is %s", got)
	}
	waitAll(t, "M's caps on N", func() bool { return boxStatus(t, n.f, mID).Caps != nil })
	if err := n.f.Handover(mID); err != nil {
		t.Fatal(err)
	}
	if got := waitSettled(t, l); got != "cave" {
		t.Fatalf("master is %s", got)
	}
	st, _ := m.f.loadMaster()
	if i := indexOf(st.Boxes, nID); i < 0 || st.Boxes[i].NodeName != "b-"+nID {
		t.Fatalf("N's entry on M: %+v", st.Boxes)
	}
	if err := m.f.RemoveBox(nID); err != nil {
		t.Fatal(err)
	}
	var removed []string
	l.relay.set(func(r *fakeRelay) { removed = slices.Clone(r.removed) })
	if !slices.Contains(removed, "b-"+nID) || slices.Contains(removed, "salon") {
		t.Fatalf("removed %v", removed)
	}
}

// A change of master this box cannot place on the relay's network is refused:
// its entry in the new master's list would name no node to remove later.
func TestAHandoverNeedsTheMastersNodeAtTheRelay(t *testing.T) {
	l, o, _, _ := fleetOf(t)
	nID := boxID(o.f, "grenier")
	waitAll(t, "N's caps", func() bool { return boxStatus(t, o.f, nID).Caps != nil })
	l.relay.set(func(r *fakeRelay) { r.nodes = r.nodes[1:] })
	if err := o.f.Handover(nID); !errors.Is(err, errHandoverNoNode) {
		t.Fatalf("got %v", err)
	}
	if o.f.handoverPending() {
		t.Fatal("a handover file was left")
	}
}

// O committed, then stayed down long enough for N to drop the prepare: N answers
// the commit that nothing is prepared and never kept the secret, so O stays the
// master, ends the change, has the boxes forget the next master, and renews the
// secret the commit carried.
func TestACommitNNoLongerHoldsIsGivenUp(t *testing.T) {
	l, o, n, m := fleetOf(t)
	nID, mID := boxID(o.f, "grenier"), boxID(o.f, "cave")
	om, _ := o.f.loadMember()
	rs, _ := o.f.loadRelay()
	mst, _ := o.f.loadMaster()
	h := handoverOut{Hid: "lost", Gen: 1, To: nID, ToName: "grenier", Step: "committed", SelfID: om.BoxID, SelfKey: om.Key, SelfName: "salon", SelfNode: "salon",
		URL: "https://100.64.0.8", CertSHA256: n.fp(), Relay: rs.Relay, FleetID: rs.FleetID, Keys: map[string]string{mID: mst.Boxes[indexOf(mst.Boxes, mID)].KeyHash}, Started: time.Now()}
	if err := o.f.hsave(o.f.handoverPath(), h); err != nil {
		t.Fatal(err)
	}
	// M was told of N before O went down
	mm, _ := m.f.loadMember()
	mm.Next = &NextMaster{URL: h.URL, CertSHA256: h.CertSHA256, Gen: 1, Name: "grenier", Until: time.Now().Add(nextKeep)}
	if err := m.f.hsave(m.f.memberPath(), mm); err != nil {
		t.Fatal(err)
	}
	o = l.restart(o)
	waitAll(t, "O to give the change up", func() bool { return !o.f.handoverPending() })
	if got := waitSettled(t, l); got != "salon" {
		t.Fatalf("master is %s", got)
	}
	if hs := o.f.handoverStatus(); hs == nil || !strings.Contains(hs.Error, "no longer had the change prepared") {
		t.Fatalf("status: %+v", hs)
	}
	waitAll(t, "the secret's renewal to be asked", func() bool { st, _ := o.f.loadMaster(); return st.SecretRotation != "" })
	if _, on := n.f.MasterStatus(); on {
		t.Fatal("N took the role")
	}
}

// A box away during the handover comes back to O, is sent on by the post, and
// follows N; once no box is left to send on, the post goes.
func TestABoxAwayFollowsThroughThePost(t *testing.T) {
	l, o, n, m := fleetOf(t)
	away := l.box("bureau", "100.64.0.10")
	l.enrol(o, away, "bureau")
	waitAll(t, "every box on O", func() bool { return allOnline(o.f) })
	away.stop()
	waitAll(t, "the box gone", func() bool { return !online(o.f, boxID(o.f, "bureau"))() })
	if err := o.f.Handover(boxID(o.f, "grenier")); err != nil {
		t.Fatal(err)
	}
	waitAll(t, "O down", func() bool { _, on := o.f.MasterStatus(); return !on && !o.f.handoverPending() })
	waitAll(t, "M on N", func() bool { st, _ := m.f.loadMember(); return st.Gen == 1 })
	waitAll(t, "the post to wait for the box away only", func() bool {
		mv, _ := o.f.MemberStatus()
		return mv.Moved != nil && mv.Moved.Waiting == 1 && mv.Moved.Total == 2 && mv.Moved.To == "grenier"
	})
	if st, _ := n.f.MasterStatus(); !boxStatus(t, n.f, boxID(n.f, "bureau")).NotFollowed || st.Gen != 1 {
		t.Fatal("the box away is not listed as not followed")
	}
	l.restart(away)
	if got := waitSettled(t, l); got != "grenier" {
		t.Fatalf("master is %s", got)
	}
	waitAll(t, "the post to end", func() bool { _, ok := o.f.loadPost(); return !ok })
	if boxStatus(t, n.f, boxID(n.f, "bureau")).NotFollowed {
		t.Fatal("still not followed")
	}
}

// The post answers only the keys of the boxes it waits for: any other key gets
// the 401 it always got, and a box that has followed no longer gets the 409.
func TestThePostAnswersOnlyItsBoxes(t *testing.T) {
	l, o, _, _ := fleetOf(t)
	if err := o.f.Handover(boxID(o.f, "grenier")); err != nil {
		t.Fatal(err)
	}
	waitSettled(t, l)
	if err := saveJSON(o.f.postPath(), post{NextMaster: NextMaster{URL: "https://100.64.0.8", CertSHA256: strings.Repeat("ab", 32), Gen: 1, Until: time.Now().Add(postKeep)}, Keys: map[string]string{"b1": KeyHash("k1")}, Total: 1}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		auth string
		want int
	}{{"Fleet b1:k1", http.StatusConflict}, {"Fleet b1:k2", http.StatusUnauthorized}, {"Fleet b2:k1", http.StatusUnauthorized}, {"", http.StatusUnauthorized}} {
		r := httptest.NewRequest(http.MethodGet, "/v1/fleet/tunnel", nil)
		r.Header.Set("Authorization", c.auth)
		w := httptest.NewRecorder()
		o.f.HandleTunnel(w, r)
		if w.Code != c.want || (c.want == http.StatusUnauthorized) != (w.Header().Get(movedHeader) == "") {
			t.Fatalf("%q: %d %q", c.auth, w.Code, w.Header().Get(movedHeader))
		}
	}
	// expired: gone (the box stopped first: its watch reads the clock)
	o.stop()
	o.f.Now = func() time.Time { return time.Now().Add(postKeep + time.Hour) }
	if o.f.movedFor("Fleet b1:k1") != "" || exists(t, o.f.postPath()) {
		t.Fatal("an expired post still answers")
	}
}

// Orders that are not the master's own, in the order it gave them, change nothing.
func TestForgedAndReplayedOrdersAreRefused(t *testing.T) {
	l, o, n, m := fleetOf(t)
	nst, _ := n.f.loadMember()
	mst, _ := m.f.loadMember()
	// a commit with no prepare: no secret written, no role taken
	res, _ := n.f.obey(nst, frame{T: "ctl", Op: "commit", Body: mustJSON(t, ctlCommit{Hid: "h1", Gen: 1, Secret: testSecret})})
	if res.Status == http.StatusOK || exists(t, n.f.handoverInPath()) || exists(t, n.f.relayPath()) {
		t.Fatalf("a commit without prepare: %d", res.Status)
	}
	// a prepare that does not name this box as the new master; then, naming it,
	// one that differs from a good one by one thing alone
	other := []Box{{ID: mst.BoxID, KeyHash: KeyHash(mst.Key), Self: true}, {ID: "0123456789abcdef", KeyHash: KeyHash("x")}}
	boxes := []Box{{ID: nst.BoxID, KeyHash: KeyHash(nst.Key), Self: true}, {ID: "0123456789abcdef", KeyHash: KeyHash("x")}}
	for _, c := range []ctlPrepare{
		{Hid: "h1", Gen: 1, From: "0123456789abcdef", Relay: nst.Relay, FleetID: nst.FleetID, Boxes: other},               // another box as Self
		{Hid: "h1", Gen: 1, From: "0123456789abcdef", Relay: nst.Relay, FleetID: "other", Boxes: boxes},                   // another fleet
		{Hid: "h1", Gen: nst.Gen, From: "0123456789abcdef", Relay: nst.Relay, FleetID: nst.FleetID, Boxes: boxes},         // not a higher gen
		{Hid: "h1", Gen: 1, From: "0123456789abcdef", Relay: "https://relay.example", FleetID: nst.FleetID, Boxes: boxes}, // another relay
	} {
		if res, _ := n.f.obey(nst, frame{T: "ctl", Op: "prepare", Body: mustJSON(t, c)}); res.Status == http.StatusOK || exists(t, n.f.handoverInPath()) {
			t.Fatalf("%+v: %d", c, res.Status)
		}
	}
	// a master never runs a ctl frame a box sends it: not an abort, which would
	// need no prepare, nor anything else; nothing written, no answer
	l.mu.Lock()
	before := l.writes
	l.mu.Unlock()
	rsBefore, _ := o.f.loadRelay()
	m.stop() // its own session would replace this one
	conn, _, err := dialTLS(o, mst)
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.WriteJSON(frame{T: "hello"}); err != nil {
		t.Fatal(err)
	}
	if err := conn.WriteJSON(frame{T: "ctl", ID: "1", Op: "abort", Body: mustJSON(t, ctlAbort{Gen: 5, Upto: 5})}); err != nil {
		t.Fatal(err)
	}
	// the session stays open and quiet: a timeout, never an answer nor a hang-up
	conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	for {
		var answer frame
		err := conn.ReadJSON(&answer)
		if err == nil {
			if answer.T == "res" && answer.ID == "1" {
				t.Fatalf("the master answered a box's order: %+v", answer)
			}
			continue // the master's own frames
		}
		if ne, ok := err.(net.Error); !ok || !ne.Timeout() {
			t.Fatalf("the session ended before the master could read the order: %v", err)
		}
		break
	}
	conn.Close()
	l.mu.Lock()
	after := l.writes
	l.mu.Unlock()
	if rs, _ := o.f.loadRelay(); after != before || rs.Secret != rsBefore.Secret || o.f.handoverPending() {
		t.Fatal("the master ran a box's order")
	}
	if st, _ := o.f.loadMaster(); st.Gen != 0 {
		t.Fatal("the master took a box's gen")
	}
	m = l.box(m.name, m.ip)
	// the real change of master
	if err := o.f.Handover(boxID(o.f, "grenier")); err != nil {
		t.Fatal(err)
	}
	waitSettled(t, l)
	mst, _ = m.f.loadMember()
	// replayed: the same next, a lower gen, a post's answer of an old gen
	if err := m.f.takeNext(mst, NextMaster{URL: "https://100.64.0.66", CertSHA256: strings.Repeat("cd", 32), Gen: 1}); err == nil {
		t.Fatal("a next of the gen this box follows was taken")
	}
	old := base64.RawURLEncoding.EncodeToString(mustJSON(t, NextMaster{URL: "https://100.64.0.66", CertSHA256: strings.Repeat("cd", 32), Gen: 1}))
	if movedTo(mst, &http.Response{StatusCode: http.StatusConflict, Header: http.Header{movedHeader: {old}}}) != nil {
		t.Fatal("a post's answer of an old gen was taken")
	}
	// a next to a loopback address, or with no pin, is refused at once
	for _, bad := range []NextMaster{{URL: "https://127.0.0.1", CertSHA256: strings.Repeat("cd", 32), Gen: 9}, {URL: "https://100.64.0.66", Gen: 9}} {
		if err := m.f.takeNext(mst, bad); err == nil {
			t.Fatalf("%+v taken", bad)
		}
	}
	// the old prepare and commit again, on the new master: refused, nothing changes
	nst, _ = n.f.loadMember()
	if res, _ := n.f.obey(nst, frame{T: "ctl", Op: "prepare"}); res.Status == http.StatusOK {
		t.Fatal("a master took a prepare")
	}
	if l.relay.count(&l.relay.deletes) != 0 {
		t.Fatal("the fleet was deleted")
	}
}

// A next master that never took the box's key is never followed, whatever the
// rule that sends the box there.
func TestABoxNeverFollowsAMasterThatRefusesItsKey(t *testing.T) {
	l, o, _, m := fleetOf(t)
	mst, _ := m.f.loadMember()
	stranger := l.box("voisin", "100.64.0.66")
	if err := stranger.f.EnableMasterRelay(context.Background(), l.relay.URL); err != nil {
		t.Fatal(err)
	}
	next := NextMaster{URL: "https://100.64.0.66", CertSHA256: stranger.fp(), Gen: 1}
	if m.f.follow(context.Background(), mst, next) {
		t.Fatal("followed a master that does not know the box")
	}
	// the right address with another certificate: the dial fails before any key matters
	o.f.dropTunnels()
	next = NextMaster{URL: "https://100.64.0.7", CertSHA256: strings.Repeat("ee", 32), Gen: 1}
	if m.f.follow(context.Background(), mst, next) {
		t.Fatal("followed a master whose certificate is not the one given")
	}
	if cur, _ := m.f.loadMember(); !cur.sameMaster(mst) {
		t.Fatal("member.json changed")
	}
}

// Before commit, a failure undoes everything: N drops what it kept, nothing changes.
func TestAHandoverThatFailsBeforeCommitChangesNothing(t *testing.T) {
	l, o, n, _ := fleetOf(t)
	// N cannot pin a certificate: it refuses to prepare
	os.Remove(filepath.Join(n.root, "gateway.crt"))
	if err := o.f.Handover(boxID(o.f, "grenier")); err != nil {
		t.Fatal(err)
	}
	waitAll(t, "the handover to stop", func() bool {
		st, _ := o.f.MasterStatus()
		return st.Handover != nil && st.Handover.Step == "failed"
	})
	if st, _ := o.f.MasterStatus(); !strings.Contains(st.Handover.Error, "nothing changed") {
		t.Fatalf("%+v", st.Handover)
	}
	if got := waitSettled(t, l); got != "salon" || n.f.handoverPending() {
		t.Fatalf("master %s", got)
	}
}

// What the handover refuses to start.
func TestHandoverRefusals(t *testing.T) {
	l, o, n, _ := fleetOf(t)
	nID := boxID(o.f, "grenier")
	if err := o.f.Handover("nope"); !errors.Is(err, ErrNoBox) {
		t.Fatal(err)
	}
	if err := o.f.Handover(boxID(o.f, "salon")); !errors.Is(err, errHandoverSelf) {
		t.Fatal(err)
	}
	f, _ := o.f.loadMaster()
	f.Boxes[indexOf(f.Boxes, nID)].Caps = nil
	o.f.saveMaster(f)
	if err := o.f.Handover(nID); !errors.Is(err, errHandoverOld) {
		t.Fatal(err)
	}
	n.stop()
	waitAll(t, "N gone", func() bool { return !online(o.f, nID)() })
	if err := o.f.Handover(nID); !errors.Is(err, errHandoverOffline) {
		t.Fatal(err)
	}
	_ = l
}

// A cut after any single write of the handover, on any box, followed by that
// box's next start, leaves every box on a master that works: O, or N.
func TestACutAfterAnyWriteLeavesNoBoxOrphaned(t *testing.T) {
	// first, how many writes a whole handover makes
	l, o, _, _ := fleetOf(t)
	if err := o.f.Handover(boxID(o.f, "grenier")); err != nil {
		t.Fatal(err)
	}
	waitSettled(t, l)
	waitAll(t, "the post to end", func() bool {
		time.Sleep(100 * time.Millisecond) // on Windows, a read while O removes the file fails the removal
		_, ok := o.f.loadPost()
		return !ok
	})
	l.mu.Lock()
	total := l.writes
	l.mu.Unlock()
	if total < 10 {
		t.Fatalf("only %d writes", total)
	}
	for k := 1; k <= total; k++ {
		t.Run(fmt.Sprint("cut ", k), func(t *testing.T) {
			l, o, _, _ := fleetOf(t)
			l.mu.Lock()
			l.writes, l.cutAt = 0, k
			l.mu.Unlock()
			if err := o.f.Handover(boxID(o.f, "grenier")); err != nil && !errors.Is(err, errCut) {
				t.Fatal(err)
			}
			// wait for the cut, then start the box it hit again
			var hit *labBox
			waitAll(t, "the cut", func() bool {
				l.mu.Lock()
				defer l.mu.Unlock()
				hit = l.hit
				return hit != nil
			})
			time.Sleep(100 * time.Millisecond) // what the other boxes do meanwhile
			l.restart(hit)
			master := waitSettled(t, l)
			t.Logf("settled on %s", master)
		})
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// dialTLS dials box b's tunnel with member st's key, pinning b's certificate.
func dialTLS(b *labBox, st MemberState) (*websocket.Conn, *http.Response, error) {
	st.MasterURL, st.MasterCertSHA256 = "https://"+b.ip, b.fp()
	return b.f.dial(context.Background(), st)
}

// A box told of the next master follows it once its own master has been silent
// for silentMaster, here a master gone without a post.
func TestABoxFollowsItsNextMasterWhenItsOwnIsSilent(t *testing.T) {
	l, o, n, m := fleetOf(t)
	mst, _ := m.f.loadMember()
	m.stop()
	if err := o.f.Handover(boxID(o.f, "grenier")); err != nil {
		t.Fatal(err)
	}
	waitAll(t, "O down", func() bool { _, on := o.f.MasterStatus(); return !on && !o.f.handoverPending() })
	o.stop() // gone for good: no post answers
	mst.Next = &NextMaster{URL: "https://" + n.ip, CertSHA256: n.fp(), Gen: 1, Name: "grenier", Until: time.Now().Add(time.Hour)}
	if err := saveJSON(m.f.memberPath(), mst); err != nil {
		t.Fatal(err)
	}
	silentMaster.Store(int64(300 * time.Millisecond))
	t.Cleanup(func() { silentMaster.Store(int64(15 * time.Minute)) })
	m = l.box("cave", m.ip)
	waitAll(t, "M on N", func() bool { st, _ := m.f.loadMember(); return st.MasterURL == "https://"+n.ip && st.Gen == 1 })
	waitAll(t, "M connected to N", online(n.f, mst.BoxID))
}

func TestRotateSecretRequest(t *testing.T) {
	next := strings.Repeat("0123456789abcdef", 4)
	for _, c := range []struct {
		status int
		body   string
		want   error
	}{
		{http.StatusNoContent, ``, nil},
		{http.StatusBadRequest, `{"error":"secret: 64 lowercase hex digits"}`, errRotateMalformed},
		{http.StatusNotFound, `404 page not found`, ErrRelayNoRotation},
		{http.StatusMethodNotAllowed, ``, ErrRelayNoRotation},
		{http.StatusNotFound, `{"error":"fleet not found"}`, ErrRelayFleetGone},
		{http.StatusUnauthorized, ``, ErrRelayAuth},
		{http.StatusConflict, `{"error":"secret changed meanwhile"}`, ErrRelayAuth},
	} {
		var got, body string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got = r.Method + " " + r.URL.Path + " " + r.Header.Get("Authorization")
			b, _ := io.ReadAll(r.Body)
			body = string(b)
			w.WriteHeader(c.status)
			w.Write([]byte(c.body))
		}))
		rc := &RelayClient{HTTP: srv.Client()}
		err := rc.RotateSecret(context.Background(), srv.URL, "fl1", testSecret, next)
		srv.Close()
		if got != "POST /v1/fleets/fl1/secret Bearer "+testSecret || body != `{"secret":"`+next+`"}` {
			t.Fatalf("request %q %q", got, body)
		}
		if (c.want == nil) != (err == nil) || (c.want != nil && !errors.Is(err, c.want)) {
			t.Fatalf("%d %s: %v", c.status, c.body, err)
		}
	}
}

// ---------------------------------------------------------------- the owner's cancel

// goneAfterCommit runs a change of master to N that N never finishes, N then
// gone for good: O waits on it at step committed. keep says how far N got: its
// handover-in.json at prepared (the commit never landed) or committing (the
// commit landed, the role never taken). The relay renews secrets.
func goneAfterCommit(t *testing.T, l *lab, o, n *labBox, committing bool) handoverOut {
	t.Helper()
	l.relay.set(func(r *fakeRelay) { r.rotates = true })
	nID := boxID(o.f, "grenier")
	waitAll(t, "N's caps", func() bool { return boxStatus(t, o.f, nID).Caps != nil })
	n.f.cut = func(what string) error {
		in, ok := n.f.loadIn()
		switch {
		case !committing && what == "handover-in.json" && ok && in.Step == "prepared":
			return errCut // the commit's write: N never takes it
		case committing && what == "relay.json":
			return errCut // N took the commit, never the role
		}
		return nil
	}
	if err := o.f.Handover(nID); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for h, ok := o.f.loadOut(); !ok || h.Step != "committed"; h, ok = o.f.loadOut() {
		if time.Now().After(deadline) {
			o.f.mu.Lock()
			hs := o.f.handoverStatus()
			o.f.mu.Unlock()
			t.Fatalf("O never at committed: %+v", hs)
		}
		time.Sleep(100 * time.Millisecond) // on Windows, a file read while O renames it fails the rename
	}
	if committing {
		waitAll(t, "N's commit kept", func() bool { in, ok := n.f.loadIn(); return ok && in.Step == "committing" })
	}
	n.stop()
	l.mu.Lock()
	l.gone = "grenier"
	l.mu.Unlock()
	h, _ := o.f.loadOut()
	return h
}

// The owner cancels a change of master whose new master is gone: the secret is
// renewed at the relay, O stays the master, its guards come off, and every box
// online forgets N and takes the cancelled change's gen.
func TestTheOwnerCancelsAChangeOfMasterWhoseNewMasterIsGone(t *testing.T) {
	l, o, n, m := fleetOf(t)
	h := goneAfterCommit(t, l, o, n, false)
	waitAll(t, "M told of N", func() bool { st, _ := m.f.loadMember(); return st.Next != nil })
	if err := o.f.RemoveBox(boxID(o.f, "cave")); !errors.Is(err, ErrHandoverPending) {
		t.Fatalf("a removal during the change: %v", err)
	}
	if err := o.f.CancelHandover(false); err != nil {
		t.Fatal(err)
	}
	if got := waitSettled(t, l); got != "salon" {
		t.Fatalf("master is %s", got)
	}
	st, _ := o.f.loadMaster()
	rs, _ := o.f.loadRelay()
	l.relay.mu.Lock()
	cur, rotations := l.relay.secret, l.relay.rotations
	l.relay.mu.Unlock()
	if st.Gen != h.Gen || st.SecretRotation != "done" || rotations != 1 || rs.Secret != cur || rs.NextSecret != "" || cur == testSecret {
		t.Fatalf("gen %d/%d, rotation %q, %d renewals, secret kept %v", st.Gen, h.Gen, st.SecretRotation, rotations, rs.Secret == cur)
	}
	waitAll(t, "M at the cancelled gen", func() bool { ms, _ := m.f.loadMember(); return ms.Gen == h.Gen && ms.Next == nil })
	o.f.mu.Lock()
	hs := o.f.handoverStatus()
	o.f.mu.Unlock()
	if hs == nil || hs.Step != "cancelled" || !strings.Contains(hs.Error, "grenier") {
		t.Fatalf("status %+v", hs)
	}
	if _, err := o.f.RotateCode(boxID(o.f, "grenier")); err != nil {
		t.Fatalf("the guards are still on: %v", err)
	}
	// nothing left to cancel; the next change of master takes the gen after
	if err := o.f.CancelHandover(false); !errors.Is(err, errNothingToCancel) {
		t.Fatalf("a second cancel: %v", err)
	}
}

// A relay that cannot renew the secret: the cancel says so and changes nothing,
// until the owner asks again knowing it.
func TestACancelSaysWhenTheRelayCannotRenewTheSecret(t *testing.T) {
	l, o, n, _ := fleetOf(t)
	h := goneAfterCommit(t, l, o, n, false)
	l.relay.set(func(r *fakeRelay) { r.rotates = false })
	if err := o.f.CancelHandover(false); !errors.Is(err, ErrCancelNoRenewal) {
		t.Fatalf("got %v", err)
	}
	// a secret the relay never took is not kept: the next cancel checks N again
	if rs, _ := o.f.loadRelay(); rs.NextSecret != "" {
		t.Fatal("next_secret kept after a sure refusal")
	}
	if now, ok := o.f.loadOut(); !ok || now.Step != "committed" || now.Hid != h.Hid {
		t.Fatalf("the change of master is %+v", now)
	}
	if err := o.f.CancelHandover(true); err != nil {
		t.Fatal(err)
	}
	waitSettled(t, l)
	if st, _ := o.f.loadMaster(); st.SecretRotation != "unsupported" || st.Gen != h.Gen {
		t.Fatalf("%+v", st)
	}
}

// Nothing to cancel before commit, nor with no change of master at all.
func TestACancelNeedsAChangeOfMasterAtCommitted(t *testing.T) {
	_, o, _, _ := fleetOf(t)
	if err := o.f.CancelHandover(false); !errors.Is(err, errNothingToCancel) {
		t.Fatalf("got %v", err)
	}
	if err := saveJSON(o.f.handoverPath(), handoverOut{Hid: "h1", Gen: 1, To: "x", Step: "prepared", Relay: "https://relay.example"}); err != nil {
		t.Fatal(err)
	}
	if err := o.f.CancelHandover(false); !errors.Is(err, errNothingToCancel) {
		t.Fatalf("got %v", err)
	}
}

// N comes back after the cancel, its commit kept: the relay refuses the secret
// the commit carried, so N drops it and goes back to O as a box of its; O stays
// the master with its guards off, and no box follows N, not even one that was
// away during the cancel.
func TestANewMasterBackAfterACancelIsRefused(t *testing.T) {
	l, o, n, m := fleetOf(t)
	h := goneAfterCommit(t, l, o, n, true)
	waitAll(t, "M told of N", func() bool { st, _ := m.f.loadMember(); return st.Next != nil })
	m.stop() // away during the cancel: it still keeps N as its next master
	if err := o.f.CancelHandover(false); err != nil {
		t.Fatal(err)
	}
	if ms, _ := m.f.loadMember(); ms.Next == nil {
		t.Fatal("M forgot N while away")
	}
	silentMaster.Store(int64(300 * time.Millisecond))
	t.Cleanup(func() { silentMaster.Store(int64(time.Hour)) })
	n = l.box("grenier", n.ip)
	nID := boxID(o.f, "grenier")
	waitAll(t, "N back on O, its commit dropped", func() bool {
		time.Sleep(100 * time.Millisecond) // on Windows, a read while N renames the file fails the rename
		_, on := n.f.MasterStatus()
		_, in := n.f.loadIn()
		ns, _ := n.f.loadMember()
		return !on && !in && ns.MasterURL == "https://"+o.ip && online(o.f, nID)()
	})
	m = l.box("cave", m.ip)
	waitAll(t, "M back on O, N forgotten", func() bool {
		ms, _ := m.f.loadMember()
		return ms.MasterURL == "https://"+o.ip && ms.Next == nil && ms.Gen == h.Gen && online(o.f, ms.BoxID)()
	})
	time.Sleep(time.Second) // longer than silentMaster: M still never goes to N
	if ms, _ := m.f.loadMember(); ms.MasterURL != "https://"+o.ip {
		t.Fatalf("M follows %s", ms.MasterURL)
	}
	if _, on := o.f.MasterStatus(); !on || o.f.handoverPending() {
		t.Fatal("O is no longer a plain master")
	}
	if _, ok := n.f.loadRelay(); ok {
		t.Fatal("N kept the secret of the cancelled change")
	}
}

// A cut after any write of the cancel, then the box started again: O finishes
// the cancel, or waits on N as before it and the owner cancels again; either
// way one master, every box on it, the relay holding O's secret.
func TestACutDuringACancelLeavesOneMaster(t *testing.T) {
	count := func() int {
		l, o, n, _ := fleetOf(t)
		goneAfterCommit(t, l, o, n, false)
		l.mu.Lock()
		before := l.writes
		l.mu.Unlock()
		if err := o.f.CancelHandover(false); err != nil {
			t.Fatal(err)
		}
		waitSettled(t, l)
		l.mu.Lock()
		defer l.mu.Unlock()
		return l.writes - before
	}
	total := count()
	if total < 5 {
		t.Fatalf("only %d writes", total)
	}
	for k := 1; k <= total; k++ {
		t.Run(fmt.Sprint("cut ", k), func(t *testing.T) {
			l, o, n, _ := fleetOf(t)
			goneAfterCommit(t, l, o, n, false)
			l.mu.Lock()
			l.cutAt = l.writes + k
			l.mu.Unlock()
			o.f.CancelHandover(false) //nolint:errcheck // cut, or not
			var hit *labBox
			waitAll(t, "the cut", func() bool { l.mu.Lock(); defer l.mu.Unlock(); hit = l.hit; return hit != nil })
			time.Sleep(100 * time.Millisecond)
			hit = l.restart(hit)
			if hit.name == "salon" {
				o = hit
			}
			// the owner asks again while O still waits on N
			deadline := time.Now().Add(10 * time.Second)
			for time.Now().Before(deadline) {
				h, ok := o.f.loadOut()
				if !ok {
					break
				}
				if h.Step == "committed" {
					if err := o.f.CancelHandover(false); err != nil && !errors.Is(err, errHandoverBusy) && !errors.Is(err, errNothingToCancel) {
						t.Fatal(err)
					}
				}
				time.Sleep(100 * time.Millisecond)
			}
			if got := waitSettled(t, l); got != "salon" {
				t.Fatalf("master is %s", got)
			}
			rs, _ := o.f.loadRelay()
			l.relay.mu.Lock()
			cur := l.relay.secret
			l.relay.mu.Unlock()
			if rs.Secret != cur {
				t.Fatal("O's secret is not the relay's")
			}
		})
	}
}

// The relay switched the secret but its answer was lost: the cancel stays at
// cancelling, never back to waiting on N with a secret the relay no longer
// takes, and the next try finishes it with the secret kept before asking.
func TestACancelWhoseRenewalAnswerIsLostGoesOn(t *testing.T) {
	l, o, n, _ := fleetOf(t)
	h := goneAfterCommit(t, l, o, n, false)
	// the answer lost, then the check with the new secret fails too: still doubt, never back to waiting on N
	l.relay.set(func(r *fakeRelay) { r.loseAnswers, r.failRetries = 1, 1 })
	if err := o.f.CancelHandover(false); err == nil {
		t.Fatal("a lost answer said the cancel was done")
	}
	if got := waitSettled(t, l); got != "salon" {
		t.Fatalf("master is %s", got)
	}
	rs, _ := o.f.loadRelay()
	l.relay.mu.Lock()
	cur, rotations := l.relay.secret, l.relay.rotations
	l.relay.mu.Unlock()
	if rs.Secret != cur || rotations != 1 || rs.NextSecret != "" {
		t.Fatalf("secret kept %v, %d renewals", rs.Secret == cur, rotations)
	}
	if st, _ := o.f.loadMaster(); st.Gen != h.Gen || st.SecretRotation != "done" {
		t.Fatalf("%+v", st)
	}
}

// A cancel cut before it renewed the secret, N back meanwhile as the master: at
// the next start the change of master goes forward, not back.
func TestACancelCutBeforeTheRenewalGoesForwardWhenNTookTheRole(t *testing.T) {
	l, o, n, _ := fleetOf(t)
	h := goneAfterCommit(t, l, o, n, true)
	o.stop()
	h.Step = "cancelling"
	if err := saveJSON(o.f.handoverPath(), h); err != nil {
		t.Fatal(err)
	}
	l.mu.Lock()
	l.gone = ""
	l.mu.Unlock()
	n = l.box("grenier", n.ip)
	// master.json comes first: until handover-in.json is gone N serves no box, and a cancel of O's would go ahead
	waitAll(t, "N the master", func() bool { _, on := n.f.MasterStatus(); return on && absent(n.f.handoverInPath()) })
	l.box("salon", o.ip)
	if got := waitSettled(t, l); got != "grenier" {
		t.Fatalf("master is %s", got)
	}
}

// A cancel asked while the change is still being prepared: nothing stops, the
// change goes on.
func TestACancelBeforeCommitStopsNothing(t *testing.T) {
	l, o, _, _ := fleetOf(t)
	if err := saveJSON(o.f.handoverPath(), handoverOut{Hid: "h1", Gen: 1, To: "x", Step: "preparing", Relay: l.relay.URL}); err != nil {
		t.Fatal(err)
	}
	if err := o.f.CancelHandover(false); !errors.Is(err, errNothingToCancel) {
		t.Fatalf("got %v", err)
	}
	if h, ok := o.f.loadOut(); !ok || h.Step != "preparing" {
		t.Fatal("the change was touched")
	}
}

// While a change of master is under way the secret it hands over stays the
// relay's: a renewal asked meanwhile waits, and a change of master does not
// start while a renewal is in doubt.
func TestNoRenewalWhileAChangeOfMasterHoldsTheSecret(t *testing.T) {
	l, o, n, _ := fleetOf(t)
	goneAfterCommit(t, l, o, n, false)
	var before int
	l.relay.set(func(r *fakeRelay) { before = r.rotations })
	o.f.mu.Lock()
	st, _ := o.f.loadMaster()
	st.SecretRotation = "failed" // a renewal the watch tries again
	if err := o.f.saveMaster(st); err != nil {
		t.Fatal(err)
	}
	o.f.mu.Unlock()
	o.f.rotateSecret()
	var after int
	var secret string
	l.relay.set(func(r *fakeRelay) { after, secret = r.rotations, r.secret })
	if rs, _ := o.f.loadRelay(); after != before || (secret != "" && secret != rs.Secret) {
		t.Fatal("the secret was renewed under a change of master")
	}

	_, o2, _, _ := fleetOf(t)
	rs, _ := o2.f.loadRelay()
	rs.NextSecret = strings.Repeat("ab", 32)
	if err := o2.f.saveRelay(rs); err != nil {
		t.Fatal(err)
	}
	if err := o2.f.Handover(boxID(o2.f, "grenier")); !errors.Is(err, errSecretInDoubt) {
		t.Fatalf("got %v", err)
	}
}

// The new master records that the secret is to be renewed before it drops its
// commit record: stopped between the two, it renews at its next start.
func TestANewMasterStoppedBeforeTheRenewalRenewsAtItsNextStart(t *testing.T) {
	l, o, n, _ := fleetOf(t)
	l.relay.set(func(r *fakeRelay) { r.rotates = true })
	var mu sync.Mutex
	seen := ""
	first := n
	l.setHook(func(box, what string) error {
		if box != "grenier" || what != "relay.json" {
			return nil
		}
		if _, ok := first.f.loadIn(); ok {
			return nil // the commit's own write
		}
		if st, on := first.f.loadMaster(); on {
			mu.Lock()
			if seen == "" {
				seen = st.SecretRotation
			}
			mu.Unlock()
		}
		return nil
	})
	if err := o.f.Handover(boxID(o.f, "grenier")); err != nil {
		t.Fatal(err)
	}
	waitSettled(t, l)
	mu.Lock()
	got := seen
	mu.Unlock()
	if got != "pending" {
		t.Fatalf("master.json said %q when handover-in.json was gone", got)
	}
	l.setHook(nil)
	waitAll(t, "the first renewal", func() bool {
		time.Sleep(100 * time.Millisecond) // on Windows, a read while N renames the file fails the rename
		st, _ := n.f.loadMaster()
		return st.SecretRotation == "done"
	})
	// stopped before it asked: what the file says at its next start
	n.stop()
	st, _ := n.f.loadMaster()
	st.SecretRotation = "pending"
	if err := saveJSON(n.f.masterPath(), st); err != nil {
		t.Fatal(err)
	}
	var before int
	l.relay.set(func(r *fakeRelay) { before = r.rotations })
	n = l.box("grenier", n.ip)
	waitAll(t, "the renewal at the next start", func() bool {
		time.Sleep(100 * time.Millisecond)
		st, _ := n.f.loadMaster()
		var now int
		l.relay.set(func(r *fakeRelay) { now = r.rotations })
		return st.SecretRotation == "done" && now == before+1
	})
}

// N took the role while O could not reach it, and O cancelled: the renewal
// done, O stopped before handover.json said so. At its next start O finishes
// the cancel, even with N answering now: stepping down would leave the relay
// with a secret no box holds.
func TestACancelStoppedAfterTheRenewalStaysCancelled(t *testing.T) {
	l, o, n, _ := fleetOf(t)
	goneAfterCommit(t, l, o, n, true)
	l.reach(n.ip, false)
	l.relay.set(func(r *fakeRelay) { r.rotates = false }) // N's own renewal not done yet: O's comes first
	n = l.box("grenier", n.ip)
	waitAll(t, "N a master", func() bool {
		time.Sleep(100 * time.Millisecond) // on Windows, a read while N renames the file fails the rename
		st, on := n.f.loadMaster()
		return on && st.SecretRotation == "unsupported"
	})
	l.relay.set(func(r *fakeRelay) { r.rotates = true })
	relayWrites, dead := 0, false
	l.setHook(func(box, what string) error {
		if box != "salon" {
			return nil
		}
		if dead {
			return errCut
		}
		if what == "relay.json" {
			relayWrites++
		}
		if what == "handover.json" && relayWrites >= 2 { // the renewal written, not yet in handover.json
			dead = true
			return errCut
		}
		return nil
	})
	if err := o.f.CancelHandover(false); err == nil {
		t.Fatal("the cut cancel said it was done")
	}
	l.mu.Lock()
	stopped := dead
	l.mu.Unlock()
	if !stopped {
		t.Fatal("the cut never came")
	}
	l.setHook(nil)
	l.reach(n.ip, true)
	o = l.restart(o)
	waitAll(t, "the cancel finished", func() bool {
		time.Sleep(100 * time.Millisecond) // on Windows, a read while O renames the file fails the rename
		_, out := o.f.loadOut()
		_, on := o.f.MasterStatus()
		return on && !out
	})
	var secret string
	l.relay.set(func(r *fakeRelay) { secret = r.secret })
	if rs, ok := o.f.loadRelay(); !ok || rs.Secret != secret {
		t.Fatal("O lost the relay's secret")
	}
}

// A probe is answered once the master checked the key again, and never becomes
// a tunnel; a next master that does not answer it is not followed.
func TestAProbeIsAnsweredAndNeverATunnel(t *testing.T) {
	l, o, _, m := fleetOf(t)
	mst, _ := m.f.loadMember()
	o.f.mu.Lock()
	before := o.f.tunnels[mst.BoxID]
	o.f.mu.Unlock()
	conn, _, err := dialTLS(o, mst)
	if err != nil {
		t.Fatal(err)
	}
	conn.WriteJSON(frame{T: "hello", Probe: true})
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	var ack frame
	if err := conn.ReadJSON(&ack); err != nil || ack.T != "probe" {
		t.Fatalf("no answer to the probe: %v %+v", err, ack)
	}
	conn.Close()
	o.f.mu.Lock()
	after := o.f.tunnels[mst.BoxID]
	o.f.mu.Unlock()
	if before == nil || after != before {
		t.Fatal("the probe took the box's tunnel")
	}

	// a master that opens the socket and never answers
	cert, key := makeCert(t, "silent", false, nil, nil)
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/fleet/tunnel", func(w http.ResponseWriter, r *http.Request) {
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		var hello frame
		c.ReadJSON(&hello) //nolint:errcheck
		c.Close()
	})
	srv := httptest.NewUnstartedServer(mux)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{cert.Raw}, PrivateKey: key}}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	l.mu.Lock()
	l.ports["100.64.0.66:443"] = srv.Listener.Addr().String()
	l.mu.Unlock()
	next := NextMaster{URL: "https://100.64.0.66", CertSHA256: Fingerprint(cert), Gen: mst.Gen + 1, Name: "silent"}
	if m.f.follow(context.Background(), mst, next) {
		t.Fatal("followed a master that never confirmed the key")
	}
	if now, _ := m.f.loadMember(); now.MasterURL != mst.MasterURL {
		t.Fatal("member.json moved")
	}
}

// A clear names the next masters it forgets: a notice of a later change of
// master, come before a clear sent earlier, stays.
func TestAClearForgetsOnlyTheNextMastersItNames(t *testing.T) {
	_, _, _, m := fleetOf(t)
	mst, _ := m.f.loadMember()
	next := NextMaster{URL: "https://100.64.0.66", CertSHA256: strings.Repeat("cd", 32), Gen: mst.Gen + 1}
	if err := m.f.takeNext(mst, next); err != nil {
		t.Fatal(err)
	}
	m.f.takeAbort(mst, ctlAbort{Gen: mst.Gen, Upto: mst.Gen})
	if now, _ := m.f.loadMember(); now.Next == nil {
		t.Fatal("a later notice was forgotten")
	}
	m.f.takeAbort(mst, ctlAbort{Gen: mst.Gen, Upto: next.Gen})
	if now, _ := m.f.loadMember(); now.Next != nil {
		t.Fatal("the stale notice stayed")
	}
}

// A post left by an earlier change of master is replaced, not reused: a box
// away is sent to the new master.
func TestAnOldPostIsReplaced(t *testing.T) {
	_, o, n, m := fleetOf(t)
	mID := boxID(o.f, "cave")
	m.stop()
	old := post{NextMaster: NextMaster{URL: "https://100.64.0.66", CertSHA256: strings.Repeat("cd", 32), Gen: 0, Name: "old", Until: o.f.Now().Add(time.Hour)}, Keys: map[string]string{"0123456789abcdef": KeyHash("x")}, Total: 1}
	if err := saveJSON(o.f.postPath(), old); err != nil {
		t.Fatal(err)
	}
	if err := o.f.Handover(boxID(o.f, "grenier")); err != nil {
		t.Fatal(err)
	}
	waitAll(t, "O a box of N", func() bool { _, on := o.f.MasterStatus(); _, out := o.f.loadOut(); return !on && !out })
	p, ok := o.f.loadPost()
	if !ok || p.URL != "https://"+n.ip || p.Keys[mID] == "" {
		t.Fatalf("the post is %+v", p)
	}
}

// A step-down that cannot remove master.json leaves O the master it still is:
// its boxes keep their tunnels until the next try, which ends it.
func TestAStepDownThatCannotRemoveMasterJSONKeepsItsTunnels(t *testing.T) {
	l, o, _, _ := fleetOf(t)
	mID := boxID(o.f, "cave")
	refused := make(chan struct{}, 1)
	l.setHook(func(box, what string) error {
		if box == "salon" && what == "rm master.json" {
			select {
			case refused <- struct{}{}:
			default:
			}
			return errCut
		}
		return nil
	})
	if err := o.f.Handover(boxID(o.f, "grenier")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-refused:
	case <-time.After(15 * time.Second):
		t.Fatal("the step-down never came")
	}
	time.Sleep(300 * time.Millisecond) // a few tries
	o.f.mu.Lock()
	tun := o.f.tunnels[mID]
	o.f.mu.Unlock()
	if tun == nil {
		t.Fatal("O dropped its boxes' tunnels while still the master")
	}
	l.setHook(nil)
	if got := waitSettled(t, l); got != "grenier" {
		t.Fatalf("master is %s", got)
	}
}

// O, not a box of its own fleet, steps down while handover.json cannot be
// removed: it still goes to N as a box of its at once.
func TestAStepDownGoesToNEvenWhenItsFileStays(t *testing.T) {
	l := newLab(t)
	o := l.box("salon", "100.64.0.7")
	if err := o.f.EnableMasterRelay(context.Background(), l.relay.URL); err != nil {
		t.Fatal(err)
	}
	n := l.box("grenier", "100.64.0.8")
	l.enrol(o, n, "grenier")
	waitAll(t, "N on O", func() bool { return allOnline(o.f) })
	nID := boxID(o.f, "grenier")
	l.relay.set(func(r *fakeRelay) {
		r.nodes = []map[string]any{
			{"hostname": "salon", "ip": "100.64.0.7", "online": true},
			{"hostname": "b-" + nID, "ip": "100.64.0.8", "online": true},
		}
	})
	waitAll(t, "N's caps", func() bool { return boxStatus(t, o.f, nID).Caps != nil })
	l.setHook(func(box, what string) error {
		if box == "salon" && what == "rm handover.json" {
			return errCut
		}
		return nil
	})
	if err := o.f.Handover(nID); err != nil {
		t.Fatal(err)
	}
	waitAll(t, "O a box of N", func() bool {
		ms, ok := o.f.loadMember()
		_, on := n.f.MasterStatus()
		return ok && on && online(n.f, ms.BoxID)()
	})
	l.setHook(nil)
}

// O cannot remove its post: it says so, and N keeps it as the post to tell.
func TestAPostThatCannotBeRemovedIsToldAgain(t *testing.T) {
	l, o, n, _ := fleetOf(t)
	l.setHook(func(box, what string) error {
		if box == "salon" && what == "rm moved.json" {
			return errCut
		}
		return nil
	})
	if err := o.f.Handover(boxID(o.f, "grenier")); err != nil {
		t.Fatal(err)
	}
	waitSettled(t, l)
	time.Sleep(300 * time.Millisecond) // the unposts sent
	if _, ok := o.f.loadPost(); !ok {
		t.Fatal("the post went")
	}
	n.f.mu.Lock()
	st, _ := n.f.loadMaster()
	n.f.mu.Unlock()
	if st.PostTo == "" {
		t.Fatal("N stopped telling a post that is still there")
	}
	l.setHook(nil)
	waitAll(t, "the post told again, and gone", func() bool {
		time.Sleep(100 * time.Millisecond) // on Windows, a read while O removes the file fails the removal
		_, ok := o.f.loadPost()
		n.f.mu.Lock()
		st, _ := n.f.loadMaster()
		n.f.mu.Unlock()
		return !ok && st.PostTo == ""
	})
}

// A commit taken up again after a failed step keeps master.json as it is now,
// boxes' hellos included: it is not written again.
func TestACommitTakenUpAgainDoesNotRewriteMasterJSON(t *testing.T) {
	l, o, n, _ := fleetOf(t)
	first := n
	refused, rewrote := 0, false
	l.setHook(func(box, what string) error {
		if box != "grenier" {
			return nil
		}
		if what == "member.json" {
			if in, ok := first.f.loadIn(); ok && in.Step == "committing" && refused < 2 {
				refused++
				return errCut
			}
		}
		if what == "master.json" && refused > 0 {
			rewrote = true
		}
		return nil
	})
	if err := o.f.Handover(boxID(o.f, "grenier")); err != nil {
		t.Fatal(err)
	}
	waitSettled(t, l)
	l.mu.Lock()
	r, w := refused, rewrote
	l.hook = nil
	l.mu.Unlock()
	if r < 2 || w {
		t.Fatalf("%d refusals, master.json written again: %v", r, w)
	}
}

// A box that joined with a code carrying no fleet id is told to get a new code,
// not that the order is for another fleet.
func TestABoxWithoutAFleetIDAsksForANewCode(t *testing.T) {
	_, _, n, m := fleetOf(t)
	nst, _ := n.f.loadMember()
	mst, _ := m.f.loadMember()
	boxes := []Box{{ID: nst.BoxID, KeyHash: KeyHash(nst.Key), Self: true}, {ID: mst.BoxID, KeyHash: KeyHash(mst.Key)}}
	old := nst
	old.FleetID = ""
	res, _ := n.f.obey(old, frame{T: "ctl", Op: "prepare", Body: mustJSON(t, ctlPrepare{Hid: "h1", Gen: nst.Gen + 1, From: mst.BoxID, Relay: nst.Relay, FleetID: "", Boxes: boxes})})
	if res.Status != http.StatusConflict || !strings.Contains(string(res.Body), "new code") {
		t.Fatalf("%d %s", res.Status, res.Body)
	}
}

// The role goes to N and comes back to O: O reads its boxes' backups again,
// none of them is left as gone from its first time as master.
func TestAMasterAgainReadsItsBoxesBackups(t *testing.T) {
	l, o, n, _ := fleetOf(t)
	mID := boxID(o.f, "cave")
	if err := o.f.Handover(boxID(o.f, "grenier")); err != nil {
		t.Fatal(err)
	}
	if got := waitSettled(t, l); got != "grenier" {
		t.Fatalf("master is %s", got)
	}
	oID := boxID(n.f, "salon")
	waitAll(t, "O's caps on N", func() bool { return boxStatus(t, n.f, oID).Caps != nil })
	if err := n.f.Handover(oID); err != nil {
		t.Fatal(err)
	}
	if got := waitSettled(t, l); got != "salon" {
		t.Fatalf("master is %s", got)
	}
	o.f.backupMu.Lock()
	gone := o.f.backupGone[mID]
	o.f.backupMu.Unlock()
	if gone {
		t.Fatal("M is still gone for O's backups")
	}
}

// A backup poll O started as master, whose answer comes only once the role went
// to N and back to O, is dropped: it read the boxes of an earlier time. A poll
// of O's present time is kept.
func TestABackupPollOfAnEarlierTenureIsDropped(t *testing.T) {
	l, o, n, _ := fleetOf(t)
	mID := boxID(o.f, "cave")
	old := o.f.tenureNow() // the poll starts here...
	if err := o.f.Handover(boxID(o.f, "grenier")); err != nil {
		t.Fatal(err)
	}
	if got := waitSettled(t, l); got != "grenier" {
		t.Fatalf("master is %s", got)
	}
	oID := boxID(n.f, "salon")
	waitAll(t, "O's caps on N", func() bool { return boxStatus(t, n.f, oID).Caps != nil })
	if err := n.f.Handover(oID); err != nil {
		t.Fatal(err)
	}
	if got := waitSettled(t, l); got != "salon" {
		t.Fatalf("master is %s", got)
	}
	marker := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	answer := BoxBackups{BoxID: mID, Name: "cave", Online: true, PolledAt: marker, State: "ok", Couples: []Couple{}}
	o.f.keepPolled(answer, old) // ...and its answer comes now
	o.f.backupMu.Lock()
	got, kept := o.f.backups[mID]
	o.f.backupMu.Unlock()
	if kept && got.PolledAt.Equal(marker) {
		t.Fatal("an answer of O's earlier time as master was kept")
	}
	o.f.keepPolled(answer, o.f.tenureNow())
	o.f.backupMu.Lock()
	got = o.f.backups[mID]
	o.f.backupMu.Unlock()
	if !got.PolledAt.Equal(marker) {
		t.Fatal("an answer of O's present time was dropped")
	}
}

// A handover write whose folder cannot be synced fails: the commit that would
// follow O's "committed" never leaves, the change of master stops with nothing
// changed, and N never takes the role.
func TestAFolderThatCannotBeSyncedStopsTheHandover(t *testing.T) {
	_, o, n, _ := fleetOf(t)
	var commits atomic.Int32
	o.f.setSyncDir(func(dir string) error {
		if h, ok := o.f.loadOut(); ok && h.Step == "committed" {
			commits.Add(1)
			return errors.New("injected sync failure")
		}
		return nil
	})
	if err := o.f.Handover(boxID(o.f, "grenier")); err != nil {
		t.Fatal(err)
	}
	waitAll(t, "the change of master to stop", func() bool {
		time.Sleep(100 * time.Millisecond)
		_, out := o.f.loadOut()
		return commits.Load() > 0 && !out
	})
	if _, on := o.f.MasterStatus(); !on {
		t.Fatal("O let the role go")
	}
	time.Sleep(300 * time.Millisecond)
	if _, on := n.f.MasterStatus(); on {
		t.Fatal("N took the role though O's commit was never synced")
	}
	if in, ok := n.f.loadIn(); ok && in.Step == "committing" {
		t.Fatal("N got the commit")
	}
}

// syncDir fails on a folder it cannot open: a write never goes on past it.
func TestSyncDirFailsOnAMissingFolder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows cannot sync a folder")
	}
	if err := syncDir(filepath.Join(t.TempDir(), "gone")); err == nil {
		t.Fatal("a folder that cannot be opened synced")
	}
	if err := syncDir(t.TempDir()); err != nil {
		t.Fatal(err)
	}
}

// A cancel whose relay kept the secret but whose box could not drop the secret
// it proposed does not end on it: it says so, keeps trying, and checks N again
// once the proposed secret is gone, before it ends.
func TestACancelThatCannotDropItsProposedSecretChecksNAgain(t *testing.T) {
	l, o, n, _ := fleetOf(t)
	goneAfterCommit(t, l, o, n, false)
	l.relay.set(func(r *fakeRelay) { r.rotates = false })
	relayWrites := 0
	l.setHook(func(box, what string) error {
		if box == "salon" && what == "relay.json" {
			if relayWrites++; relayWrites > 1 { // the proposal is written, dropping it fails
				return errors.New("injected write failure")
			}
		}
		return nil
	})
	err := o.f.CancelHandover(true)
	if err == nil || errors.Is(err, ErrRelayNoRotation) || !strings.Contains(err.Error(), "could not record it") {
		t.Fatalf("got %v", err)
	}
	if rs, _ := o.f.loadRelay(); rs.NextSecret == "" {
		t.Fatal("the proposed secret was dropped though its write failed")
	}
	if h, ok := o.f.loadOut(); !ok || h.Step != "cancelling" {
		t.Fatalf("the cancel is %+v", h)
	}
	l.mu.Lock()
	before := l.dials[n.ip]
	l.mu.Unlock()
	l.setHook(nil)
	waitAll(t, "the cancel to end", func() bool {
		time.Sleep(100 * time.Millisecond) // on Windows, a read while O renames the file fails the rename
		_, out := o.f.loadOut()
		return !out
	})
	if rs, _ := o.f.loadRelay(); rs.NextSecret != "" {
		t.Fatal("next_secret kept after a sure refusal")
	}
	l.mu.Lock()
	after := l.dials[n.ip]
	l.mu.Unlock()
	if after == before {
		t.Fatal("the cancel ended without checking N once the proposed secret was gone")
	}
	if _, on := o.f.MasterStatus(); !on {
		t.Fatal("O is not the master")
	}
}

// An alert of a poll goes out whole before the tenure it was checked in ends,
// and none of an ended tenure goes out after.
func TestABackupAlertAndAChangeOfTenureDoNotCross(t *testing.T) {
	f := New(t.TempDir())
	inside, release := make(chan struct{}), make(chan struct{})
	var sent atomic.Int32
	f.BackupProblem = func(key, sentence string, problem bool) {
		if sent.Add(1) == 1 {
			close(inside)
			<-release
		}
	}
	failed := func(tenure int) BoxBackups {
		return BoxBackups{BoxID: "b1", Name: "cave", Online: true, State: "failed", tenure: tenure, Couples: []Couple{{App: "app", Destination: "dest", State: "failed"}}}
	}
	old := f.tenureNow()
	go func() { b := failed(old); f.alertBackups(&b) }()
	<-inside
	changed := make(chan struct{})
	go func() { f.newTenure(); close(changed) }()
	select {
	case <-changed:
		t.Fatal("the tenure changed while one of its alerts went out")
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	<-changed
	b := failed(old)
	f.alertBackups(&b)
	if n := sent.Load(); n != 1 {
		t.Fatalf("%d alerts went out, one of them of an ended tenure", n)
	}
}

// bareOf stops box b and gives a Fleet on its disk that runs nothing on its own
// (no watch): what a test calls is all that asks the relay.
func bareOf(l *lab, b *labBox) *Fleet {
	b.stop()
	f := New(b.root)
	f.Gateway = b.f.Gateway
	f.Hostname = b.f.Hostname
	f.Log = b.f.Log
	f.Net = b.f.Net
	f.RelayAPI.HTTP = l.relay.Client()
	return f
}

// secretAsks counts the renewals asked of the fake relay, answered or not.
func secretAsks(l *lab) int {
	n := 0
	for _, c := range l.relay.seenCalls() {
		if strings.HasSuffix(c, "/secret") {
			n++
		}
	}
	return n
}

// A box taking the role back whose handover-in.json goes but whose folder then
// fails to sync still does what taking the role means: its boxes' backups are
// read again, as nothing would run it later.
func TestARoleTakenWithAnUnsyncedLastRemovalStillTakesEffect(t *testing.T) {
	l, o, n, _ := fleetOf(t)
	mID := boxID(o.f, "cave")
	if err := o.f.Handover(boxID(o.f, "grenier")); err != nil {
		t.Fatal(err)
	}
	if got := waitSettled(t, l); got != "grenier" {
		t.Fatalf("master is %s", got)
	}
	var failed atomic.Bool
	o.f.setSyncDir(func(dir string) error {
		_, in := o.f.loadIn()
		if _, err := os.Stat(o.f.masterPath()); err == nil && !in && failed.CompareAndSwap(false, true) {
			return errors.New("injected sync failure")
		}
		return nil
	})
	oID := boxID(n.f, "salon")
	waitAll(t, "O's caps on N", func() bool { return boxStatus(t, n.f, oID).Caps != nil })
	if err := n.f.Handover(oID); err != nil {
		t.Fatal(err)
	}
	if got := waitSettled(t, l); got != "salon" {
		t.Fatalf("master is %s", got)
	}
	if !failed.Load() {
		t.Fatal("the sync failure was never injected")
	}
	o.f.backupMu.Lock()
	gone := o.f.backupGone[mID]
	o.f.backupMu.Unlock()
	if gone {
		t.Fatal("M is still gone for O's backups")
	}
}

// No renewal of the secret while a commit this box took is unfinished, nor
// while it cannot be told whether one is: the commit still needs the secret it
// carried. The box runs no watch: each call is the only one asking.
func TestNoRenewalWhileAnIncomingCommitIsUnfinished(t *testing.T) {
	l, o, _, _ := fleetOf(t)
	l.relay.set(func(r *fakeRelay) { r.rotates = true })
	f := bareOf(l, o)
	if err := os.Mkdir(f.handoverInPath(), 0o700); err != nil { // there, and unreadable
		t.Fatal(err)
	}
	st, _ := f.loadMaster()
	st.SecretRotation = "pending"
	if err := f.saveMaster(st); err != nil {
		t.Fatal(err)
	}
	before := secretAsks(l)
	f.rotateSecret()
	if secretAsks(l) != before {
		t.Fatal("the secret was renewed while an incoming commit might need it")
	}
	if err := os.Remove(f.handoverInPath()); err != nil {
		t.Fatal(err)
	}
	f.rotateSecret()
	if secretAsks(l) != before+1 {
		t.Fatal("no renewal once the commit was surely finished")
	}
}

// A secret proposed by an earlier try is synced before the relay is asked for
// it: while its folder cannot be synced, the relay is not asked. The box runs
// no watch: each call is the only one asking.
func TestAKeptProposalIsSyncedBeforeTheRelayIsAsked(t *testing.T) {
	l, o, _, _ := fleetOf(t)
	l.relay.set(func(r *fakeRelay) { r.rotates = true })
	f := bareOf(l, o)
	f.setSyncDir(func(string) error { return errors.New("injected sync failure") })
	rs, _ := f.loadRelay()
	next, _, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	rs.NextSecret = next
	if err := saveJSON(f.relayPath(), rs); err != nil {
		t.Fatal(err)
	}
	st, _ := f.loadMaster()
	st.SecretRotation = "failed"
	if err := saveJSON(f.masterPath(), st); err != nil {
		t.Fatal(err)
	}
	before := secretAsks(l)
	f.rotateSecret()
	if secretAsks(l) != before {
		t.Fatal("the relay was asked for a proposal never synced")
	}
	f.setSyncDir(nil)
	f.rotateSecret()
	if secretAsks(l) != before+1 {
		t.Fatal("the relay was not asked once the proposal was synced")
	}
	if rs, _ := f.loadRelay(); rs.Secret != next {
		t.Fatal("the renewal did not use the kept proposal")
	}
}

// A post already gone is acknowledged once its removal is synced: while its
// folder cannot be synced, the unpost is refused and told again.
func TestAPostAlreadyGoneIsSyncedBeforeItsAck(t *testing.T) {
	_, _, n, _ := fleetOf(t)
	n.f.setSyncDir(func(string) error { return errors.New("injected sync failure") })
	if err := n.f.takeUnpost(MemberState{}, ctlUnpost{}); err == nil {
		t.Fatal("a removal never synced was acknowledged")
	}
	n.f.setSyncDir(nil)
	if err := n.f.takeUnpost(MemberState{}, ctlUnpost{}); err != nil {
		t.Fatal(err)
	}
}

// While O cannot remove handover.json, each try of that clean-up leaves O's
// session to N alone: the role went once, the box does not leave N again.
func TestACleanUpTriedAgainKeepsTheSessionToN(t *testing.T) {
	l, o, n, _ := fleetOf(t)
	var refuse atomic.Bool
	refuse.Store(true)
	l.setHook(func(box, what string) error {
		if box == "salon" && what == "rm handover.json" && refuse.Load() {
			return errCut
		}
		return nil
	})
	if err := o.f.Handover(boxID(o.f, "grenier")); err != nil {
		t.Fatal(err)
	}
	waitAll(t, "O a box of N", func() bool {
		_, on := o.f.MasterStatus()
		return !on && boxStatus(t, n.f, boxID(n.f, "salon")).Online
	})
	l.mu.Lock()
	before := l.dials[n.ip]
	l.mu.Unlock()
	time.Sleep(10 * handoverRetry) // ten tries of the clean-up
	l.mu.Lock()
	after := l.dials[n.ip]
	l.mu.Unlock()
	if after-before > 3 { // M's own session counts too
		t.Fatalf("O dialled N %d times while its clean-up was tried again", after-before)
	}
	refuse.Store(false)
	waitAll(t, "handover.json gone", func() bool {
		time.Sleep(100 * time.Millisecond) // on Windows, a read while O removes the file fails the removal
		_, out := o.f.loadOut()
		return !out
	})
}

// A post that is there but cannot be read is not acknowledged: which post it is
// is not known, so the new master tells it again.
func TestAPostThatCannotBeReadIsNotAcknowledged(t *testing.T) {
	_, _, n, _ := fleetOf(t)
	if err := os.Mkdir(n.f.postPath(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := n.f.takeUnpost(MemberState{}, ctlUnpost{}); err == nil {
		t.Fatal("a post that cannot be read was acknowledged")
	}
}

// A cancel whose handover.json goes but whose folder then fails to sync still
// ends as a cancel, its status said and its aborts sent (they follow the
// status), as no later try finds a record to finish it from.
func TestACancelWithAnUnsyncedLastRemovalStillEnds(t *testing.T) {
	l, o, n, _ := fleetOf(t)
	goneAfterCommit(t, l, o, n, false)
	var armed atomic.Bool
	o.f.setSyncDir(func(string) error {
		if armed.Load() && absent(o.f.handoverPath()) && armed.CompareAndSwap(true, false) {
			return errors.New("injected sync failure")
		}
		return nil
	})
	armed.Store(true)
	if err := o.f.CancelHandover(false); err == nil || !strings.Contains(err.Error(), "injected sync failure") {
		t.Fatalf("got %v", err)
	}
	o.f.ho.mu.Lock()
	ended := o.f.ho.ended
	o.f.ho.mu.Unlock()
	if ended != "cancelled" {
		t.Fatalf("the change of master ended %q", ended)
	}
	if _, out := o.f.loadOut(); out {
		t.Fatal("handover.json is back")
	}
}

// A step-down tried again once the role went only removes its own record: no
// post, relay or member write of an earlier time over what came since.
func TestAStepDownTriedAgainOnlyRemovesItsRecord(t *testing.T) {
	l, o, n, _ := fleetOf(t)
	var refuse atomic.Bool
	var later atomic.Int32
	refuse.Store(true)
	l.setHook(func(box, what string) error {
		if box != "salon" {
			return nil
		}
		if what == "rm handover.json" && refuse.Load() {
			return errCut
		}
		// the step-down's own writes; moved.json changes as the boxes follow (unpost)
		if _, on := o.f.loadMaster(); !on && (what == "rm relay.json" || what == "member.json") {
			later.Add(1)
		}
		return nil
	})
	if err := o.f.Handover(boxID(o.f, "grenier")); err != nil {
		t.Fatal(err)
	}
	waitAll(t, "O a box of N", func() bool {
		_, on := o.f.MasterStatus()
		return !on && boxStatus(t, n.f, boxID(n.f, "salon")).Online
	})
	base := later.Load()
	time.Sleep(10 * handoverRetry) // ten tries of the clean-up
	if got := later.Load() - base; got > 0 {
		t.Fatalf("%d writes of the step-down tried again", got)
	}
	refuse.Store(false)
	waitAll(t, "handover.json gone", func() bool {
		time.Sleep(100 * time.Millisecond)
		_, out := o.f.loadOut()
		return !out
	})
}

// No box is served while the master role is taken but not finished: the old
// master's check that N has the role is refused until it is.
func TestNoBoxIsServedWhileTheRoleIsNotFinished(t *testing.T) {
	_, o, _, m := fleetOf(t)
	mst, _ := m.f.loadMember()
	m.stop()
	if err := saveJSON(o.f.handoverInPath(), handoverIn{Hid: "h9", Step: "committing"}); err != nil {
		t.Fatal(err)
	}
	if conn, resp, err := dialTLS(o, mst); err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		if conn != nil {
			conn.Close()
		}
		t.Fatalf("served while the role is not finished: %v", err)
	}
	if err := os.Remove(o.f.handoverInPath()); err != nil {
		t.Fatal(err)
	}
	conn, _, err := dialTLS(o, mst)
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
}

// leaveRole ends the tenure and hands the tunnels over when master.json is
// gone, its folder synced or not, and keeps both when it is still there; it
// waits for a backup alert going out, so none of the role left goes out after.
func TestLeavingTheRoleEndsTheTenureOnceTheFileIsGone(t *testing.T) {
	f := New(t.TempDir())
	f.tunnels = map[string]*tunnel{"b1": nil}
	t0 := f.tenureNow()
	if tunnels, err := f.leaveRole(func() error { return errors.New("cannot remove") }); tunnels != nil || err == nil || f.tenureNow() != t0 || len(f.tunnels) != 1 {
		t.Fatal("a master.json still there ended the role")
	}
	tunnels, err := f.leaveRole(func() error { return fmt.Errorf("%w: sync", errUnsynced) })
	if len(tunnels) != 1 || !errors.Is(err, errUnsynced) || f.tenureNow() == t0 || len(f.tunnels) != 0 {
		t.Fatal("a master.json gone, its folder not synced, did not end the role")
	}
	inside, release := make(chan struct{}), make(chan struct{})
	f.BackupProblem = func(string, string, bool) { close(inside); <-release }
	b := BoxBackups{BoxID: "b1", Name: "cave", Online: true, State: "failed", tenure: f.tenureNow(), Couples: []Couple{{App: "app", Destination: "dest", State: "failed"}}}
	go f.alertBackups(&b)
	<-inside
	left := make(chan struct{})
	go func() { f.leaveRole(func() error { return nil }); close(left) }() //nolint:errcheck // the order is what is checked
	select {
	case <-left:
		t.Fatal("the role was left while one of its alerts went out")
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	<-left
}

// A step-down that cannot read master.json does not take the role as gone: it
// tries again, and finishes once the file reads again.
func TestAStepDownThatCannotReadMasterJSONTriesAgain(t *testing.T) {
	l, o, _, _ := fleetOf(t)
	var refuse atomic.Bool
	refused := make(chan struct{}, 1)
	refuse.Store(true)
	l.setHook(func(box, what string) error {
		if box == "salon" && what == "rm master.json" && refuse.Load() {
			select {
			case refused <- struct{}{}:
			default:
			}
			return errCut
		}
		return nil
	})
	if err := o.f.Handover(boxID(o.f, "grenier")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-refused:
	case <-time.After(15 * time.Second):
		t.Fatal("the step-down never came")
	}
	// master.json there, but unreadable: in its place a folder, the file kept aside
	aside := o.f.masterPath() + ".aside"
	o.f.mu.Lock()
	err := os.Rename(o.f.masterPath(), aside)
	if err == nil {
		err = os.Mkdir(o.f.masterPath(), 0o700)
	}
	o.f.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	refuse.Store(false)
	time.Sleep(10 * handoverRetry) // ten tries of the step-down
	if !exists(t, o.f.handoverPath()) {
		t.Fatal("the step-down took an unreadable master.json as gone")
	}
	o.f.mu.Lock()
	err = os.Remove(o.f.masterPath())
	if err == nil {
		err = os.Rename(aside, o.f.masterPath())
	}
	o.f.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	waitAll(t, "the step-down done", func() bool {
		time.Sleep(100 * time.Millisecond) // on Windows, a read while O removes the file fails the removal
		_, on := o.f.MasterStatus()
		return !on && !exists(t, o.f.handoverPath())
	})
}

// A step-down whose last removal of handover.json is done but unsynced ends
// its run at the next try: the box can start another change of master.
func TestAStepDownWithAnUnsyncedLastRemovalEnds(t *testing.T) {
	l, o, _, _ := fleetOf(t)
	var armed atomic.Bool
	armed.Store(true)
	o.f.setSyncDir(func(string) error {
		if absent(o.f.handoverPath()) && absent(o.f.masterPath()) && armed.CompareAndSwap(true, false) {
			return errors.New("injected sync failure")
		}
		return nil
	})
	if err := o.f.Handover(boxID(o.f, "grenier")); err != nil {
		t.Fatal(err)
	}
	if got := waitSettled(t, l); got != "grenier" {
		t.Fatalf("master is %s", got)
	}
	waitAll(t, "the run over", func() bool {
		o.f.ho.mu.Lock()
		defer o.f.ho.mu.Unlock()
		return !o.f.ho.running
	})
	if armed.Load() {
		t.Fatal("the sync failure was never injected")
	}
}

// N, master now, keeps the fleet as it is until O became a box of it: no
// disable, relay change or new change of master, each refused as a change of
// master under way, in words that say to wait. Once O followed, the guard lifts.
func TestNWaitsForTheOldMasterBeforeLeavingTheFleet(t *testing.T) {
	l, o, n, _ := fleetOf(t)
	var hold atomic.Bool
	hold.Store(true)
	l.setHook(func(box, what string) error {
		if box == "salon" && what == "handover.json" && hold.Load() {
			if _, on := n.f.MasterStatus(); on {
				return errCut // O never records the step-down: it stays behind
			}
		}
		return nil
	})
	if err := o.f.Handover(boxID(o.f, "grenier")); err != nil {
		t.Fatal(err)
	}
	waitAll(t, "N the master, O behind", func() bool { return n.f.oldMasterBehind() })
	for name, call := range map[string]func() error{
		"disable":        n.f.DisableMaster,
		"relay change":   func() error { return n.f.ChangeRelay(context.Background(), l.relay.URL) },
		"another change": func() error { return n.f.Handover(boxID(n.f, "cave")) },
	} {
		err := call()
		if !errors.Is(err, ErrHandoverPending) || !strings.Contains(err.Error(), "wait until the old master") {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if _, on := n.f.MasterStatus(); !on {
		t.Fatal("N is no longer the master")
	}
	hold.Store(false)
	if got := waitSettled(t, l); got != "grenier" {
		t.Fatalf("master is %s", got)
	}
	waitAll(t, "the guard lifted", func() bool { return !n.f.oldMasterBehind() })
}

// A box following its next master while that master has not finished taking
// the role is refused, and stays where it is; once the role is taken, it moves.
func TestAFollowDuringTheNewMastersCommitIsRefused(t *testing.T) {
	_, o, _, m := fleetOf(t)
	mst, _ := m.f.loadMember()
	m.stop()
	if err := saveJSON(o.f.handoverInPath(), handoverIn{Hid: "h9", Step: "committing"}); err != nil {
		t.Fatal(err)
	}
	next := NextMaster{URL: "https://" + o.ip, CertSHA256: o.fp(), Gen: mst.Gen + 1, Name: "salon"}
	if m.f.follow(context.Background(), mst, next) {
		t.Fatal("a box followed a master that has not finished taking the role")
	}
	if cur, _ := m.f.loadMember(); cur.Gen != mst.Gen {
		t.Fatal("the box recorded a move it was refused")
	}
	if err := os.Remove(o.f.handoverInPath()); err != nil {
		t.Fatal(err)
	}
	if !m.f.follow(context.Background(), mst, next) {
		t.Fatal("the box did not follow once the role was taken")
	}
}

// A box refused by its master (401) waits refusedWait, but a poke, what
// finishing the role does, ends that wait at once.
func TestARefusedBoxComesBackAtThePoke(t *testing.T) {
	_, o, _, m := fleetOf(t)
	mID := boxID(o.f, "cave")
	rw := refusedWait
	refusedWait = time.Hour // only the poke can end it within the test
	t.Cleanup(func() { refusedWait = rw })
	if err := saveJSON(o.f.handoverInPath(), handoverIn{Hid: "h9", Step: "committing"}); err != nil {
		t.Fatal(err)
	}
	o.f.mu.Lock()
	tn := o.f.tunnels[mID]
	o.f.mu.Unlock()
	if tn == nil {
		t.Fatal("M has no tunnel")
	}
	tn.close()
	waitAll(t, "M refused", func() bool {
		ms, _ := m.f.MemberStatus()
		return ms.LastError == refusedByMaster
	})
	time.Sleep(200 * time.Millisecond) // in its refusedWait now
	if err := os.Remove(o.f.handoverInPath()); err != nil {
		t.Fatal(err)
	}
	m.f.pokeMember()
	waitAll(t, "M back on O", func() bool { return boxStatus(t, o.f, mID).Online })
}

// setSyncDir sets the sync hook of a box that may be running: its goroutines read it.
func (f *Fleet) setSyncDir(fn func(string) error) {
	if fn == nil {
		f.syncDir.Store(nil)
		return
	}
	f.syncDir.Store(&fn)
}
