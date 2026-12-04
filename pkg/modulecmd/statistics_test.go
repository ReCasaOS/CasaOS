package modulecmd

import (
	"reflect"
	"testing"
)

func TestListResultStatistics(t *testing.T) {
	v := "v0.5.0"
	res := ListResult{
		Catalogue: CatalogueInfo{OK: true, Online: &OnlineInfo{OK: true, Serial: 17}},
		Modules: []ListModule{
			{Name: "mcp", Catalogue: true, Source: "online", Installed: &Installed{Version: &v}},
			{Name: "virt", Catalogue: true, Source: "shipped"},
			{Name: "image-one", Catalogue: true, Installed: &Installed{}}, // the image provider sets no Source; nil version
			{Name: "gone", Installed: &Installed{Version: &v}},            // installed, and no catalogue has it
		},
	}
	known, installed, catalogue := res.Statistics()
	if want := map[string]bool{"mcp": true, "virt": true, "image-one": true}; !reflect.DeepEqual(known, want) {
		t.Errorf("known = %v, want %v", known, want)
	}
	if want := map[string]string{"mcp": "v0.5.0", "image-one": "unknown"}; !reflect.DeepEqual(installed, want) {
		t.Errorf("installed = %v, want %v", installed, want)
	}
	if catalogue != "17" {
		t.Errorf("catalogue = %q, want 17", catalogue)
	}
}

func TestListResultStatisticsCatalogueWord(t *testing.T) {
	cases := []struct {
		name   string
		online *OnlineInfo
		want   string
	}{
		{"read", &OnlineInfo{OK: true, Serial: 3}, "3"},
		{"turned off", &OnlineInfo{Error: "off"}, "off"},
		{"never fetched", &OnlineInfo{Error: "none"}, "none"},
		{"no error word", &OnlineInfo{}, "unknown"},
		{"the image provider", nil, "image"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, got := (ListResult{Catalogue: CatalogueInfo{Online: tc.online}}).Statistics(); got != tc.want {
				t.Fatalf("catalogue = %q, want %q", got, tc.want)
			}
		})
	}
}
