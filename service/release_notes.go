package service

import (
	"fmt"
	"sort"
	"strings"

	"github.com/ReCasaOS/CasaOS/common"
	"github.com/ReCasaOS/CasaOS/model"
	"github.com/ReCasaOS/CasaOS/pkg/utils/version"
	"github.com/tidwall/gjson"
)

// releaseNotesShown caps the notes the update window reads: about 1.5 kB each.
const releaseNotesShown = 20

// ReleaseNotesSince is the notes of every release after current up to offered, newest first: a box
// that skipped releases reads what each one changed, not the last one only. Pre-releases come in on
// the pre-release channel only. Offered's own notes when the release list cannot say: another feed,
// the list unread, or offered not in it yet.
func ReleaseNotesSince(current string, offered model.Version) string {
	if resolveUpdateVersionURL() != common.FORK_VERSION_URL {
		return offered.ChangeLog
	}
	payload := releasesList(false)
	if payload == "" {
		return offered.ChangeLog
	}
	return releaseNotesSince(payload, current, offered, UpdateChannel() == ChannelPrerelease)
}

// ReleasesSince is the releases ReleaseNotesSince reads the notes of, newest first and as many at
// most; nil when the release list cannot say.
func ReleasesSince(current string, offered model.Version) []model.Release {
	if resolveUpdateVersionURL() != common.FORK_VERSION_URL {
		return nil
	}
	return releasesSince(releasesList(false), current, offered, UpdateChannel() == ChannelPrerelease)
}

func releasesSince(payload, current string, offered model.Version, prereleases bool) []model.Release {
	notes, _ := notesSince(payload, current, offered, prereleases)
	var releases []model.Release
	for _, n := range notes[:min(len(notes), releaseNotesShown)] {
		releases = append(releases, model.Release{Version: n.tag, PublishedAt: n.published})
	}
	return releases
}

type releaseNote struct{ tag, body, url, published string }

// notesSince is the releases of the list after current up to offered, newest first, and whether the
// list reaches current; none when offered is not in it.
func notesSince(payload, current string, offered model.Version, prereleases bool) ([]releaseNote, bool) {
	var notes []releaseNote
	found, covered := false, false
	gjson.Parse(payload).ForEach(func(_, release gjson.Result) bool {
		tag := release.Get("tag_name").String()
		switch {
		case tag == "" || release.Get("draft").Bool():
		case !version.IsVersionNewer(tag, current):
			covered = true // the list reaches the installed release: none in between is missing from it
		case version.IsVersionNewer(tag, offered.Version) || (release.Get("prerelease").Bool() && !prereleases):
		default:
			found = found || !version.IsVersionNewer(offered.Version, tag)
			notes = append(notes, releaseNote{tag, release.Get("body").String(), release.Get("html_url").String(), release.Get("published_at").String()})
		}
		return true
	})
	if !found {
		return nil, covered
	}
	sort.SliceStable(notes, func(i, j int) bool { return version.IsVersionNewer(notes[i].tag, notes[j].tag) })
	return notes, covered
}

func releaseNotesSince(payload, current string, offered model.Version, prereleases bool) string {
	notes, covered := notesSince(payload, current, offered, prereleases)
	if len(notes) == 0 {
		return offered.ChangeLog
	}

	var b strings.Builder
	for i, n := range notes {
		if i == releaseNotesShown {
			break
		}
		b.WriteString(strings.TrimSpace(n.body))
		if n.url != "" {
			// a reference for the "## [0.5.N] - date" each release's notes open with: the heading links to the release
			fmt.Fprintf(&b, "\n\n[%s]: %s", strings.TrimPrefix(n.tag, "v"), n.url)
		}
		b.WriteString("\n\n")
	}
	if len(notes) > releaseNotesShown || !covered {
		fmt.Fprintf(&b, "Older versions are not shown here: [all releases](%s).\n", strings.TrimSuffix(common.FORK_RELEASE_BASE, "download/"))
	}
	return b.String()
}
