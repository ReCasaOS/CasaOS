package fleet

import "time"

// frame is one message of the tunnel: the member's hello, the master's req and
// ctl, the member's res. Bodies travel base64 (encoding/json does it for []byte).
// Only the master sends req and ctl frames; a member only ever sends hello and
// res. A ctl frame is an order about the fleet itself (handover.go), never a
// route of the box: it arrives only in the tunnel the member dialed to its
// pinned master.
type frame struct {
	T         string            `json:"t"` // "hello" | "req" | "ctl" | "res"
	ID        string            `json:"id,omitempty"`
	Hostname  string            `json:"hostname,omitempty"`   // hello
	Version   string            `json:"version,omitempty"`    // hello
	WebScheme string            `json:"web_scheme,omitempty"` // hello: the dashboard's scheme
	WebPort   string            `json:"web_port,omitempty"`   // hello: and port
	BoxKey    string            `json:"box_key,omitempty"`    // hello: the box's public key, base64url raw ed25519; only over a relay
	NodeID    string            `json:"node_id,omitempty"`    // hello: the box's node id on the relay's private network
	Caps      []string          `json:"caps,omitempty"`       // hello: what the box's core can do (CapHandover, CapSwarm)
	Probe     bool              `json:"probe,omitempty"`      // hello: a box checking a next master took its key, not following it yet
	NextGen   int               `json:"next_gen,omitempty"`   // hello: the gen of the next master the box keeps, 0 none
	Op        string            `json:"op,omitempty"`         // ctl: prepare | next | commit | abort | unpost; its fields travel in Body
	Method    string            `json:"method,omitempty"`     // req
	Path      string            `json:"path,omitempty"`       // req
	Query     string            `json:"query,omitempty"`      // req
	Headers   map[string]string `json:"headers,omitempty"`    // req and res
	Body      []byte            `json:"body,omitempty"`       // req and res
	Status    int               `json:"status,omitempty"`     // res
}

// maxFrame bounds one message: a MaxBody body in base64, and room for the rest.
const maxFrame = MaxBody/3*4 + 64<<10

const (
	pingEvery   = 30 * time.Second
	readWait    = 60 * time.Second
	writeWait   = 10 * time.Second
	helloWait   = 10 * time.Second
	maxInFlight = 16
	maxName     = 255 // a hostname or version from a hello is cut here
)
