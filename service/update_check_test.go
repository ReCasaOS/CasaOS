package service

import (
	"context"
	"slices"
	"testing"

	"github.com/ReCasaOS/CasaOS/pkg/netcheck"
)

// The check reads the release's own installer, its components.lock and the dashboard's package
// the lock names, at the update's own addresses, and nothing else.
func TestCheckUpdateNetworkAsksTheReleaseFiles(t *testing.T) {
	srv, _ := newInstallerFixture(t, false)
	srv.files["/"+testTag+"/components.lock"] = []byte("CASAOS_RELEASE_TAG=" + testTag + "\nCASAOS_UI_TAG=v0.4.300\n")
	srv.files["/ui/v0.4.300/linux-all-casaos-v0.4.300.tar.gz"] = make([]byte, 70<<10)
	base := uiReleaseBase
	t.Cleanup(func() { uiReleaseBase = base })
	uiReleaseBase = srv.URL + "/ui/"

	r := CheckUpdateNetwork(context.Background(), testTag)
	if r.Status != netcheck.OK {
		t.Fatalf("got %+v", r)
	}
	want := []string{"/" + testTag + "/install.sh", "/" + testTag + "/components.lock", "/ui/v0.4.300/linux-all-casaos-v0.4.300.tar.gz"}
	if got := srv.paths(); !slices.Equal(got, want) {
		t.Fatalf("asked %v, want %v", got, want)
	}
}

func TestCheckUpdateNetworkWithoutRelease(t *testing.T) {
	srv, _ := newInstallerFixture(t, false)
	r := CheckUpdateNetwork(context.Background(), "")
	if r.Status != netcheck.Unreachable || len(srv.paths()) != 0 {
		t.Fatalf("got %+v, asked %v", r, srv.paths())
	}
}
