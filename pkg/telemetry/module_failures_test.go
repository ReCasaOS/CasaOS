package telemetry

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// knowing is a module list where a catalogue lists names.
func knowing(names ...string) func() (Modules, error) {
	return func() (Modules, error) {
		known := map[string]bool{}
		for _, name := range names {
			known[name] = true
		}
		return Modules{Known: known, Catalogue: "17"}, nil
	}
}

func moduleMarker(t *testing.T, root, name, content string) {
	t.Helper()
	write(t, root, moduleFailedDir+"/"+name, content)
}

const mcpFailed = "kind=update\nfrom=v0.4.0\nto=v0.5.0\nstep=rollback_units\nundo=rolled_back\n"

func TestAFailedModuleIsSent(t *testing.T) {
	c, endpoint := newCapture(t, http.StatusOK)
	tel, root := fixture(t, endpoint)
	tel.ListModules = knowing("mcp")
	saveState(t, tel, counted)
	moduleMarker(t, root, "mcp", mcpFailed)

	tel.Check(context.Background())

	if got := c.events(); !reflect.DeepEqual(got, []string{"module_failed"}) {
		t.Fatalf("events = %v, want [module_failed]", got)
	}
	properties, _ := c.all()[0].body["properties"].(map[string]any)
	want := map[string]any{"module": "mcp", "kind": "update", "from_version": "v0.4.0", "to_version": "v0.5.0", "step": "rollback_units", "undo": "rolled_back", "distribution": "v0.5.0"}
	for key, value := range want {
		if properties[key] != value {
			t.Errorf("%s = %v, want %v", key, properties[key], value)
		}
	}
	if exists(t, root, moduleFailedDir+"/mcp") {
		t.Fatal("the marker is still there after it was sent")
	}
}

func TestAFailedModuleNoCatalogueKnowsIsDeletedUnsent(t *testing.T) {
	c, endpoint := newCapture(t, http.StatusOK)
	tel, root := fixture(t, endpoint)
	tel.ListModules = knowing()
	saveState(t, tel, counted)
	moduleMarker(t, root, "mine", mcpFailed)

	tel.Check(context.Background())

	if len(c.all()) != 0 {
		t.Fatalf("events = %v, want none", c.events())
	}
	if exists(t, root, moduleFailedDir+"/mine") {
		t.Fatal("the marker of a module no catalogue knows is still there")
	}
}

func TestFailedModulesWaitWhenTheListCannotBeRead(t *testing.T) {
	failing := func() (Modules, error) { return Modules{}, errors.New("unreadable") }
	for name, list := range map[string]func() (Modules, error){"error": failing, "nil": nil} {
		t.Run(name, func(t *testing.T) {
			c, endpoint := newCapture(t, http.StatusOK)
			tel, root := fixture(t, endpoint)
			tel.ListModules = list
			saveState(t, tel, counted)
			moduleMarker(t, root, "mcp", mcpFailed)

			tel.Check(context.Background())

			if len(c.all()) != 0 {
				t.Fatalf("events = %v, want none", c.events())
			}
			if !exists(t, root, moduleFailedDir+"/mcp") {
				t.Fatal("the marker was deleted although the list could not be read")
			}
		})
	}
}

func TestFailedModulesWaitWhenNoCatalogueWasRead(t *testing.T) {
	c, endpoint := newCapture(t, http.StatusOK)
	tel, root := fixture(t, endpoint)
	tel.ListModules = func() (Modules, error) { return Modules{Catalogue: "none"}, nil } // Known nil: no catalogue read
	saveState(t, tel, counted)
	moduleMarker(t, root, "mcp", mcpFailed)

	tel.Check(context.Background())

	if len(c.all()) != 0 {
		t.Fatalf("events = %v, want none", c.events())
	}
	if !exists(t, root, moduleFailedDir+"/mcp") {
		t.Fatal("the marker was deleted although no catalogue could be read")
	}
}

func TestFailedModuleNamesOutOfRule(t *testing.T) {
	c, endpoint := newCapture(t, http.StatusOK)
	tel, root := fixture(t, endpoint)
	tel.ListModules = knowing("mcp", "sub", "Bad", ".tmp")
	saveState(t, tel, counted)
	moduleMarker(t, root, ".tmp", mcpFailed)
	moduleMarker(t, root, "Bad", mcpFailed)
	if err := os.MkdirAll(filepath.Join(root, moduleFailedDir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}

	tel.Check(context.Background())

	if len(c.all()) != 0 {
		t.Fatalf("events = %v, want none", c.events())
	}
	for _, name := range []string{".tmp", "Bad", "sub"} {
		if exists(t, root, moduleFailedDir+"/"+name) {
			t.Errorf("%s is still there", name)
		}
	}
}

func TestAtMostTwentyFailedModulesAPass(t *testing.T) {
	c, endpoint := newCapture(t, http.StatusOK)
	tel, root := fixture(t, endpoint)
	var names []string
	for i := 1; i <= 25; i++ {
		names = append(names, fmt.Sprintf("m%02d", i))
		moduleMarker(t, root, names[i-1], mcpFailed)
	}
	tel.ListModules = knowing(names...)
	saveState(t, tel, counted)

	tel.Check(context.Background())

	var sent []any
	for _, r := range c.all() {
		properties, _ := r.body["properties"].(map[string]any)
		sent = append(sent, properties["module"])
	}
	if len(sent) != 20 || sent[0] != "m01" || sent[19] != "m20" {
		t.Fatalf("sent = %v, want m01 to m20", sent)
	}
	left, _ := os.ReadDir(filepath.Join(root, moduleFailedDir))
	if len(left) != 5 {
		t.Fatalf("%d markers left, want 5", len(left))
	}
}

func TestFailedModuleValues(t *testing.T) {
	cases := []struct {
		marker     map[string]string
		key, value string
	}{
		{map[string]string{"kind": "purge"}, "kind", "unknown"},
		{map[string]string{"kind": "remove"}, "kind", "remove"},
		{map[string]string{"from": "none"}, "from_version", "none"},
		{map[string]string{"to": "none"}, "to_version", "none"},
		{map[string]string{"to": "latest"}, "to_version", "unknown"},
		{map[string]string{"undo": ""}, "undo", "none"},
		{map[string]string{"undo": "none"}, "undo", "none"},
		{map[string]string{"undo": "rolled_back_with_left"}, "undo", "rolled_back_with_left"},
		{map[string]string{"undo": "maybe"}, "undo", "unknown"},
		{map[string]string{"step": "Step 1"}, "step", "unknown"},
	}
	for _, tc := range cases {
		if got := moduleFailedProperties("mcp", tc.marker)[tc.key]; got != tc.value {
			t.Errorf("%v gives %s = %v, want %s", tc.marker, tc.key, got, tc.value)
		}
	}
}

func TestFailedModulesAreDeletedWhenOff(t *testing.T) {
	c, endpoint := newCapture(t, http.StatusOK)
	tel, root := fixture(t, endpoint)
	tel.ListModules = knowing("mcp")
	saveState(t, tel, State{Enabled: false, ID: "box-id"})
	moduleMarker(t, root, "mcp", mcpFailed)

	tel.Check(context.Background())

	if len(c.all()) != 0 {
		t.Fatalf("events = %v, want none", c.events())
	}
	if exists(t, root, moduleFailedDir+"/mcp") {
		t.Fatal("the marker is still there with the statistics off")
	}
}
