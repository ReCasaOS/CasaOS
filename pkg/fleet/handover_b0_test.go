package fleet

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
)

// A hello's caps are kept, the ones this core knows only, and shown.
func TestHelloCapsAreKeptKnownOnes(t *testing.T) {
	f, srv, _, _ := relayMasterWithTunnel(t)
	id := helloBox(t, f, srv, frame{Hostname: "b", Caps: []string{"handover", "teleport", "handover"}})
	waitFor(t, "the hello", online(f, id))
	if got := boxStatus(t, f, id).Caps; !slices.Equal(got, []string{CapHandover}) {
		t.Fatalf("caps %v", got)
	}
	// an older core says none
	old := helloBox(t, f, srv, frame{Hostname: "c"})
	waitFor(t, "the hello", online(f, old))
	if got := boxStatus(t, f, old).Caps; len(got) != 0 {
		t.Fatalf("caps %v", got)
	}
}

// A box offline at the master but whose node is online on the relay's network
// (it lost its master, say) is on the network: its new code needs no join key.
func TestRotateCodeOfABoxOnTheNetworkSpendsNoJoinKey(t *testing.T) {
	f, _, r, _ := relayOn(t)
	box, _, err := f.AddBox("box a", "", false)
	if err != nil {
		t.Fatal(err)
	}
	keys := r.count(&r.keys)
	r.set(func(r *fakeRelay) {
		r.nodes = []map[string]any{{"hostname": "b-" + box.ID, "ip": "100.64.0.9", "online": true}}
	})
	code, err := f.RotateCode(box.ID)
	if err != nil || code.JoinKey != "" || r.count(&r.keys) != keys {
		t.Fatalf("%+v %v, keys %d", code, err, r.count(&r.keys))
	}
	// its node offline too: a join key
	r.set(func(r *fakeRelay) { r.nodes[0]["online"] = false })
	if code, err = f.RotateCode(box.ID); err != nil || code.JoinKey != testJoinKey {
		t.Fatalf("%+v %v", code, err)
	}
	// the relay cannot say: a join key, as before
	r.set(func(r *fakeRelay) { r.gone = true })
	if code, err = f.RotateCode(box.ID); err != nil || code.JoinKey != testJoinKey {
		t.Fatalf("%+v %v", code, err)
	}
}

// A box that was the fleet's master is on the network under its hostname:
// removing it, and the remote view, go by that name.
func TestABoxIsFoundByItsNodeName(t *testing.T) {
	f, _, r, _ := relayOn(t)
	box, _, err := f.AddBox("old master", "", false)
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.modifyBox(box.ID, func(b *Box) error { b.NodeName = "salon"; return nil })
	f.mu.Unlock()
	r.set(func(r *fakeRelay) {
		r.nodes = []map[string]any{{"hostname": "salon", "ip": "100.64.0.3", "online": true}}
	})
	v, err := f.RemoteView(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if i := slices.IndexFunc(v.Boxes, func(b RemoteBox) bool { return b.ID == box.ID }); i < 0 || v.Boxes[i].Addr != "100.64.0.3" || !v.Boxes[i].Online {
		t.Fatalf("%+v", v.Boxes)
	}
	if err := f.RemoveBox(box.ID); err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	removed := strings.Join(r.removed, ",")
	r.mu.Unlock()
	if removed != "salon" {
		t.Fatalf("removed %q", removed)
	}
}

// While a change of master is under way, nothing deletes the fleet at its relay.
func TestNothingEndsTheFleetDuringAHandover(t *testing.T) {
	for _, file := range []string{"handover.json", "handover-in.json"} {
		t.Run(file, func(t *testing.T) {
			f, _, r, _ := relayOn(t)
			mark := f.handoverPath()
			if file == "handover-in.json" {
				mark = f.handoverInPath()
			}
			if err := os.WriteFile(mark, []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := f.DisableMaster(); !errors.Is(err, ErrHandoverPending) {
				t.Fatalf("disable: %v", err)
			}
			if _, on := f.MasterStatus(); !on || r.count(&r.deletes) != 0 || !exists(t, f.relayPath()) {
				t.Fatal("the master or its fleet went")
			}
			os.Remove(mark)
			if err := f.DisableMaster(); err != nil || r.count(&r.deletes) != 1 {
				t.Fatalf("%v, deletes %d", err, r.count(&r.deletes))
			}
		})
	}
}

// Remote access of a box alone is not turned off, and an unfinished enable's
// fleet is not deleted, while a handover file is there.
func TestRemoteAccessWaitsForAHandover(t *testing.T) {
	f, _, r, _ := relayMaster(t)
	if err := f.EnableRemote(context.Background(), r.URL); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.handoverInPath(), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.DisableRemote(context.Background()); !errors.Is(err, ErrHandoverPending) || r.count(&r.deletes) != 0 {
		t.Fatalf("%v, deletes %d", err, r.count(&r.deletes))
	}
	// an unfinished enable: relay.json without the box's address
	rs, _ := f.loadRelay()
	rs.NetAddr = ""
	if err := f.saveRelay(rs); err != nil {
		t.Fatal(err)
	}
	if err := f.EnableRemote(context.Background(), r.URL); !errors.Is(err, ErrHandoverPending) {
		t.Fatalf("enable remote: %v", err)
	}
	if err := f.EnableMasterRelay(context.Background(), r.URL); !errors.Is(err, ErrHandoverPending) {
		t.Fatalf("enable master: %v", err)
	}
	if r.count(&r.deletes) != 0 {
		t.Fatal("a fleet was deleted")
	}
}
