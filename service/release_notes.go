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

func releaseNotesSince(payload, current string, offered model.Version, prereleases bool) string {
	type note struct{ tag, body, url string }
	var notes []note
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
			notes = append(notes, note{tag, release.Get("body").String(), release.Get("html_url").String()})
		}
		return true
	})
	if !found {
		return offered.ChangeLog
	}
	sort.SliceStable(notes, func(i, j int) bool { return version.IsVersionNewer(notes[i].tag, notes[j].tag) })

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
