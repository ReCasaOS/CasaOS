package ipv4conf

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
)

var hostLabel = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)

// Dispatch says whether a command line is `casaos network ...`, and gives what follows.
func Dispatch(args []string) (rest []string, ok bool) {
	if len(args) >= 2 && args[1] == "network" {
		return args[2:], true
	}
	return nil, false
}

const usage = `usage:
  casaos network list                 the wired cards, their manager and the trial that is open
  casaos network apply <card> <json>  start a trial: {"method":"static","address":...} or {"method":"dhcp"}
  casaos network keep <id> <code>     keep the new setting
  casaos network revert [<id>]        go back to the old setting now
  casaos network revert-at <id>       wait for the trial's deadline, then go back unless it was kept (the timer runs this)
  casaos network recover              go back if a trial was left open (the core does this at its start)`

// Run runs the command and returns its exit status.
func Run(args []string) int { return Default.run(context.Background(), args, os.Stdout, os.Stderr) }

func (m *Manager) run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	if os.Geteuid() != 0 && m == Default {
		fmt.Fprintln(stderr, "run this as root")
		return 2
	}
	var out any
	var err error
	switch {
	case args[0] == "list" && len(args) == 1:
		list, trial := m.List(ctx)
		out = map[string]any{"interfaces": list, "trial": trial, "last": m.LastTrial()}
	case args[0] == "apply" && len(args) == 3:
		m.say = func(text string) { fmt.Fprintln(stderr, text) }
		out, err = m.Apply(ctx, args[1], []byte(args[2]), false)
	case args[0] == "keep" && len(args) == 3:
		out, err = m.Keep(ctx, args[1], args[2])
	case args[0] == "revert" && len(args) == 2:
		err = m.Revert(ctx, args[1], EndAsked, nil)
		out = m.LastTrial()
	case args[0] == "revert-at" && len(args) == 2:
		err = m.ReverterRun(ctx, args[1])
		out = m.LastTrial()
	case args[0] == "revert" && len(args) == 1:
		err = m.Revert(ctx, "", EndAsked, nil)
		out = m.LastTrial()
	case args[0] == "recover" && len(args) == 1:
		m.RecoverAtStart(ctx)
		out = m.LastTrial()
	default:
		fmt.Fprintln(stderr, usage)
		return 2
	}
	if err != nil {
		b, _ := json.Marshal(err)
		fmt.Fprintf(stderr, "%v %s\n", err, b)
		return 1
	}
	b, _ := json.MarshalIndent(out, "", "  ")
	fmt.Fprintln(stdout, string(b))
	return 0
}

// MDNS is the box's name on the local network, <hostname>.local, when avahi-daemon runs; or "".
func (m *Manager) MDNS(ctx context.Context) string {
	if !m.sys.active(ctx, "avahi-daemon") {
		return ""
	}
	host, err := os.Hostname()
	if err != nil || !hostLabel.MatchString(host) {
		return ""
	}
	return host + ".local"
}
