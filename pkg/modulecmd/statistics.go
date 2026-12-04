package modulecmd

import "strconv"

// Statistics is what the anonymous statistics read of the list: the modules a catalogue lists
// (known), those of them that are installed with their version ("unknown" when it cannot be read),
// and the online catalogue's serial, or the word for why none was read ("image" for the image
// provider, which reads none). A module no catalogue lists is left out of both; known is nil when
// no catalogue could be read at all, so that the statistics wait rather than take every module for unknown.
func (r ListResult) Statistics() (known map[string]bool, installed map[string]string, catalogue string) {
	known, installed = map[string]bool{}, map[string]string{}
	for _, m := range r.Modules {
		if !m.Catalogue {
			continue
		}
		known[m.Name] = true
		if m.Installed == nil {
			continue
		}
		installed[m.Name] = "unknown"
		if m.Installed.Version != nil {
			installed[m.Name] = *m.Installed.Version
		}
	}
	switch online := r.Catalogue.Online; {
	case online == nil:
		catalogue = "image"
	case online.OK:
		catalogue = strconv.FormatInt(online.Serial, 10)
	case online.Error != "":
		catalogue = online.Error
	default:
		catalogue = "unknown"
	}
	if !r.Catalogue.OK && (r.Catalogue.Online == nil || !r.Catalogue.Online.OK) {
		known = nil
	}
	return known, installed, catalogue
}
