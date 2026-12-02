package osreadiness

import (
	"context"
	"errors"
	"io/fs"
	"path"
	"slices"
	"strings"

	"github.com/ReCasaOS/CasaOS/pkg/osmodule"
)

func init() {
	register(
		Check{Code: "modules", Group: GroupPackages, Title: "No module of ReCasaOS needs care around the upgrade", Run: checkModules},
	)
}

// modulesDir is where the installer puts the manifest of each module it installed: <name>.json.
const modulesDir = "/etc/casaos/modules"

// stateDir is where the installer keeps what it put down of each module besides the manifest: <name>.files, <name>.dirs, <name>.version.
const stateDir = "/var/lib/casaos/modules"

// maxModules is how many manifests are read; a folder with more is a folder that cannot be told.
const maxModules = 32

// Why a module stands in the way, as the report says it.
const (
	moduleInvalid       = "invalid"
	moduleNoOSUpgrade   = "no_os_upgrade"
	moduleOSUnsupported = "os_unsupported"
)

// checkModules refuses an upgrade of a machine that has a module of ReCasaOS which has not said what it needs around the upgrade (no_os_upgrade), which does not run on the release the
// machine would be on after it (os_unsupported), or which cannot be told (invalid), and names the module. The modules that have said it are paused by the start of the upgrade and
// resumed after it, and the report says which. The manifest is read through the seam, checked against fixed patterns, and never run.
func checkModules(ctx context.Context, p Probe) Result {
	manifests, broken, res := readModules(ctx, p)
	if res != nil {
		return *res
	}
	target := ""
	if hop := SessionOf(ctx).Hop; hop != nil {
		target = hop.To.ID + ":" + hop.To.VersionID
	}
	// modules are the ones the result names: every module when they are all in order, and only the ones that are not when one is not
	var modules, refused, reasons []string
	say := func(name, reason string) {
		if name != "" {
			refused = append(refused, name)
		}
		if !slices.Contains(reasons, reason) {
			reasons = append(reasons, reason)
		}
	}
	if len(broken) > 0 {
		say("", moduleInvalid)
	}
	for _, manifest := range manifests {
		modules = append(modules, manifest.Name)
		switch {
		case manifest.OSUpgrade == nil:
			say(manifest.Name, moduleNoOSUpgrade)
		case target != "" && !slices.Contains(manifest.OS, target):
			say(manifest.Name, moduleOSUnsupported)
		}
	}
	if len(modules)+len(broken) == 0 {
		return pass()
	}
	slices.Sort(modules)
	slices.Sort(refused)
	slices.Sort(reasons)
	if len(reasons) == 0 {
		return Result{
			Severity: Info, Title: "The modules of ReCasaOS are paused during the upgrade",
			Detail: "Each module is asked to get ready (a virtualization module shuts its virtual machines down), is stopped, and is started again after the upgrade. " +
				"A module that cannot get ready in its time keeps the upgrade from starting.",
			Data: D{"modules": names(modules)}, Action: ActionNone,
		}
	}
	data := D{"modules": names(refused), "reasons": reasons}
	if len(broken) > 0 {
		data["invalid"] = names(broken)
	}
	return Result{
		Severity: Refuse, Title: "A module of ReCasaOS is not ready for the upgrade",
		Detail: "A module runs services and keeps data of its own: it must say what it needs around an operating system upgrade, and run on the new release. " +
			"Update the module to its latest version; if it is still named here, remove it, or upgrade by hand.",
		Data: data, Action: ActionNone,
	}
}

// InstalledModules are the modules on the box, for the upgrade, which pauses and resumes them: the manifests that can be read, and the names of the modules that cannot be told.
func InstalledModules(ctx context.Context, p Probe) (manifests []osmodule.Manifest, broken []string, err error) {
	manifests, broken, res := readModules(ctx, p)
	if res != nil {
		return nil, nil, errors.New("the folder of the modules cannot be read")
	}
	return manifests, broken, nil
}

// readModules reads the folder of the modules: the manifests that pass, the names of the modules that cannot be told (a manifest that does not pass, or lists and no manifest: an
// install or a remove that stopped half way), sorted, and a result when the folder itself cannot be told.
func readModules(ctx context.Context, p Probe) (manifests []osmodule.Manifest, broken []string, res *Result) {
	fail := func(r Result) ([]osmodule.Manifest, []string, *Result) { return nil, nil, &r }
	entries, err := p.ReadDir(ctx, modulesDir)
	if err != nil && !isNotExist(err) {
		return fail(unknown(err))
	}
	var files []string
	for _, entry := range entries {
		if strings.HasSuffix(entry, ".json") {
			files = append(files, entry)
		}
	}
	state, err := p.ReadDir(ctx, stateDir)
	if err != nil && !isNotExist(err) {
		return fail(unknown(err))
	}
	invalid := func(stem string) {
		// the name is the file's stem when it is one, and "unnamed" when it is not a name that the report may repeat
		if token(stem, 32) == "" {
			stem = "unnamed"
		}
		if !slices.Contains(broken, stem) {
			broken = append(broken, stem)
		}
	}
	half := 0
	for _, entry := range state {
		for _, suffix := range []string{".files", ".dirs", ".version"} {
			if stem, ok := strings.CutSuffix(entry, suffix); ok && !slices.Contains(files, stem+".json") && !slices.Contains(broken, stem) {
				half++
				if len(files)+half > maxModules {
					return fail(unknownWith(ReasonTooLarge))
				}
				invalid(stem)
			}
		}
	}
	if len(files)+half > maxModules {
		return fail(unknownWith(ReasonTooLarge))
	}
	for _, file := range files {
		manifest, err := readModule(ctx, p, file)
		if err != nil {
			invalid(strings.TrimSuffix(file, ".json"))
			continue
		}
		manifests = append(manifests, manifest)
	}
	slices.Sort(broken)
	return manifests, broken, nil
}

// readModule reads and checks the manifest of a file of the folder of modules: a regular file, no link, no larger than the bound.
func readModule(ctx context.Context, p Probe, file string) (osmodule.Manifest, error) {
	full := path.Join(modulesDir, file)
	info, err := p.Lstat(ctx, full)
	if err != nil {
		return osmodule.Manifest{}, err
	}
	if info.Mode&fs.ModeType != 0 || info.Size > osmodule.MaxBytes {
		return osmodule.Manifest{}, &osmodule.Invalid{Field: "file", Reason: osmodule.ReasonUnreadable}
	}
	raw, err := p.ReadFile(ctx, full)
	if err != nil {
		return osmodule.Manifest{}, err
	}
	return osmodule.Parse(file, raw)
}
