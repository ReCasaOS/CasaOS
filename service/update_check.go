package service

import (
	"context"
	"strings"

	"github.com/ReCasaOS/CasaOS/common"
	"github.com/ReCasaOS/CasaOS/pkg/netcheck"
)

// uiReleaseBase is where the installer downloads the dashboard's package from, by tag (install.sh's
// CASA_PACKAGES): the package the network check reads the first bytes of.
var uiReleaseBase = "https://github.com/ReCasaOS/CasaOS-UI/releases/download/"

// CheckUpdateNetwork says whether the addresses the update to the release tagged tag downloads
// from answer, and how fast (CasaOS#317): the installer the update would run, from the update's
// own address, and the dashboard's package the release's components.lock names. Through the
// update's own client, so through the same proxy and DNS.
func CheckUpdateNetwork(ctx context.Context, tag string) netcheck.Result {
	tag = "v" + strings.TrimPrefix(strings.TrimSpace(tag), "v")
	if !releaseTag.MatchString(tag) {
		// version.json did not answer, or named no release: nothing to probe, and nothing to update to
		return netcheck.Result{Status: netcheck.Unreachable, Reason: "no release is on offer: github.com may not answer", Probes: []netcheck.Probe{}}
	}
	src := netcheck.Sources{Installer: resolveReleaseInstallerURL(tag)}
	// an installer of config's or the install check's own downloads what it chooses, not the
	// release's packages: the check probes only that installer
	if resolveUpdateInstallerURL() == common.FORK_UPDATE_URL {
		src.Lock, src.PackageBase = installerReleaseBase+tag+"/components.lock", uiReleaseBase
	}
	return netcheck.Check(ctx, installerClient, src)
}
