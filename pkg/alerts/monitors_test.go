package alerts

import (
	"testing"
	"time"
)

func TestMonitorDownAlertAndResolution(t *testing.T) {
	h, o, _ := newHub(t)
	first := time.Date(2026, 12, 4, 14, 0, 0, 0, time.UTC)
	h.MonitorDown("ab12cd34", "Immich", "the address answered 503", first, true)
	h.sending.Wait()
	if got := o.texts(phone); len(got) != 1 || got[0] != "The address Immich does not answer: the address answered 503.\nhttp://192.168.1.20" {
		t.Fatalf("%q", got)
	}
	h.MonitorDown("ab12cd34", "Immich", "", first, false)
	h.sending.Wait()
	if got := o.texts(phone); len(got) != 2 || got[1] != "Resolved: the address Immich answers again.\nhttp://192.168.1.20" {
		t.Fatalf("%q", got)
	}
	// an outage that comes an hour after one that was resolved is told as well, and resolved in its turn
	second := first.Add(time.Hour)
	h.MonitorDown("ab12cd34", "Immich", "no answer in time", second, true)
	h.sending.Wait()
	h.MonitorDown("ab12cd34", "Immich", "", second, false)
	h.sending.Wait()
	if got := o.texts(phone); len(got) != 4 || got[2] != "The address Immich does not answer: no answer in time.\nhttp://192.168.1.20" {
		t.Fatalf("%q", got)
	}
	if !defaults().Categories[Monitors] {
		t.Fatal("the category is off by default")
	}
}
