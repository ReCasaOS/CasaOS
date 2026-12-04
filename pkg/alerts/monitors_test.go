package alerts

import "testing"

func TestMonitorDownAlertAndResolution(t *testing.T) {
	h, o, _ := newHub(t)
	h.MonitorDown("ab12cd34", "Immich", "the address answered 503", true)
	h.sending.Wait()
	if got := o.texts(phone); len(got) != 1 || got[0] != "The address Immich does not answer: the address answered 503.\nhttp://192.168.1.20" {
		t.Fatalf("%q", got)
	}
	h.MonitorDown("ab12cd34", "Immich", "", false)
	h.sending.Wait()
	if got := o.texts(phone); len(got) != 2 || got[1] != "Resolved: the address Immich answers again.\nhttp://192.168.1.20" {
		t.Fatalf("%q", got)
	}
	if !defaults().Categories[Monitors] {
		t.Fatal("the category is off by default")
	}
}
