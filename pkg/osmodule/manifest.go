// Package osmodule reads the manifest of a ReCasaOS module: a component that is installed on its own (a service of its own, packages of its own) and that the core shows only when
// it is there. The manifest ships in the release archive of the module, and the installer copies it to /etc/casaos/modules/<name>.json.
//
// The file is data that the core can trust only as far as it validates it. Every name, unit, path and number in it is checked against a fixed pattern, an unknown field is an error,
// and nothing in it is ever run as a command, interpolated into a shell or opened as a path outside what the pattern allows: a manifest that does not pass is a module that
// cannot be told, and the core says so instead of guessing.
package osmodule

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Schema is the one version of the manifest that is read: a change of the format is a new number, so that it is never guessed at.
const Schema = 1

// MaxBytes is the most of a manifest that is read.
const MaxBytes = 64 << 10

// A Manifest is what a module says of itself.
type Manifest struct {
	Schema int `json:"schema"`
	// Name is the short name of the module ("virt"): the name of its file, and what the core calls it.
	Name string `json:"name"`
	// Title and Description are what the dashboard shows of the module, as text: printable characters and nothing else.
	Title       string `json:"title"`
	Description string `json:"description,omitempty"`
	// Component is the name of the component that is released (the repository), Unit its systemd unit, GatewayRoute where the gateway reaches it.
	Component    string   `json:"component"`
	Unit         string   `json:"unit"`
	GatewayRoute string   `json:"gateway_route"`
	Packages     Packages `json:"packages"`
	// MinReCasaOS is the oldest release of ReCasaOS that the module works with; OS the operating systems it supports ("debian:12", "ubuntu:24.04").
	MinReCasaOS string   `json:"min_recasaos"`
	OS          []string `json:"os"`
	// OSUpgrade is what the module needs around an upgrade of the operating system; a module that does not say is one that the upgrade refuses.
	OSUpgrade *OSUpgrade `json:"os_upgrade,omitempty"`
}

// Packages are the packages of the operating system that the module needs, for every architecture and for each.
type Packages struct {
	Common []string `json:"common,omitempty"`
	AMD64  []string `json:"amd64,omitempty"`
	ARM64  []string `json:"arm64,omitempty"`
}

// An OSUpgrade is what the core does around an upgrade of the operating system, declared and never scripted: the units it stops (after the module has said that it is ready), how long
// it waits for that, and three paths of the module's own API that it calls through the gateway with the internal secret.
type OSUpgrade struct {
	StopUnits          []string    `json:"stop_units"`
	StopTimeoutSeconds int         `json:"stop_timeout_seconds"`
	Maintenance        Maintenance `json:"maintenance"`
}

// Maintenance are the three calls: prepare (POST, idempotent) asks the module to get ready, status says whether it is, and resume is made once the unit is back after the restart and the
// module has checked what it depends on.
type Maintenance struct {
	Prepare string `json:"prepare"`
	Status  string `json:"status"`
	Resume  string `json:"resume"`
}

// An Invalid is why a manifest was not taken: the field that is wrong (a path through the manifest, from a fixed alphabet) and a code.
type Invalid struct {
	Field  string
	Reason string
}

func (e *Invalid) Error() string { return "the manifest is not valid: " + e.Field + " " + e.Reason }

// the reasons of an Invalid
const (
	ReasonUnreadable = "unreadable"
	ReasonTooLarge   = "too_large"
	ReasonFile       = "file_name"
	ReasonSchema     = "schema"
	ReasonValue      = "value"
	ReasonMissing    = "missing"
	ReasonTooMany    = "too_many"
	// ReasonImageOnly: a module of the system image (source image), which only the image provider of the core ([server] ImageManaged) starts; the module assistant installs archives
	ReasonImageOnly = "image_only"
)

func invalid(field, reason string) error { return &Invalid{Field: field, Reason: reason} }

var (
	nameRe      = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	componentRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9._-]{0,63}$`)
	unitRe      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9:_.@-]{0,63}\.service$`)
	routeRe     = regexp.MustCompile(`^/v[0-9]{1,2}/[a-z][a-z0-9_]{0,39}$`)
	callRe      = regexp.MustCompile(`^/[a-z0-9_.-]+(/[a-z0-9_.-]+){0,7}$`)
	packageRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9+.-]{1,63}$`)
	versionRe   = regexp.MustCompile(`^[0-9]{1,4}\.[0-9]{1,4}\.[0-9]{1,4}$`)
	osRe        = regexp.MustCompile(`^(debian|ubuntu):[0-9]{1,2}(\.[0-9]{2})?$`)
)

// reservedRoutes are the names, under any version, that the core and the services of the distribution answer on, which a module's route cannot be: the gateway sends a request to the
// route it knows the longest, and a module on one of these would be sent the requests that are meant for them. Every group of routes that route/v1.go registers is here (a test reads the
// router and says which is not), and the routes of the services that are not the core's own (the users, the storage and the apps).
var reservedRoutes = []string{
	"sys", "users", "usb", "disks", "storage", "cloud", "recover", "other", "zt", "samba", "file", "folder", "image", "notify", "gateway", "casaos", "app_management", "message_bus",
	"local_storage", "port", "driver", "batch", "test", "health", "apps", "container", "fleet", "share", "domains",
}

// the bounds of the lists and of the wait
const (
	maxPackages     = 32
	maxPackagesAll  = 40
	maxOS           = 16
	maxStopUnits    = 8
	maxStopSeconds  = 3600
	maxTitleRunes   = 60
	maxDescRunes    = 300
	manifestSuffix  = ".json"
	maxCallSegments = 8
)

// FileName is the name of the file of a module.
func FileName(name string) string { return name + manifestSuffix }

// Parse reads the manifest that is in the file named file (the base name, "virt.json") and checks everything in it. The name inside must be the name of the file.
func Parse(file string, raw []byte) (Manifest, error) {
	var m Manifest
	name, ok := strings.CutSuffix(file, manifestSuffix)
	if !ok || !nameRe.MatchString(name) {
		return m, invalid("file", ReasonFile)
	}
	if len(raw) > MaxBytes {
		return m, invalid("file", ReasonTooLarge)
	}
	if err := decodeStrict(raw, &m); err != nil {
		return Manifest{}, invalid("file", ReasonUnreadable)
	}
	if err := validate(m, name); err != nil {
		return Manifest{}, err
	}
	return m, nil
}

func validate(m Manifest, name string) error {
	if m.Schema != Schema {
		return invalid("schema", ReasonSchema)
	}
	if m.Name != name {
		return invalid("name", ReasonValue)
	}
	if n := utf8.RuneCountInString(m.Title); n > maxTitleRunes || !printable(m.Title) || !shows(m.Title) {
		return invalid("title", ReasonValue)
	}
	if utf8.RuneCountInString(m.Description) > maxDescRunes || !printable(m.Description) {
		return invalid("description", ReasonValue)
	}
	for _, c := range []struct {
		field, value string
		re           *regexp.Regexp
	}{
		{"component", m.Component, componentRe}, {"unit", m.Unit, unitRe}, {"gateway_route", m.GatewayRoute, routeRe}, {"min_recasaos", m.MinReCasaOS, versionRe},
	} {
		if c.value == "" {
			return invalid(c.field, ReasonMissing)
		}
		if !c.re.MatchString(c.value) {
			return invalid(c.field, ReasonValue)
		}
	}
	if _, name, _ := strings.Cut(strings.TrimPrefix(m.GatewayRoute, "/"), "/"); slices.Contains(reservedRoutes, name) {
		return invalid("gateway_route", ReasonValue)
	}
	if !ValidUnit(m.Unit) {
		return invalid("unit", ReasonValue)
	}
	for _, c := range []struct {
		field string
		list  []string
	}{{"packages.common", m.Packages.Common}, {"packages.amd64", m.Packages.AMD64}, {"packages.arm64", m.Packages.ARM64}} {
		if err := listOf(c.field, c.list, ValidPackageName, maxPackages); err != nil {
			return err
		}
	}
	if len(m.Packages.Common)+len(m.Packages.AMD64)+len(m.Packages.ARM64) > maxPackagesAll {
		return invalid("packages", ReasonTooMany)
	}
	if len(m.OS) == 0 {
		return invalid("os", ReasonMissing)
	}
	if err := listOf("os", m.OS, osRe.MatchString, maxOS); err != nil {
		return err
	}
	if m.OSUpgrade != nil {
		return validateOSUpgrade(*m.OSUpgrade, m.GatewayRoute, m.Unit)
	}
	return nil
}

// validateOSUpgrade checks the section of a manifest that says what the upgrade of the operating system does around the module: the units it stops are the module's own unit and no
// other, so that a module cannot have the services of the system stopped for it.
func validateOSUpgrade(u OSUpgrade, route, unit string) error {
	if len(u.StopUnits) == 0 {
		return invalid("os_upgrade.stop_units", ReasonMissing)
	}
	if err := listOf("os_upgrade.stop_units", u.StopUnits, func(s string) bool { return s == unit }, maxStopUnits); err != nil {
		return err
	}
	if u.StopTimeoutSeconds < 1 || u.StopTimeoutSeconds > maxStopSeconds {
		return invalid("os_upgrade.stop_timeout_seconds", ReasonValue)
	}
	for _, c := range []struct{ field, value string }{
		{"os_upgrade.maintenance.prepare", u.Maintenance.Prepare}, {"os_upgrade.maintenance.status", u.Maintenance.Status}, {"os_upgrade.maintenance.resume", u.Maintenance.Resume},
	} {
		if c.value == "" {
			return invalid(c.field, ReasonMissing)
		}
		// a call is a path under the module's own route, made of the characters of a path and nothing that goes up, empties a segment or asks for a query
		rest, ok := strings.CutPrefix(c.value, route)
		if !ok || !callRe.MatchString(rest) || strings.Contains(c.value, "..") || strings.Contains(c.value, "//") {
			return invalid(c.field, ReasonValue)
		}
	}
	return nil
}

// listOf checks that every element is valid and that there are no more than max, and none twice.
func listOf(field string, values []string, valid func(string) bool, max int) error {
	if len(values) > max {
		return invalid(field, ReasonTooMany)
	}
	for i, v := range values {
		if !valid(v) || slices.Index(values, v) != i {
			return invalid(field, ReasonValue)
		}
	}
	return nil
}

// reservedUnits are the units of the box that a module's unit cannot be: the transient units with which the core changes the box (the update of ReCasaOS, of the packages and of Docker,
// the upgrade of the operating system and its measures), which the rest of the box waits for while they run; the services of the core and of the distribution; and the units of apt, which
// the plan of an install counts as a package manager at work. The prefixes are the units of the jobs of the modules (casaos-module-<name>.service: a module of that unit would be stopped by
// its own remove, and would keep the box busy), those of the installer's update of each module (casaos-update-modules-<name>-<timestamp>.service, which the box waits for as well), and
// the instances of the template that mounts a USB disk.
var (
	reservedUnits = []string{
		"casaos-update.service", "casaos-package-update.service", "casaos-docker-update.service", "casaos-os-upgrade.service", "casaos-os-upgrade-measure.service",
		"casaos-update-modules.service", "casaos-nvidia-toolkit.service", "casaos-podman.service", "casaos-podman-firewall.service",
		"casaos.service", "casaos-gateway.service", "casaos-user-service.service", "casaos-message-bus.service", "casaos-local-storage.service", "casaos-app-management.service",
		"rclone.service", "casaos-wsdd.service",
		"apt-daily.service", "apt-daily-upgrade.service",
	}
	reservedUnitPrefixes = []string{"casaos-module-", "casaos-update-modules-", "usb-mount@"}
)

// ValidUnit says whether a text is the unit of a module: a service by the pattern of the manifest that is none of the reserved ones.
func ValidUnit(s string) bool {
	return unitRe.MatchString(s) && !slices.Contains(reservedUnits, s) && !slices.ContainsFunc(reservedUnitPrefixes, func(p string) bool { return strings.HasPrefix(s, p) })
}

// ValidName says whether a text is the name of a module: the rule of the name in a manifest, which is also the rule of the name in a catalogue, of a unit's name and of the name in an address.
func ValidName(s string) bool { return nameRe.MatchString(s) }

// ValidPackageName says whether a name is one that may be handed to apt as a package: lower case letters, digits, "+", "." and "-", two to 64 characters, the first a letter or a digit.
// A name that ends in "-" or "+" is refused although the pattern of Debian takes it, because the command line of apt reads that last character as an order ("pkg-" removes pkg), and so is
// one that ends in ".deb", which apt reads as the path of a file.
func ValidPackageName(s string) bool {
	return packageRe.MatchString(s) && !strings.HasSuffix(s, "-") && !strings.HasSuffix(s, "+") && !strings.HasSuffix(s, ".deb")
}

// blanks are the characters that are printable and print as nothing: the blank of Braille, and the fillers of Hangul, which the letters of their script do not need and which a name
// can be made of to look empty.
const blanks = "\u2800\u115f\u1160\u3164\uffa0"

// shows says whether a text has in it something that a person sees: a letter, a number, a punctuation mark or a symbol, and not one of blanks.
func shows(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool {
		return (unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsPunct(r) || unicode.IsSymbol(r)) && !strings.ContainsRune(blanks, r)
	})
}

// printable says whether a text is made of printable characters only: letters, marks, numbers, punctuation, symbols and the space, and not the replacement character that stands for
// bytes that were not text. A text goes to the dashboard as it is, and a control, a mark that turns the line round or a space that cannot be seen is no part of a title.
func printable(s string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool { return !unicode.IsPrint(r) || r == utf8.RuneError })
}

// decodeStrict decodes the JSON text raw into dst, a pointer to a struct, and refuses what another reader of the same text (jq in the installer, the dashboard) could read otherwise: bytes
// that are not UTF-8 (the decoder of Go turns them into U+FFFD), a key that comes twice, a key that is a known one only because the decoder of Go folds the case (it takes "NAME" for
// "name", and the long s for an s), a field that is not known; words after the value are an error of the decoder.
func decodeStrict(raw []byte, dst any) error {
	if !utf8.Valid(raw) {
		return errors.New("not UTF-8")
	}
	if err := noRepeatedKey(raw); err != nil {
		return err
	}
	var tree any
	if err := json.Unmarshal(raw, &tree); err != nil {
		return err
	}
	if !exactKeys(tree, reflect.TypeOf(dst)) {
		return errors.New("a key is not a field")
	}
	return json.Unmarshal(raw, dst)
}

// exactKeys says whether every key of every object of the tree (the generic reading of a document) is, letter for letter, the name that a field of the type t has in its json tag.
func exactKeys(tree any, t reflect.Type) bool {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch v := tree.(type) {
	case map[string]any:
		if t.Kind() != reflect.Struct {
			return true // (what the type does not take, the decoder says)
		}
		for key, child := range v {
			field, ok := fieldTagged(t, key)
			if !ok || !exactKeys(child, field.Type) {
				return false
			}
		}
	case []any:
		if t.Kind() == reflect.Slice {
			for _, child := range v {
				if !exactKeys(child, t.Elem()) {
					return false
				}
			}
		}
	}
	return true
}

func fieldTagged(t reflect.Type, key string) (reflect.StructField, bool) {
	for i := range t.NumField() {
		if name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ","); name == key {
			return t.Field(i), true
		}
	}
	return reflect.StructField{}, false
}

// noRepeatedKey walks the tokens of a JSON document and refuses a key that comes twice in one object: the decoder would take the last, and another reader of the same file (the installer's
// jq) another.
func noRepeatedKey(raw []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	var seen []map[string]bool
	var keyNext []bool
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		switch t := token.(type) {
		case json.Delim:
			switch t {
			case '{':
				seen = append(seen, map[string]bool{})
				keyNext = append(keyNext, true)
			case '[':
				seen = append(seen, nil)
				keyNext = append(keyNext, false)
			default:
				seen, keyNext = seen[:len(seen)-1], keyNext[:len(keyNext)-1]
				if n := len(keyNext); n > 0 && seen[n-1] != nil {
					keyNext[n-1] = true
				}
			}
			continue
		case string:
			if n := len(keyNext); n > 0 && seen[n-1] != nil && keyNext[n-1] {
				if seen[n-1][t] {
					return fmt.Errorf("a key comes twice")
				}
				seen[n-1][t] = true
				keyNext[n-1] = false
				continue
			}
		}
		if n := len(keyNext); n > 0 && seen[n-1] != nil {
			keyNext[n-1] = true
		}
	}
}
