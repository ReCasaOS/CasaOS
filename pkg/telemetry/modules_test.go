package telemetry

import (
	"errors"
	"strings"
	"testing"
)

func TestModuleProperties(t *testing.T) {
	tel := New(t.TempDir())
	tel.ListModules = func() (Modules, error) {
		return Modules{
			Known:     map[string]bool{"virt": true, "mcp": true},
			Installed: map[string]string{"virt": "v0.2.5", "Bad_Name": "v1.0.0", "mcp": "5.0"},
			Catalogue: "17",
		}, nil
	}
	got := tel.Properties()
	if got["module_virt"] != "v0.2.5" || got["module_mcp"] != "unknown" || got["modules_catalogue"] != "17" {
		t.Errorf("module_virt, module_mcp, modules_catalogue = %v, %v, %v; want v0.2.5, unknown, 17", got["module_virt"], got["module_mcp"], got["modules_catalogue"])
	}
	for key := range got {
		if strings.HasPrefix(key, "module_") && key != "module_virt" && key != "module_mcp" {
			t.Errorf("unexpected key %s", key)
		}
	}
}

func TestModulesCatalogueWord(t *testing.T) {
	for word, want := range map[string]string{"17": "17", "off": "off", "none": "none", "unreadable": "unreadable", "invalid": "invalid", "image": "image", "free text": "unknown", "": "unknown"} {
		tel := New(t.TempDir())
		tel.ListModules = func() (Modules, error) { return Modules{Catalogue: word}, nil }
		if got := tel.Properties()["modules_catalogue"]; got != want {
			t.Errorf("catalogue %q gives %v, want %s", word, got, want)
		}
	}
}

func TestModulePropertiesWithoutAList(t *testing.T) {
	failing := New(t.TempDir())
	failing.ListModules = func() (Modules, error) {
		return Modules{Installed: map[string]string{"virt": "v0.2.5"}, Catalogue: "17"}, errors.New("catalogue unreadable")
	}
	for name, tel := range map[string]*Telemetry{"nil": New(t.TempDir()), "error": failing} {
		got := tel.Properties()
		if got["modules_catalogue"] != "unknown" {
			t.Errorf("%s: modules_catalogue = %v, want unknown", name, got["modules_catalogue"])
		}
		for key := range got {
			if strings.HasPrefix(key, "module_") {
				t.Errorf("%s: unexpected key %s", name, key)
			}
		}
	}
}
