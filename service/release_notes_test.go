package service

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ReCasaOS/CasaOS/common"
	"github.com/ReCasaOS/CasaOS/model"
)

const notesList = `[
	{"tag_name":"v0.5.263","prerelease":false,"draft":true,"body":"## [0.5.263] draft","html_url":"https://github.com/r/263"},
	{"tag_name":"v0.5.262","prerelease":false,"draft":false,"body":"## [0.5.262] - target\n","html_url":"https://github.com/r/262"},
	{"tag_name":"v0.5.260","prerelease":false,"draft":false,"body":"## [0.5.260] - between","html_url":"https://github.com/r/260"},
	{"tag_name":"v0.5.261","prerelease":true,"draft":false,"body":"## [0.5.261] - pre","html_url":"https://github.com/r/261"},
	{"tag_name":"v0.5.259","prerelease":false,"draft":false,"body":"## [0.5.259] - installed","html_url":"https://github.com/r/259"}
]`

var notesTarget = model.Version{Version: "v0.5.262", ChangeLog: "version.json notes"}

func TestReleaseNotesRunFromTheInstalledReleaseToTheOffered(t *testing.T) {
	got := releaseNotesSince(notesList, "0.5.259", notesTarget, false)
	want := "## [0.5.262] - target\n\n[0.5.262]: https://github.com/r/262\n\n## [0.5.260] - between\n\n[0.5.260]: https://github.com/r/260\n\n"
	if got != want {
		t.Fatalf("release channel:\n%q\nwant\n%q", got, want)
	}
	pre := releaseNotesSince(notesList, "0.5.259", notesTarget, true)
	if !strings.Contains(pre, "[0.5.261] - pre") || strings.Index(pre, "0.5.261") > strings.Index(pre, "0.5.260") {
		t.Fatalf("the pre-release channel shows the pre-releases, in their place:\n%s", pre)
	}
}

func TestReleaseNotesFallBackToTheOfferedNotes(t *testing.T) {
	for name, offered := range map[string]model.Version{
		"offered not in the list yet": {Version: "v0.5.264", ChangeLog: "version.json notes"},
		"offered left out":            {Version: "v0.5.261", ChangeLog: "version.json notes", Prerelease: true},
	} {
		if got := releaseNotesSince(notesList, "0.5.259", offered, false); got != "version.json notes" {
			t.Fatalf("%s: %q", name, got)
		}
	}
	if got := releaseNotesSince(notesList, "not a version", notesTarget, false); got != "version.json notes" {
		t.Fatalf("an installed version that is not one: %q", got)
	}
}

func TestReleaseNotesShowTheNewestAndLinkTheRest(t *testing.T) {
	var releases []string
	for n := 230; n >= 200; n-- {
		releases = append(releases, fmt.Sprintf(`{"tag_name":"v0.5.%d","body":"## [0.5.%d]"}`, n, n))
	}
	list := "[" + strings.Join(releases, ",") + "]"
	offered := model.Version{Version: "v0.5.230"}

	// installed in the list, fewer than the cap behind: every one, nothing more
	got := releaseNotesSince(list, "0.5.220", offered, false)
	if strings.Count(got, "## [") != 10 || strings.Contains(got, "Older versions") {
		t.Fatalf("ten behind:\n%s", got)
	}
	// more than the cap behind: the newest ones, then the link
	got = releaseNotesSince(list, "0.5.200", offered, false)
	if strings.Count(got, "## [") != releaseNotesShown || !strings.Contains(got, "## [0.5.211]") || strings.Contains(got, "## [0.5.210]") {
		t.Fatalf("thirty behind:\n%s", got)
	}
	if !strings.HasSuffix(got, "Older versions are not shown here: [all releases](https://github.com/ReCasaOS/CasaOS-Install/releases/).\n") {
		t.Fatalf("no link to the rest:\n%s", got)
	}
	// installed older than the whole list: some releases are missing from it, the link says so
	got = releaseNotesSince(list, "0.5.150", model.Version{Version: "v0.5.205"}, false)
	if strings.Count(got, "## [") != 6 || !strings.Contains(got, "Older versions") {
		t.Fatalf("behind the list:\n%s", got)
	}
}

func TestReleaseNotesKeepTheOfferedNotesOffTheDistributionFeed(t *testing.T) {
	channelBox(t)
	Cache.Set("casa_releases:"+common.FORK_RELEASES_API, notesList, time.Minute)
	if got := ReleaseNotesSince("0.5.259", notesTarget); !strings.Contains(got, "[0.5.260] - between") {
		t.Fatalf("the distribution's feed: %q", got)
	}
	t.Setenv(versionURLEnv, "http://127.0.0.1:1/version.json")
	if got := ReleaseNotesSince("0.5.259", notesTarget); got != "version.json notes" {
		t.Fatalf("another feed: %q", got)
	}
}
