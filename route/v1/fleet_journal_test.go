package v1

import (
	"encoding/json"
	"net/http"
	"strconv"
	"testing"

	"github.com/ReCasaOS/CasaOS/pkg/fleet"
)

func TestGetFleetJournal(t *testing.T) {
	f := useFleetFixture(t)
	if code, res := callFleet(t, GetFleetJournal, http.MethodGet, "/v1/fleet/journal", "", nil); code != http.StatusConflict || res.Message != fleet.ErrMasterOff.Error() {
		t.Fatalf("not a master = %d %q, want 409", code, res.Message)
	}
	if err := f.EnableMaster("https://m.example"); err != nil {
		t.Fatal(err)
	}
	a, _, err := f.AddBox("Maison", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.AddBox("Bureau", "", false); err != nil {
		t.Fatal(err)
	}
	page := func(target string) (int, []fleet.JournalEntry, bool) {
		t.Helper()
		code, res := callFleet(t, GetFleetJournal, http.MethodGet, target, "", nil)
		raw, _ := json.Marshal(res.Data)
		var got struct {
			Entries []fleet.JournalEntry `json:"entries"`
			More    bool                 `json:"more"`
		}
		json.Unmarshal(raw, &got)
		return code, got.Entries, got.More
	}
	code, got, more := page("/v1/fleet/journal")
	if code != http.StatusOK || more || len(got) != 3 || got[0].Name != "Bureau" || got[2].Kind != fleet.KindMasterOn {
		t.Fatalf("all = %d %+v %v", code, got, more)
	}
	code, got, more = page("/v1/fleet/journal?limit=1")
	if code != http.StatusOK || !more || len(got) != 1 || got[0].Name != "Bureau" {
		t.Fatalf("limit = %d %+v %v", code, got, more)
	}
	_, got, more = page("/v1/fleet/journal?limit=5&before=" + strconv.FormatInt(got[0].ID, 10))
	if more || len(got) != 2 || got[0].Name != "Maison" {
		t.Fatalf("before = %+v %v", got, more)
	}
	_, got, _ = page("/v1/fleet/journal?box=" + a.ID)
	if len(got) != 1 || got[0].Box != a.ID {
		t.Fatalf("box = %+v", got)
	}
	for _, q := range []string{"limit=0", "limit=201", "limit=x", "before=0", "before=-1", "before=x"} {
		if code, _, _ := page("/v1/fleet/journal?" + q); code != http.StatusBadRequest {
			t.Errorf("%s = %d, want 400", q, code)
		}
	}
}
