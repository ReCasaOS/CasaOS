package v1

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/ReCasaOS/CasaOS/pkg/fleet"
)

func TestFleetQueueRoutes(t *testing.T) {
	f := useFleetFixture(t)
	if code, res := callFleet(t, GetFleetQueue, http.MethodGet, "/v1/fleet/queue", "", nil); code != http.StatusConflict || res.Message != fleet.ErrMasterOff.Error() {
		t.Fatalf("not a master = %d %q, want 409", code, res.Message)
	}
	if err := f.EnableMaster("https://m.example"); err != nil {
		t.Fatal(err)
	}
	box, _, err := f.AddBox("Maison", "", false)
	if err != nil {
		t.Fatal(err)
	}
	post := func(id, body string) (int, fleet.Waiting) {
		t.Helper()
		code, res := callFleet(t, PostFleetBoxQueue, http.MethodPost, "/v1/fleet/boxes/"+id+"/queue", body, map[string]string{"id": id})
		raw, _ := json.Marshal(res.Data)
		var w fleet.Waiting
		json.Unmarshal(raw, &w)
		return code, w
	}
	for body, want := range map[string]int{
		`{"method":"PUT","path":"/v1/sys/state/off"}`: http.StatusBadRequest,
		`{"method":"POST","path":"/v1/sys/update?x"}`: http.StatusBadRequest,
		`{}`:   http.StatusBadRequest,
		`nope`: http.StatusBadRequest,
	} {
		if code, _ := post(box.ID, body); code != want {
			t.Errorf("%s = %d, want %d", body, code, want)
		}
	}
	update := `{"method":"POST","path":"/v1/sys/update"}`
	if code, _ := post("nobox", update); code != http.StatusNotFound {
		t.Fatalf("no such box = %d", code)
	}
	code, w := post(box.ID, update)
	if code != http.StatusOK || w.ID == "" || w.Box != box.ID || w.Path != "/v1/sys/update" {
		t.Fatalf("queued = %d %+v", code, w)
	}
	code, res := callFleet(t, GetFleetQueue, http.MethodGet, "/v1/fleet/queue", "", nil)
	raw, _ := json.Marshal(res.Data)
	var list struct {
		Waiting []fleet.Waiting `json:"waiting"`
	}
	json.Unmarshal(raw, &list)
	if code != http.StatusOK || len(list.Waiting) != 1 || list.Waiting[0].ID != w.ID {
		t.Fatalf("list = %d %s", code, raw)
	}
	del := func() int {
		code, _ := callFleet(t, DeleteFleetQueue, http.MethodDelete, "/v1/fleet/queue/"+w.ID, "", map[string]string{"id": w.ID})
		return code
	}
	if code := del(); code != http.StatusOK {
		t.Fatalf("cancel = %d", code)
	}
	if code := del(); code != http.StatusNotFound {
		t.Fatalf("cancel twice = %d", code)
	}
}
