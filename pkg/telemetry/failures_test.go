package telemetry

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// counted is a state that was counted an hour ago: no heartbeat is due.
var counted = State{Enabled: true, ID: "box-id", LastSent: testNow.Add(-time.Hour)}

func TestAFailedUpdateIsSentThenDeleted(t *testing.T) {
	c, endpoint := newCapture(t, http.StatusOK)
	tel, root := fixture(t, endpoint)
	saveState(t, tel, counted)
	write(t, root, updateFailedFile, "target=v0.5.267\nprevious=v0.5.266\nstage=migrations\nundo=put_back\n")

	tel.Check(context.Background())

	if got := c.events(); !reflect.DeepEqual(got, []string{"update_failed"}) {
		t.Fatalf("events = %v, want [update_failed]", got)
	}
	body := c.all()[0].body
	properties, _ := body["properties"].(map[string]any)
	want := map[string]any{"target_distribution": "v0.5.267", "previous_distribution": "v0.5.266", "stage": "migrations", "undo": "put_back", "distribution": "v0.5.0"}
	for key, value := range want {
		if properties[key] != value {
			t.Errorf("%s = %v, want %v", key, properties[key], value)
		}
	}
	if body["distinct_id"] != "box-id" {
		t.Errorf("distinct_id = %v, want box-id", body["distinct_id"])
	}
	if exists(t, root, updateFailedFile) {
		t.Fatal("update-failed is still there after it was sent")
	}
}

func TestAFailedUpdateIsDeletedUnsentWhenOff(t *testing.T) {
	c, endpoint := newCapture(t, http.StatusOK)
	tel, root := fixture(t, endpoint)
	saveState(t, tel, State{Enabled: false, ID: "box-id"})
	write(t, root, updateFailedFile, "target=v0.5.267\nprevious=v0.5.266\nstage=docker\nundo=none\n")

	tel.Check(context.Background())

	if len(c.all()) != 0 {
		t.Fatalf("events = %v, want none", c.events())
	}
	if exists(t, root, updateFailedFile) {
		t.Fatal("update-failed is still there with the statistics off")
	}
}

func TestAFailedUpdateStaysWhenTheSendFails(t *testing.T) {
	c, endpoint := newCapture(t, http.StatusInternalServerError)
	tel, root := fixture(t, endpoint)
	saveState(t, tel, counted)
	write(t, root, updateFailedFile, "target=v0.5.267\nprevious=v0.5.266\nstage=docker\nundo=none\n")

	tel.Check(context.Background())

	if got := c.events(); !reflect.DeepEqual(got, []string{"update_failed"}) {
		t.Fatalf("events = %v, want [update_failed]", got)
	}
	if !exists(t, root, updateFailedFile) {
		t.Fatal("update-failed was deleted although PostHog refused it")
	}
}

func TestAFailedUpdateOutOfRuleIsUnknown(t *testing.T) {
	c, endpoint := newCapture(t, http.StatusOK)
	tel, root := fixture(t, endpoint)
	saveState(t, tel, counted)
	write(t, root, updateFailedFile, "target=$(rm -rf /)\nprevious=upstream\nstage=Bad Stage\nundo=maybe\nextra=x\n")

	tel.Check(context.Background())

	properties, _ := c.all()[0].body["properties"].(map[string]any)
	want := map[string]any{"target_distribution": "unknown", "previous_distribution": "upstream", "stage": "unknown", "undo": "unknown"}
	for key, value := range want {
		if properties[key] != value {
			t.Errorf("%s = %v, want %v", key, properties[key], value)
		}
	}
	if _, ok := properties["extra"]; ok {
		t.Error("an unknown key of the marker was sent")
	}
}

func TestFailedUpdateValues(t *testing.T) {
	for _, previous := range []string{"v0.5.1", "new", "upstream"} {
		if got := updateFailedProperties(map[string]string{"previous": previous})["previous_distribution"]; got != previous {
			t.Errorf("previous %q gives %v", previous, got)
		}
	}
	for _, undo := range []string{"none", "put_back", "partly", "nothing_back"} {
		if got := updateFailedProperties(map[string]string{"undo": undo})["undo"]; got != undo {
			t.Errorf("undo %q gives %v", undo, got)
		}
	}
	if got := updateFailedProperties(map[string]string{"stage": "interrupted"})["stage"]; got != "interrupted" {
		t.Errorf("stage interrupted gives %v", got)
	}
}

func TestFailedUpdateCause(t *testing.T) {
	for cause, want := range map[string]string{
		"dpkg_locked":                      "dpkg_locked",
		"docker_missing_after_install":     "docker_missing_after_install",
		"E: Could not get lock /var/lib/x": "unknown",
		"Bad_Cause":                        "unknown",
		"":                                 "unknown",
		strings.Repeat("a", 33):            "unknown",
	} {
		if got := updateFailedProperties(map[string]string{"cause": cause})["cause"]; got != want {
			t.Errorf("cause %q gives %v, want %s", cause, got, want)
		}
	}
	if got, ok := updateFailedProperties(map[string]string{"stage": "docker"})["cause"]; ok {
		t.Errorf("a marker without a cause sends cause %v, want no key", got)
	}
}

func TestACorruptFailedUpdateIsSentAsUnknown(t *testing.T) {
	c, endpoint := newCapture(t, http.StatusOK)
	tel, root := fixture(t, endpoint)
	saveState(t, tel, counted)
	junk := make([]byte, 1<<20)
	for i := range junk {
		junk[i] = byte(i*7 + 0x80)
	}
	write(t, root, updateFailedFile, string(junk))

	tel.Check(context.Background())

	if got := c.events(); !reflect.DeepEqual(got, []string{"update_failed"}) {
		t.Fatalf("events = %v, want [update_failed]", got)
	}
	properties, _ := c.all()[0].body["properties"].(map[string]any)
	for _, key := range []string{"target_distribution", "previous_distribution", "stage", "undo"} {
		if properties[key] != "unknown" {
			t.Errorf("%s = %v, want unknown", key, properties[key])
		}
	}
	if exists(t, root, updateFailedFile) {
		t.Fatal("update-failed is still there after it was sent")
	}
}

func TestAFailedUpdateThatIsADirectoryIsNotSent(t *testing.T) {
	c, endpoint := newCapture(t, http.StatusOK)
	tel, root := fixture(t, endpoint)
	saveState(t, tel, counted)
	if err := os.MkdirAll(filepath.Join(root, updateFailedFile), 0o755); err != nil {
		t.Fatal(err)
	}

	tel.Check(context.Background())

	if len(c.all()) != 0 {
		t.Fatalf("events = %v, want none", c.events())
	}
	if exists(t, root, updateFailedFile) {
		t.Fatal("an empty directory at update-failed was left")
	}
}

func TestAFailedUpdateAndAHeartbeatGoInOrder(t *testing.T) {
	c, endpoint := newCapture(t, http.StatusOK)
	tel, root := fixture(t, endpoint)
	saveState(t, tel, State{Enabled: true, ID: "box-id", LastSent: testNow.Add(-4 * time.Hour)})
	write(t, root, upgradedFromFile, "new\n")
	write(t, root, updateFailedFile, "target=v0.5.267\nprevious=new\nstage=docker\nundo=none\n")

	tel.Check(context.Background())

	if got, want := c.events(), []string{"version_changed", "update_failed", "heartbeat"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
}
