package telemetry

import "regexp"

// Modules is what the statistics read of the module list.
type Modules struct {
	Known     map[string]bool   // every module a catalogue lists (shipped or online); nil when no catalogue could be read
	Installed map[string]string // installed modules a catalogue lists: name -> version
	Catalogue string            // the online catalogue's serial, or the word for why none was read
}

var (
	// moduleName is osmodule's rule for a module's name.
	moduleName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	// moduleVersion is a module's tag, as the catalogue writes it.
	moduleVersion = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)
	catalogueWord = regexp.MustCompile(`^([0-9]{1,18}|off|none|unreadable|invalid|image)$`)
)

// modules is a module_<name> property per installed module, with its version, and modules_catalogue;
// modules_catalogue alone, "unknown", when the list cannot be had.
func (t *Telemetry) modules() map[string]any {
	properties := map[string]any{"modules_catalogue": unknown}
	if t.ListModules == nil {
		return properties
	}
	list, err := t.ListModules()
	if err != nil {
		return properties
	}
	if catalogueWord.MatchString(list.Catalogue) {
		properties["modules_catalogue"] = list.Catalogue
	}
	for name, version := range list.Installed {
		if !moduleName.MatchString(name) {
			continue
		}
		if !moduleVersion.MatchString(version) {
			version = unknown
		}
		properties["module_"+name] = version
	}
	return properties
}
