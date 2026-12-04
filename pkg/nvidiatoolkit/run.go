// Package nvidiatoolkit reads back, from its log, the job that installs the NVIDIA Container
// Toolkit. Like the Docker update, the job reports in a log file that apt and dpkg also write to:
// a line is the unit's word only if it has the shape of a marker and carries the run's nonce.
package nvidiatoolkit

import (
	"strings"
	"time"

	"github.com/ReCasaOS/CasaOS/pkg/dockerpkg"
)

const (
	Unit       = "casaos-nvidia-toolkit.service"
	MarkPrefix = "CASAOS_NVIDIA_TOOLKIT_"
	// KeyFingerprint is the fingerprint the repository key must have before it is installed.
	KeyFingerprint = "C95B321B61E88C1809C4F759DDCAE044F796ECB0"
)

// Run.State
const (
	StateIdle       = "idle"
	StateRunning    = "running"
	StateFinalizing = "finalizing" // a terminal marker was seen while the unit is still active (dockerpkg has no such state: this reader's own)
	StateSucceeded  = "succeeded"
	StateFailed     = "failed"
)

// Run.Phase
const (
	PhasePreparing   = "preparing"
	PhaseRepository  = "repository"
	PhaseInstalling  = "installing"
	PhaseConfiguring = "configuring"
)

// Run.Outcome
const OutcomeSuccess = "success"

// Run.ErrorCode
const (
	FailGuard      = "guard"
	FailKey        = "key"
	FailRepository = "repository"
	FailInstall    = "install"
	FailConfigure  = "configure"
	// FailStart is a unit systemd could not start: the core writes it, in the log's last line.
	FailStart = "start"
	// FailNoResult is the reader's own: a run whose unit ended without a terminal marker. No line says it.
	FailNoResult = "no_result"
)

type Run struct {
	State     string `json:"state"`      // idle | running | finalizing | succeeded | failed
	Phase     string `json:"phase"`      // preparing | repository | installing | configuring; "" once the run is over
	Outcome   string `json:"outcome"`    // "" | success
	ErrorCode string `json:"error_code"` // guard | key | repository | install | configure | start | no_result
	Log       string `json:"log"`        // the log without the marker lines
}

// NewNonce is the Docker update's: 16 random bytes in lower case hex.
func NewNonce() (string, error) { return dockerpkg.NewNonce() }

// markerOf splits "<MarkPrefix><NAME> <nonce> [fields]" when the nonce is the run's.
func markerOf(line, nonce string) (name string, fields []string, ok bool) {
	rest, found := strings.CutPrefix(line, MarkPrefix)
	if !found {
		return "", nil, false
	}
	name, rest, found = strings.Cut(rest, " ")
	if !found {
		return "", nil, false
	}
	given, rest, _ := strings.Cut(rest, " ")
	if given != nonce {
		return "", nil, false
	}
	return name, strings.Fields(rest), true
}

// validFailCode says whether a code is one a FAILED line carries: the unit's, and the core's start.
func validFailCode(code string) bool {
	switch code {
	case FailGuard, FailKey, FailRepository, FailInstall, FailConfigure, FailStart:
		return true
	}
	return false
}

// ParseRun rebuilds a run from its log; active says whether the unit still runs. The nonce is the
// one on the first line, which must be a QUEUED marker; without one the run is idle. After that a
// marker counts only with that nonce and a time and nothing more (FAILED: and its code), as dockerpkg reads
// its own; a phase marker counts once, which a later copy of it does not change, and the last valid terminal
// wins. A line that is no marker (a second QUEUED among them) is the log shown.
func ParseRun(log string, active bool) Run {
	head, tail, _ := strings.Cut(log, "\n")
	first := strings.Split(strings.TrimRight(head, "\r"), " ")
	if len(first) != 3 || first[0] != MarkPrefix+"QUEUED" || !dockerpkg.ValidNonce(first[1]) {
		return Run{State: StateIdle}
	}
	if _, err := time.Parse(time.RFC3339, first[2]); err != nil {
		return Run{State: StateIdle}
	}
	nonce := first[1]
	var run Run
	var visible []string
	var started, repository, installed bool
	terminal, outcome, code := false, "", ""
	lines := strings.Split(tail, "\n")
	if n := len(lines); n > 0 && lines[n-1] == "" {
		lines = lines[:n-1]
	}
	for _, raw := range lines {
		line := strings.TrimRight(raw, "\r")
		name, fields, ok := markerOf(line, nonce)
		if ok {
			if len(fields) == 0 {
				ok = false
			} else if _, err := time.Parse(time.RFC3339, fields[0]); err != nil {
				ok = false
			}
		}
		if ok && name != "FAILED" && len(fields) != 1 {
			ok = false
		}
		if ok {
			switch name {
			case "STARTED":
				started = true
			case "REPOSITORY":
				repository = true
			case "INSTALLED":
				installed = true
			case "SUCCESS":
				terminal, outcome, code = true, OutcomeSuccess, ""
			case "FAILED":
				if len(fields) != 2 || !validFailCode(fields[1]) {
					ok = false
				} else {
					terminal, outcome, code = true, "", fields[1]
				}
			default:
				ok = false
			}
		}
		if !ok {
			visible = append(visible, line)
		}
	}
	if len(visible) > 0 {
		run.Log = strings.Join(visible, "\n") + "\n"
	}
	phase := PhasePreparing
	switch {
	case installed:
		phase = PhaseConfiguring
	case repository:
		phase = PhaseInstalling
	case started:
		phase = PhaseRepository
	}
	switch {
	case terminal && active:
		run.State, run.Outcome, run.ErrorCode = StateFinalizing, outcome, code
	case terminal && code == "":
		run.State, run.Outcome = StateSucceeded, outcome
	case terminal:
		run.State, run.ErrorCode = StateFailed, code
	case active:
		run.State, run.Phase = StateRunning, phase
	case !started:
		run.State, run.ErrorCode = StateFailed, FailStart
	default:
		run.State, run.ErrorCode = StateFailed, FailNoResult
	}
	return run
}
