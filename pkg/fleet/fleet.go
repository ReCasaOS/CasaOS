// Package fleet lets one box be the master of the owner's other boxes: each
// member keeps an outbound tunnel to the master, and the master relays an
// allow-listed set of each box's own API routes so one dashboard sees and
// acts on all of them.
package fleet

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ReCasaOS/CasaOS-Common/utils/constants"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"go.uber.org/zap"
)

// Fleet holds both roles of one box. Its func fields are what main wires and
// tests replace.
type Fleet struct {
	Root        string                                 // "/" on a box; a temp dir in tests
	RuntimePath func() string                          // where internal.secret lives
	Now         func() time.Time                       // the clock of what is recorded
	Log         func(msg string, err error)            // one line when a file cannot be read
	Gateway     func() (GatewayInfo, error)            // where this box's gateway listens
	Hostname    func() (string, error)                 // this box's name, said in the hello
	Version     func() string                          // this box's ReCasaOS version, said in the hello
	Offline     func(boxID, name string, offline bool) // the alerts hub's hook: a box gone, or back
	Net         Net                                    // the private network; nil in New: callers go through PrivateNet
	Swarm       SwarmEngine                            // the box's Docker engine, for the fleet's cluster (swarm.go)
	LocalAddrs  func() ([]net.Addr, error)             // this box's own addresses: the cluster's local address is one of them
	RelayAPI    *RelayClient                           // the relay's enrolment API; boxkey.json in the state directory
	call        boxCaller                              // how the backup poller asks a box: Relay, replaced by tests

	// OnLeavingRelay is called just before this box leaves its relay, while it can still sign a call to it; nil in New.
	OnLeavingRelay func()

	// BackupProblem is the alerts hub's hook: a box's backup problem, raised at every pass while it lasts, or resolved.
	BackupProblem func(key, sentence string, problem bool)
	Notifies      func() bool // whether the hub would send a Fleet alert anywhere: said by the page, never asked by the poller

	mu      sync.Mutex         // master.json, member.json and tunnels
	swarmMu sync.Mutex         // one change of the cluster at a time, on a master or a member: swarm.json, swarm-accept.json; taken after relayMu, before mu
	relayMu sync.Mutex         // one master enable, disable, relay change or box enrolment/removal at a time; relay.json and master.json's relay fields written only under it; its network calls run outside mu
	tunnels map[string]*tunnel // the live tunnel of each box, by id
	linked  map[string]error   // per box id: nil = its key is linked at the relay, else the last SetBoxKey error (under mu)
	restart chan struct{}      // poked when member.json changes
	m       memberState        // what the member loop reports
	offline map[string]bool    // the boxes an offline alert is up for
	started time.Time          // when the offline watch first ran: its grace period starts here
	local   *http.Client       // how a member reaches its own gateway
	jr      journal            // the master's journal (journal.go)
	queue   queue              // the actions that wait for a box (queue.go)

	backupMu sync.Mutex            // the backup snapshots only, never mu
	backups  map[string]BoxBackups // the last answer of each box, by id; in memory only
	// backupProblems are the alerts raised since the master started, by key, each with its resolution
	backupProblems map[string]string
	backupGone     map[string]bool // the boxes removed: a poll on its way stores and says nothing
	backupTenure   int             // counts this box's changes of role: a poll started in an earlier one stores and says nothing
	tenureMu       sync.RWMutex    // a poll's alerts go out under it read; a change of tenure takes it whole
	backupWake     chan string     // a box to poll soon: its tunnel just attached
	// the master polls its online boxes every backupEvery, the first time backupFirst after it
	// starts (its tunnels come back meanwhile), and a box backupSettle after its tunnel attached
	backupEvery, backupFirst, backupSettle time.Duration

	ho handoverRun // the change of master this box runs, when it gives the role (handover.go)
	// dialNet, when a test sets it, opens the connection of a tunnel dial; the system's otherwise
	dialNet func(ctx context.Context, network, addr string) (net.Conn, error)
	// cut, when a test sets it, is asked before each write of a handover: an error stops there, as a crash would
	cut func(what string) error
	// syncDir, when a test sets it, syncs a folder after a handover write, in place of the system's
	syncDir atomic.Pointer[func(dir string) error]
}

// New makes a Fleet rooted at root, with the box's defaults.
func New(root string) *Fleet {
	f := &Fleet{
		Root:        root,
		RuntimePath: func() string { return constants.DefaultRuntimePath },
		Now:         time.Now,
		Log:         func(msg string, err error) { logger.Error(msg, zap.Error(err)) },
		Gateway: func() (GatewayInfo, error) {
			return ReadGatewayINI("/etc/casaos/gateway.ini", constants.DefaultDataPath)
		},
		Hostname:   os.Hostname,
		Version:    func() string { return "" },
		Offline:    func(string, string, bool) {},
		RelayAPI:   &RelayClient{Dir: filepath.Join(root, StateDir)},
		Swarm:      newDockerEngine(filepath.Join(root, "/var/run/docker.sock")),
		LocalAddrs: net.InterfaceAddrs,
		offline:    map[string]bool{},
		tunnels:    map[string]*tunnel{},
		linked:     map[string]error{},
		restart:    make(chan struct{}, 1),
		// The box's own gateway over loopback: its self-signed certificate is not
		// for 127.0.0.1, and nothing leaves the box. A redirect is not followed:
		// it is returned as it is, so the internal secret never leaves loopback.
		local: &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			Transport:     &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: true}}, //nolint:gosec // see above
		},

		BackupProblem: func(string, string, bool) {},
		Notifies:      func() bool { return false },
		backupWake:    make(chan string, 16),
		backupEvery:   5 * time.Minute,
		backupFirst:   10 * time.Second,
		backupSettle:  2 * time.Second,
	}
	f.call = func(ctx context.Context, boxID, method, path string) (Response, error) {
		return f.Relay(ctx, boxID, method, path, "", "", nil)
	}
	return f
}

// Default is this box's fleet, wired by main.
var Default = New("/")

// pokeMember tells the member loop that member.json changed.
func (f *Fleet) pokeMember() {
	select {
	case f.restart <- struct{}{}:
	default:
	}
}
