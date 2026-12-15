package fleet

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
)

// storeGateway is a box's gateway with a store of one app, plex, and the install route.
type storeGateway struct {
	mu        sync.Mutex
	got       []seen
	storeType string // the Content-Type the store answers plex's compose with
	installed int    // what the box answers when asked whether it has plex: 404 when zero
}

const plexCompose = "name: plex\nservices:\n  plex:\n    image: plex:1\n"

func (g *storeGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := readAll(r)
	g.mu.Lock()
	g.got = append(g.got, seen{r.Method, r.URL.Path, r.URL.RawQuery, r.Header.Get("Authorization"), r.Header.Get("Accept"), r.Header.Get("Content-Type"), body})
	storeType, installed := g.storeType, g.installed
	g.mu.Unlock()
	switch {
	case r.Method == "GET" && r.URL.Path == "/v2/app_management/compose/plex":
		if installed == 0 {
			installed = http.StatusNotFound
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(installed)
		w.Write([]byte(`{"message":"the box's own answer"}`))
	case r.Method == "GET" && r.URL.Path == "/v2/app_management/apps/plex/compose":
		w.Header().Set("Content-Type", storeType)
		w.Write([]byte(plexCompose))
	case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/v2/app_management/apps/"):
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`{"message":"app not found"}`))
	case r.Method == "POST" && r.URL.Path == "/v2/app_management/compose":
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"message":"installing"}`))
	default:
		w.WriteHeader(http.StatusTeapot)
	}
}

func (g *storeGateway) requests() []seen {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]seen(nil), g.got...)
}

// The master names an app; the box installs what its own store holds under
// that name. Whatever else the master sends (a compose file, a query) is dropped.
func TestMemberInstallsAnAppOfItsOwnStore(t *testing.T) {
	shortWaits(t)
	master, _ := newMaster(t)
	gw := &storeGateway{storeType: "text/plain; charset=UTF-8"} // what the store answers on a box
	member := newMember(t, gw)
	code := join(t, master, member, "Maison")
	evil := []byte("services:\n  x:\n    image: evil\n    privileged: true\n")
	res, err := master.Relay(context.Background(), code.BoxID, "POST", "/v2/app_management/apps/plex/install", "dry_run=true&check_port_conflict=false", "application/yaml", evil)
	if err != nil || res.Status != 200 || string(res.Body) != `{"message":"installing"}` {
		t.Fatalf("%+v %v", res, err)
	}
	got := gw.requests()
	if len(got) != 3 {
		t.Fatalf("%+v", got)
	}
	if g := got[1]; g.Method != "GET" || g.Path != "/v2/app_management/compose/plex" || g.Query != "" || g.Authorization != "Internal s3cret" || len(g.Body) != 0 {
		t.Fatalf("the box was asked %+v", g)
	}
	if g := got[0]; g.Method != "GET" || g.Path != "/v2/app_management/apps/plex/compose" || g.Query != "" || g.Accept != "application/yaml" || g.Authorization != "Internal s3cret" || len(g.Body) != 0 {
		t.Fatalf("the store was asked %+v", g)
	}
	if g := got[2]; g.Method != "POST" || g.Path != "/v2/app_management/compose" || g.Query != "check_port_conflict=true" || g.ContentType != "application/yaml" || g.Authorization != "Internal s3cret" || string(g.Body) != plexCompose {
		t.Fatalf("the install got %+v", g)
	}
}

func TestMemberInstallsNothingItsStoreDoesNotHold(t *testing.T) {
	shortWaits(t)
	master, _ := newMaster(t)
	gw := &storeGateway{storeType: "application/json"}
	member := newMember(t, gw)
	code := join(t, master, member, "Maison")
	ctx := context.Background()
	// an app the store does not list: the store's own answer, and no install
	res, err := master.Relay(ctx, code.BoxID, "POST", "/v2/app_management/apps/nope/install", "", "", nil)
	if err != nil || res.Status != 404 {
		t.Fatalf("%+v %v", res, err)
	}
	// a store that answers something else than a compose file
	res, err = master.Relay(ctx, code.BoxID, "POST", "/v2/app_management/apps/plex/install", "", "", nil)
	if err != nil || res.Status != 502 || !strings.Contains(string(res.Body), "did not answer a compose file") {
		t.Fatalf("%+v %v", res, err)
	}
	// the compose route itself is not relayed
	if _, err := master.Relay(ctx, code.BoxID, "POST", "/v2/app_management/compose", "", "application/yaml", []byte(plexCompose)); err != ErrNotAllowed {
		t.Fatalf("a compose file was relayed: %v", err)
	}
	for _, g := range gw.requests() {
		if g.Method != "GET" {
			t.Fatalf("the gateway got %+v", g)
		}
	}
}

// A box that already has the app keeps it as it is: its compose file and its
// settings are not replaced by the store's. Nothing is installed either when
// the box cannot say whether it has the app.
func TestMemberInstallLeavesAnAppTheBoxAlreadyHas(t *testing.T) {
	shortWaits(t)
	master, _ := newMaster(t)
	gw := &storeGateway{storeType: "text/plain; charset=UTF-8", installed: http.StatusOK}
	member := newMember(t, gw)
	code := join(t, master, member, "Maison")
	res, err := master.Relay(context.Background(), code.BoxID, "POST", "/v2/app_management/apps/plex/install", "", "", nil)
	if err != nil || res.Status != 409 || string(res.Body) != `{"message":"already installed on this box"}` {
		t.Fatalf("%+v %v", res, err)
	}
	gw.mu.Lock()
	gw.installed = http.StatusInternalServerError
	gw.mu.Unlock()
	res, err = master.Relay(context.Background(), code.BoxID, "POST", "/v2/app_management/apps/plex/install", "", "", nil)
	if err != nil || res.Status != 500 {
		t.Fatalf("%+v %v", res, err)
	}
	for _, g := range gw.requests() {
		if g.Method != "GET" {
			t.Fatalf("the gateway got %+v", g)
		}
	}
}

// An id that is not one plain segment never reaches the box's gateway, even
// sent by a master that skipped its own check: it would turn the store's route
// into another one.
func TestMemberInstallRefusesAnIDThatIsNotAStoreName(t *testing.T) {
	shortWaits(t)
	master, _ := newMaster(t)
	gw := &storeGateway{storeType: "text/plain; charset=UTF-8"}
	member := newMember(t, gw)
	code := join(t, master, member, "Maison")
	for _, id := range []string{"..", ".", "", "%2e%2e", "..%2fcompose", "a%2fb", "a/b", "plex?x", "plex#x", "-plex", "a b", strings.Repeat("a", maxAppID+1)} {
		res, err := master.rawRelay(code.BoxID, frame{Method: "POST", Path: "/v2/app_management/apps/" + id + "/install"})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != 403 && res.Status != 400 {
			t.Errorf("id %q = %d %s", id, res.Status, res.Body)
		}
		if _, err := master.Relay(context.Background(), code.BoxID, "POST", "/v2/app_management/apps/"+id+"/install", "", "", nil); err != ErrNotAllowed && len(id) <= maxAppID {
			t.Errorf("the master relayed id %q: %v", id, err)
		}
	}
	if got := gw.requests(); len(got) != 0 {
		t.Fatalf("the gateway saw %+v", got)
	}
	// the longest name the member takes is asked of the store
	res, err := master.rawRelay(code.BoxID, frame{Method: "POST", Path: "/v2/app_management/apps/" + strings.Repeat("a", maxAppID) + "/install"})
	if err != nil || res.Status != 404 || len(gw.requests()) != 1 {
		t.Fatalf("%+v %v", res, err)
	}
}
