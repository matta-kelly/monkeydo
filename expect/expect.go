// Package expect is the units a node should have running, as monkeydo's lanes keep them, said as metrics each tick. An
// alert on a unit that failed sees only what systemd calls failed: a unit that stops cleanly (exit 0) ends inactive and
// stays so, and a unit that is not there is never seen. This says what should run, so the alert can ask what does not.
//
// The units are those the containers lane keeps (each .container and .kube of git and of the apps' releases, in the
// system's scope and in each account's) and those the units lane lists, less what is normally inactive: a oneshot that
// does not stay active, and a service a timer, a path or a socket starts (systemd's TriggeredBy), which is read from the
// unit as systemd has it, never from a list. A unit git declares stopped (lanes/units/stops.go) is said with 0 and its
// reason, so a dashboard shows a stop on purpose.
//
// node_exporter's systemd collector reads the system's systemd only, and only the names its filter lets through, so it
// does not see an account's units (loke's): each unit's state is said here as well, as monkeydo read it at the tick.
package expect

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/matta-kelly/monkeydo/engine"
	"github.com/matta-kelly/monkeydo/lanes/containers"
	unitlane "github.com/matta-kelly/monkeydo/lanes/units"
	"github.com/matta-kelly/monkeydo/node"
	sd "github.com/matta-kelly/monkeydo/units"
)

// File is the metrics file in the textfile collector's folder, beside the tick's own (monkeydo.prom).
const File = "monkeydo_units.prom"

// ReasonMax is the longest reason a metric label holds, in characters.
const ReasonMax = 60

// Unit is one unit a node's lanes keep, and what systemd says of it.
type Unit struct {
	Scope    string // root, or an account
	Name     string // the unit, as <name>.service
	Expected bool   // it should be active; false is a unit git declares stopped
	Reason   string // why it is declared stopped
	State    string // its ActiveState in its own systemd, "" for a unit that is not loaded
	Load     string // its LoadState: not-found for a unit that is not there
}

// Collect is the units of the node: root's and each account the containers lane has, with what systemd says of each.
// recorded are the lanes the last tick's record holds (an account whose folder left git is still there until its units
// are removed). A scope that cannot be read is an error, and says none.
func Collect(ctx context.Context, n node.Node, src engine.Source, recorded []string) ([]Unit, error) {
	stops, err := unitlane.Stops(src)
	if err != nil {
		return nil, err
	}
	declared := map[string]unitlane.Stop{}
	for _, s := range stops {
		declared[s.Key()] = s
	}
	candidates := map[string]map[string]bool{} // scope -> unit names
	add := func(scope, unit string) {
		if candidates[scope] == nil {
			candidates[scope] = map[string]bool{}
		}
		candidates[scope][unit] = true
	}
	scopes := []string{unitlane.Root}
	scopes = append(scopes, containers.Scopes(src, recorded)...)
	for _, scope := range scopes {
		lane := containers.Lane{Node: n}
		if scope != unitlane.Root {
			lane.Account = scope
		}
		want, err := lane.Install(ctx, src)
		if err != nil && !isNothing(err) {
			return nil, fmt.Errorf("%s: %v", scope, err)
		}
		for file, data := range want {
			if ext := filepath.Ext(file); strings.Contains(file, "/") || (ext != ".container" && ext != ".kube") || sd.Job(data) {
				continue
			}
			add(scope, containers.Unit(file))
		}
	}
	listed, err := unitlane.Read(src)
	if err != nil {
		return nil, err
	}
	for _, u := range listed {
		add(unitlane.Root, u)
	}
	for key := range declared {
		scope, unit, _ := strings.Cut(key, "/")
		add(scope, unit)
	}

	var out []Unit
	for _, scope := range sortedKeys(candidates) {
		ctl := sd.System(n)
		if scope != unitlane.Root {
			if _, err := node.LookupAccount(ctx, n, scope); err != nil {
				continue // the account is not on the node yet: it has no units to be down
			}
			ctl = sd.Account(n, scope)
		}
		for _, name := range sortedKeys(candidates[scope]) {
			u := Unit{Scope: scope, Name: name, Expected: true}
			if s, ok := declared[scope+"/"+name]; ok {
				u.Expected, u.Reason = false, s.Reason
			}
			props, err := show(ctx, ctl, name)
			if err != nil {
				return nil, err
			}
			u.Load, u.State = props["LoadState"], props["ActiveState"]
			if u.Expected && quiet(name, props) {
				continue
			}
			out = append(out, u)
		}
	}
	return out, nil
}

func isNothing(err error) bool {
	return strings.Contains(err.Error(), containers.ErrNothingToInstall.Error())
}

// quiet is whether a unit is normally inactive: a oneshot that does not stay active, or a service that a timer, a path
// or a socket starts. A unit that is not loaded is never quiet: its absence is what an alert is for.
func quiet(name string, p map[string]string) bool {
	if p["LoadState"] != "loaded" || !strings.HasSuffix(name, ".service") {
		return false
	}
	if p["Type"] == "oneshot" && p["RemainAfterExit"] != "yes" {
		return true
	}
	return strings.TrimSpace(p["TriggeredBy"]) != ""
}

// show is the properties of a unit that decide what is expected of it.
func show(ctx context.Context, ctl sd.Ctl, unit string) (map[string]string, error) {
	out, err := ctl(ctx, sd.Show, "-p", "LoadState", "-p", "ActiveState", "-p", "Type", "-p", "RemainAfterExit", "-p", "TriggeredBy", unit)
	if err != nil {
		return nil, fmt.Errorf("systemctl show %s: %v", unit, err)
	}
	props := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			props[k] = v
		}
	}
	return props, nil
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Text is the units as metrics, in the Prometheus text format: monkeydo_unit_expected for each (1, or 0 with the reason of
// a declared stop), and monkeydo_unit_state for each as its systemd has it (state "not-found" for a unit that is not
// there), which is the only state of an account's units that reaches Mimir.
func Text(units []Unit) string {
	var b bytes.Buffer
	b.WriteString("# HELP monkeydo_unit_expected 1 for a unit monkeydo's lanes keep that should be active, 0 for one git declares stopped, with its reason\n# TYPE monkeydo_unit_expected gauge\n")
	for _, u := range units {
		if u.Expected {
			fmt.Fprintf(&b, "monkeydo_unit_expected{scope=%q,unit=%q} 1\n", u.Scope, u.Name)
		} else {
			fmt.Fprintf(&b, "monkeydo_unit_expected{scope=%q,unit=%q,reason=%q} 0\n", u.Scope, u.Name, label(u.Reason))
		}
	}
	b.WriteString("# HELP monkeydo_unit_state a unit above in its own systemd, as monkeydo read it at the tick: its ActiveState, or not-found\n# TYPE monkeydo_unit_state gauge\n")
	for _, u := range units {
		state := u.State
		if u.Load != "loaded" {
			state = "not-found"
		}
		fmt.Fprintf(&b, "monkeydo_unit_state{scope=%q,unit=%q,state=%q} 1\n", u.Scope, u.Name, state)
	}
	return b.String()
}

// label is a reason short enough for a label, with nothing in it a label cannot hold.
func label(reason string) string {
	reason = strings.Join(strings.Fields(strings.NewReplacer("\"", "'", "\\", "/").Replace(reason)), " ")
	if r := []rune(reason); len(r) > ReasonMax {
		return string(r[:ReasonMax-3]) + "..."
	}
	return reason
}

// Write puts the metrics at path through path.tmp and a rename, so a reader never sees half of them.
func Write(path string, units []Unit) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(path+".tmp", []byte(Text(units)), 0o644); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}
