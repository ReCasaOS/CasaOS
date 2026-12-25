package fleet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// SwarmEngine is what the cluster needs of the box's Docker engine. dockerEngine
// speaks its API on the local socket, as telemetry does: a join token travels in
// a request body, never on a command line, which every local user can read.
type SwarmEngine interface {
	Probe(ctx context.Context) (EngineInfo, error)
	Init(ctx context.Context, addr string) (nodeID string, err error)
	WorkerToken(ctx context.Context) (clusterID, token string, err error)
	RotateTokens(ctx context.Context) error
	Join(ctx context.Context, addr, remote, token string) error
	Leave(ctx context.Context, force bool) error
	Nodes(ctx context.Context) ([]EngineNode, error)
	UpdateNode(ctx context.Context, id string, change func(*NodeSpec)) error
	RemoveNode(ctx context.Context, id string) error
	RecreateIngress(ctx context.Context, mtu string) error
}

// EngineInfo is what the box's engine says of itself.
type EngineInfo struct {
	Podman    bool   // the socket is Podman's: it has no swarm (GET /swarm answers 404)
	State     string // Swarm.LocalNodeState: inactive, pending, active, error, locked
	NodeID    string
	ClusterID string // a manager's only: a worker's engine does not say it
	Manager   bool   // Swarm.ControlAvailable
	Arch      string // Architecture, as the engine says it (x86_64, aarch64...)
}

// EngineNode is one node of the cluster, as a manager lists it.
type EngineNode struct {
	ID           string
	Version      uint64
	Spec         NodeSpec
	Hostname     string
	Arch         string
	Engine       string // Docker Engine version, "" when unknown
	State        string // ready, down, unknown, disconnected
	Addr         string
	Leader       bool
	Reachability string // a manager's: reachable, unreachable, unknown
}

// NodeSpec is a node's spec: the only part of a node the cluster writes.
type NodeSpec struct {
	Name         string            `json:"Name,omitempty"`
	Labels       map[string]string `json:"Labels"`
	Role         string            `json:"Role"`
	Availability string            `json:"Availability"`
}

// ErrNoDocker is a box with no Docker socket; ErrDockerDown one whose socket does not answer.
var (
	ErrNoDocker   = errors.New("Docker is not installed on this box")
	ErrDockerDown = errors.New("Docker does not answer on this box right now")
)

// engineError is what the engine answered when it refused.
type engineError struct {
	Status  int
	Message string
}

func (e *engineError) Error() string {
	return fmt.Sprintf("Docker refused (%d): %s", e.Status, e.Message)
}

// dockerEngine is SwarmEngine over the Docker socket.
type dockerEngine struct {
	socket string
	client *http.Client
}

func newDockerEngine(socket string) *dockerEngine {
	return &dockerEngine{socket: socket, client: &http.Client{
		// Its own transport, and so no proxy: these requests never leave the box.
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socket)
		}},
	}}
}

// do sends one request; out, when not nil, takes a 2xx answer's JSON. A socket
// that does not answer is ErrNoDocker; a refusal an *engineError.
func (d *dockerEngine) do(ctx context.Context, method, path string, query url.Values, body, out any) error {
	var rd io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(data)
	}
	u := url.URL{Scheme: "http", Host: "docker", Path: path, RawQuery: query.Encode()}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := d.client.Do(req)
	if err != nil {
		var ne net.Error
		if ctx.Err() != nil || (errors.As(err, &ne) && ne.Timeout()) {
			return ErrTimeout
		}
		if _, serr := os.Stat(d.socket); errors.Is(serr, fs.ErrNotExist) {
			return ErrNoDocker
		}
		return ErrDockerDown
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		var msg struct {
			Message string `json:"message"`
		}
		json.Unmarshal(data, &msg) //nolint:errcheck // the status alone says enough
		return &engineError{Status: resp.StatusCode, Message: cut(msg.Message)}
	}
	if out != nil && len(data) > 0 {
		return json.Unmarshal(data, out)
	}
	return nil
}

func (d *dockerEngine) Probe(ctx context.Context) (EngineInfo, error) {
	var v struct {
		Platform   struct{ Name string }
		Components []struct{ Name string }
	}
	if err := d.do(ctx, http.MethodGet, "/version", nil, nil, &v); err != nil {
		return EngineInfo{}, err
	}
	names := []string{v.Platform.Name}
	for _, c := range v.Components {
		names = append(names, c.Name)
	}
	for _, n := range names {
		if strings.Contains(strings.ToLower(n), "podman") {
			return EngineInfo{Podman: true}, nil
		}
	}
	// Podman's socket answers 404 here, measured (S0); Docker answers 200 on a manager, 503 elsewhere
	var ee *engineError
	if err := d.do(ctx, http.MethodGet, "/swarm", nil, nil, nil); errors.As(err, &ee) && ee.Status == http.StatusNotFound {
		return EngineInfo{Podman: true}, nil
	}
	var i struct {
		Architecture string
		Swarm        struct {
			NodeID           string
			LocalNodeState   string
			ControlAvailable bool
			Cluster          *struct{ ID string }
		}
	}
	if err := d.do(ctx, http.MethodGet, "/info", nil, nil, &i); err != nil {
		return EngineInfo{}, err
	}
	out := EngineInfo{State: i.Swarm.LocalNodeState, NodeID: i.Swarm.NodeID, Manager: i.Swarm.ControlAvailable, Arch: i.Architecture}
	if out.State == "" {
		out.State = "inactive"
	}
	if i.Swarm.Cluster != nil {
		out.ClusterID = i.Swarm.Cluster.ID
	}
	return out, nil
}

// swarmPort is the cluster's management port.
const swarmPort = "2377"

// Init makes a cluster that listens and advertises on addr alone, for both its
// management and its data: never every interface of the box.
func (d *dockerEngine) Init(ctx context.Context, addr string) (string, error) {
	var id string
	body := map[string]any{"ListenAddr": net.JoinHostPort(addr, swarmPort), "AdvertiseAddr": addr, "DataPathAddr": addr}
	err := d.do(ctx, http.MethodPost, "/swarm/init", nil, body, &id)
	return id, err
}

type swarmInspect struct {
	ID         string
	Version    struct{ Index uint64 }
	Spec       json.RawMessage
	JoinTokens struct{ Worker string }
}

func (d *dockerEngine) WorkerToken(ctx context.Context) (string, string, error) {
	var s swarmInspect
	if err := d.do(ctx, http.MethodGet, "/swarm", nil, nil, &s); err != nil {
		return "", "", err
	}
	return s.ID, s.JoinTokens.Worker, nil
}

// RotateTokens makes both join tokens new: the one a box was given is worth nothing.
func (d *dockerEngine) RotateTokens(ctx context.Context) error {
	var s swarmInspect
	if err := d.do(ctx, http.MethodGet, "/swarm", nil, nil, &s); err != nil {
		return err
	}
	q := url.Values{"version": {strconv.FormatUint(s.Version.Index, 10)}, "rotateWorkerToken": {"true"}, "rotateManagerToken": {"true"}}
	return d.do(ctx, http.MethodPost, "/swarm/update", q, s.Spec, nil)
}

func (d *dockerEngine) Join(ctx context.Context, addr, remote, token string) error {
	body := map[string]any{"ListenAddr": net.JoinHostPort(addr, swarmPort), "AdvertiseAddr": addr, "DataPathAddr": addr, "RemoteAddrs": []string{remote}, "JoinToken": token}
	return d.do(ctx, http.MethodPost, "/swarm/join", nil, body, nil)
}

func (d *dockerEngine) Leave(ctx context.Context, force bool) error {
	return d.do(ctx, http.MethodPost, "/swarm/leave", url.Values{"force": {strconv.FormatBool(force)}}, nil, nil)
}

type nodeInspect struct {
	ID          string
	Version     struct{ Index uint64 }
	Spec        NodeSpec
	Description struct {
		Hostname string
		Platform struct{ Architecture string }
		Engine   struct{ EngineVersion string }
	}
	Status        struct{ State, Addr string }
	ManagerStatus *struct {
		Leader       bool
		Reachability string
	}
}

func (n nodeInspect) node() EngineNode {
	out := EngineNode{ID: n.ID, Version: n.Version.Index, Spec: n.Spec, Hostname: n.Description.Hostname, Arch: n.Description.Platform.Architecture, Engine: n.Description.Engine.EngineVersion, State: n.Status.State, Addr: n.Status.Addr}
	if n.ManagerStatus != nil {
		out.Leader, out.Reachability = n.ManagerStatus.Leader, n.ManagerStatus.Reachability
	}
	return out
}

func (d *dockerEngine) Nodes(ctx context.Context) ([]EngineNode, error) {
	var list []nodeInspect
	if err := d.do(ctx, http.MethodGet, "/nodes", nil, nil, &list); err != nil {
		return nil, err
	}
	out := make([]EngineNode, 0, len(list))
	for _, n := range list {
		out = append(out, n.node())
	}
	return out, nil
}

// UpdateNode reads the node's spec, changes it and writes it at the version read.
func (d *dockerEngine) UpdateNode(ctx context.Context, id string, change func(*NodeSpec)) error {
	var n nodeInspect
	if err := d.do(ctx, http.MethodGet, "/nodes/"+url.PathEscape(id), nil, nil, &n); err != nil {
		return err
	}
	if n.Spec.Labels == nil {
		n.Spec.Labels = map[string]string{}
	}
	change(&n.Spec)
	return d.do(ctx, http.MethodPost, "/nodes/"+url.PathEscape(id)+"/update", url.Values{"version": {strconv.FormatUint(n.Version.Index, 10)}}, n.Spec, nil)
}

func (d *dockerEngine) RemoveNode(ctx context.Context, id string) error {
	err := d.do(ctx, http.MethodDelete, "/nodes/"+url.PathEscape(id), url.Values{"force": {"true"}}, nil, nil)
	var ee *engineError
	if errors.As(err, &ee) && ee.Status == http.StatusNotFound {
		return nil // gone already
	}
	return err
}

// RecreateIngress replaces the routing mesh's network with one of the given MTU:
// the default (1450) loses large packets silently over the fleet's private
// network (1280). Only right after init, while no service uses it. The removal
// takes a moment to settle, so the creation is tried a few times.
func (d *dockerEngine) RecreateIngress(ctx context.Context, mtu string) error {
	if err := d.do(ctx, http.MethodDelete, "/networks/ingress", nil, nil, nil); err != nil {
		var ee *engineError
		if !errors.As(err, &ee) || ee.Status != http.StatusNotFound {
			return err
		}
	}
	body := map[string]any{"Name": "ingress", "Driver": "overlay", "Ingress": true, "CheckDuplicate": true,
		"Options": map[string]string{"com.docker.network.driver.mtu": mtu}}
	var err error
	for try := 0; try < 10; try++ {
		if err = d.do(ctx, http.MethodPost, "/networks/create", nil, body, nil); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(500 * time.Millisecond):
		}
	}
	return err
}
