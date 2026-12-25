package fleet

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// fakeSocket serves handler on a unix socket, as Docker's.
func fakeSocket(t *testing.T, handler http.HandlerFunc) *dockerEngine {
	t.Helper()
	dir, err := os.MkdirTemp("", "dk") // short: a socket path is bounded
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Skip("no unix socket here:", err)
	}
	srv := &http.Server{Handler: handler}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	return newDockerEngine(sock)
}

type call struct{ method, path, query, body string }

func recorder(answers map[string]func(w http.ResponseWriter)) (*[]call, *sync.Mutex, http.HandlerFunc) {
	var calls []call
	var mu sync.Mutex
	return &calls, &mu, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		calls = append(calls, call{r.Method, r.URL.Path, r.URL.RawQuery, string(body)})
		mu.Unlock()
		if a := answers[r.Method+" "+r.URL.Path]; a != nil {
			a(w)
			return
		}
		w.WriteHeader(200)
	}
}

func TestTheEngineTellsPodmanByItsSwarmRoute(t *testing.T) {
	_, _, h := recorder(map[string]func(http.ResponseWriter){
		"GET /version": func(w http.ResponseWriter) {
			w.Write([]byte(`{"Platform":{"Name":""},"Components":[{"Name":"Engine"}]}`))
		},
		"GET /swarm": func(w http.ResponseWriter) { w.WriteHeader(404); w.Write([]byte(`{"message":"not found"}`)) },
	})
	e := fakeSocket(t, h)
	info, err := e.Probe(context.Background())
	if err != nil || !info.Podman {
		t.Fatalf("%+v %v", info, err)
	}
}

func TestTheEngineReadsDockersState(t *testing.T) {
	_, _, h := recorder(map[string]func(http.ResponseWriter){
		"GET /version": func(w http.ResponseWriter) { w.Write([]byte(`{"Platform":{"Name":"Docker Engine - Community"}}`)) },
		"GET /swarm": func(w http.ResponseWriter) {
			w.WriteHeader(503)
			w.Write([]byte(`{"message":"This node is not a swarm manager."}`))
		},
		"GET /info": func(w http.ResponseWriter) {
			w.Write([]byte(`{"Architecture":"aarch64","Swarm":{"NodeID":"n1","LocalNodeState":"active","ControlAvailable":false}}`))
		},
	})
	info, err := fakeSocket(t, h).Probe(context.Background())
	if err != nil || info.Podman || info.State != "active" || info.NodeID != "n1" || info.Manager || info.Arch != "aarch64" {
		t.Fatalf("%+v %v", info, err)
	}
	if _, err := newDockerEngine(filepath.Join(t.TempDir(), "none.sock")).Probe(context.Background()); err != ErrNoDocker {
		t.Fatalf("no socket: %v", err)
	}
}

func TestTheEngineSendsTheTokenInTheBodyAndBindsOneAddress(t *testing.T) {
	calls, mu, h := recorder(map[string]func(http.ResponseWriter){
		"POST /swarm/init": func(w http.ResponseWriter) { w.Write([]byte(`"node-1"`)) },
	})
	e := fakeSocket(t, h)
	ctx := context.Background()
	if err := e.Join(ctx, "100.64.0.9", "100.64.0.1:2377", "SWMTKN-1-secret"); err != nil {
		t.Fatal(err)
	}
	id, err := e.Init(ctx, "100.64.0.1")
	if err != nil || id != "node-1" {
		t.Fatalf("init %q %v", id, err)
	}
	if err := e.RecreateIngress(ctx, "1280"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	var join, init map[string]any
	for _, c := range *calls {
		if strings.Contains(c.query, "SWMTKN") || strings.Contains(c.path, "SWMTKN") {
			t.Fatalf("the token in a URL: %+v", c)
		}
		switch c.path {
		case "/swarm/join":
			json.Unmarshal([]byte(c.body), &join)
		case "/swarm/init":
			json.Unmarshal([]byte(c.body), &init)
		case "/networks/create":
			if !strings.Contains(c.body, `"com.docker.network.driver.mtu":"1280"`) || !strings.Contains(c.body, `"Ingress":true`) {
				t.Fatalf("ingress %s", c.body)
			}
		}
	}
	if join["JoinToken"] != "SWMTKN-1-secret" || join["ListenAddr"] != "100.64.0.9:2377" || join["DataPathAddr"] != "100.64.0.9" {
		t.Fatalf("join %v", join)
	}
	if init["ListenAddr"] != "100.64.0.1:2377" || init["AdvertiseAddr"] != "100.64.0.1" {
		t.Fatalf("init %v", init)
	}
}

func TestTheEngineRotatesAtTheVersionItRead(t *testing.T) {
	calls, mu, h := recorder(map[string]func(http.ResponseWriter){
		"GET /swarm": func(w http.ResponseWriter) {
			w.Write([]byte(`{"ID":"c1","Version":{"Index":42},"Spec":{"Name":"default"},"JoinTokens":{"Worker":"SWMTKN-w","Manager":"SWMTKN-m"}}`))
		},
	})
	if err := fakeSocket(t, h).RotateTokens(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	last := (*calls)[len(*calls)-1]
	if last.path != "/swarm/update" || !strings.Contains(last.query, "version=42") || !strings.Contains(last.query, "rotateWorkerToken=true") ||
		!strings.Contains(last.query, "rotateManagerToken=true") || last.body != `{"Name":"default"}` {
		t.Fatalf("update %+v", last)
	}
}

func TestANodeAnswersItsDockerEngineVersion(t *testing.T) {
	for raw, want := range map[string]string{
		`{"ID":"n1","Description":{"Hostname":"h","Engine":{"EngineVersion":"29.8.2"}}}`: "29.8.2",
		`{"ID":"n2","Description":{"Hostname":"h"}}`:                                  "",
	} {
		var n nodeInspect
		if err := json.Unmarshal([]byte(raw), &n); err != nil {
			t.Fatal(err)
		}
		if got := n.node().Engine; got != want {
			t.Fatalf("%s: engine %q, want %q", raw, got, want)
		}
	}
}
