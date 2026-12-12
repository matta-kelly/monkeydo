package units

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/matta-kelly/monkeydo/engine"
	"github.com/matta-kelly/monkeydo/node"
	sd "github.com/matta-kelly/monkeydo/units"
)

// A stop on purpose is declared in git, in the node's units file, beside the units that run:
//
//	stop <unit> <reason>
//	stop <account>/<unit> <reason>
//
// The unit is any unit of the system's systemd (a service, timer, socket or path), a Quadlet's as well as a listed one,
// or of an account's systemd with the account before a slash. The reason is plain words and is required: it is on the
// metric a dashboard shows (monkeydo_unit_expected 0), so a stop is visible on the map and never only silenced in an
// alert. The lane keeps a declared unit stopped: it stops one that runs, and the containers lane never restarts it when
// its file changes. A line that leaves git ends the stop, and the lane starts the unit once, since git no longer says
// it is stopped. A unit that stops by itself, or by hand, and is not declared, is an alert.

// Root is the scope of the system's systemd.
const Root = "root"

// stopPrefix is what the record's marker of a declared stop starts with (the lane's things are units, and these).
const stopPrefix = "stopped:"

// A Stop is a unit git declares stopped, in a scope (Root or an account), with the reason.
type Stop struct {
	Scope, Unit, Reason string
}

// Key is the stop's name in a set: scope/unit.
func (s Stop) Key() string { return s.Scope + "/" + s.Unit }

// Stops are the stops the node's units file declares, in order of scope and unit. A malformed line is an error, as is a
// unit that is both listed to run and declared stopped.
func Stops(src engine.Source) ([]Stop, error) {
	_, stops, err := parse(src)
	return stops, err
}

// StoppedSet is the units the node's units file declares stopped, by scope/unit. An unreadable file is none.
func StoppedSet(src engine.Source) map[string]string {
	out := map[string]string{}
	stops, err := Stops(src)
	if err != nil {
		return out
	}
	for _, s := range stops {
		out[s.Key()] = s.Reason
	}
	return out
}

// parseStop reads a line of the units file that starts with stop.
func parseStop(rest string) (Stop, error) {
	target, reason, _ := strings.Cut(strings.TrimSpace(rest), " ")
	reason = strings.Join(strings.Fields(reason), " ")
	s := Stop{Scope: Root, Unit: target, Reason: reason}
	if account, unit, ok := strings.Cut(target, "/"); ok {
		s.Scope, s.Unit = account, unit
	}
	switch {
	case s.Scope == "" || strings.ContainsAny(s.Scope, " /"):
		return Stop{}, fmt.Errorf("units: stop %q: an account before the slash, and a unit after it", target)
	case !name.MatchString(s.Unit):
		return Stop{}, fmt.Errorf("units: stop %q is not a service, timer, socket or path unit", s.Unit)
	case notOwned(s.Unit):
		return Stop{}, fmt.Errorf("units: stop %s: it is not monkeydo's to keep", s.Unit)
	case s.Reason == "":
		return Stop{}, fmt.Errorf("units: stop %s: say why, in the line: a stop on purpose is visible on the map with its reason", s.Unit)
	}
	return s, nil
}

// ctlFor is the systemctl of a scope: the system's, or an account's own, which is nil when the account is not on the node.
func ctlFor(ctx context.Context, n node.Node, scope string) (sd.Ctl, error) {
	if scope == Root {
		return sd.System(n), nil
	}
	if _, err := node.LookupAccount(ctx, n, scope); err != nil {
		if errors.Is(err, node.ErrNoAccount) {
			return nil, nil
		}
		return nil, err
	}
	return sd.Account(n, scope), nil
}

// stops are the changes for the stops: each declared unit that runs is stopped, each stop that left git is ended by a
// start. owned is the record's markers of the stops it keeps.
func (l Lane) stops(ctx context.Context, src engine.Source, owned []string) ([]engine.Change, []string, error) {
	declared, err := Stops(src)
	if err != nil {
		return nil, nil, err
	}
	var changes []engine.Change
	var keep []string
	now := map[string]bool{}
	for _, s := range declared {
		marker := stopPrefix + s.Key()
		ctl, err := ctlFor(ctx, l.Node, s.Scope)
		if err != nil {
			return nil, nil, err
		}
		if ctl == nil {
			continue // the account is not on the node yet: a later tick holds the stop
		}
		now[marker] = true
		keep = append(keep, marker)
		st, err := look(ctx, ctl, s.Unit)
		if err != nil {
			return nil, nil, err
		}
		if st.active {
			changes = append(changes, &stop{ctl: ctl, unit: s.Unit, marker: marker})
		}
	}
	sort.Strings(owned)
	for _, marker := range owned {
		if now[marker] {
			continue
		}
		scope, unit, _ := strings.Cut(strings.TrimPrefix(marker, stopPrefix), "/")
		ctl, err := ctlFor(ctx, l.Node, scope)
		if err != nil {
			return nil, nil, err
		}
		if ctl == nil {
			continue
		}
		changes = append(changes, &revive{ctl: ctl, w: l.Window, unit: unit, marker: marker})
	}
	return changes, keep, nil
}

// stop stops a unit git declares stopped. Its undo starts it again.
type stop struct {
	ctl    sd.Ctl
	unit   string
	marker string
}

func (c *stop) Thing() string { return c.marker }
func (c *stop) Owned() bool   { return true }

func (c *stop) Fix(ctx context.Context) (engine.Undo, error) {
	undo := func(ctx context.Context) error {
		_, err := c.ctl(ctx, "start", c.unit)
		return err
	}
	_, err := c.ctl(ctx, "stop", c.unit)
	return undo, err
}

func (c *stop) Healthy(ctx context.Context) error {
	if _, err := c.ctl(ctx, "is-active", "--quiet", c.unit); err == nil {
		return fmt.Errorf("%s is still running after stop", c.unit)
	}
	return nil
}

// revive starts a unit whose declared stop left git, and watches it settle: git no longer says it is stopped.
type revive struct {
	ctl    sd.Ctl
	w      sd.Window
	unit   string
	marker string
	base   string
}

func (c *revive) Thing() string { return c.marker }
func (c *revive) Owned() bool   { return false }

func (c *revive) Fix(ctx context.Context) (engine.Undo, error) {
	undo := func(ctx context.Context) error {
		_, err := c.ctl(ctx, "stop", c.unit)
		return err
	}
	base, err := sd.Restart(ctx, c.ctl, c.unit)
	c.base = base
	return undo, err
}

func (c *revive) Healthy(ctx context.Context) error {
	return sd.Settle(ctx, c.ctl, c.unit, c.base, c.w)
}

// parse reads the units file: the units to run, and the stops.
func parse(src engine.Source) ([]string, []Stop, error) {
	f, err := os.Open(filepath.Join(src.Checkout, "nodes", src.Node, "units"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	seen := map[string]bool{}
	var out []string
	var stops []Stop
	stopped := map[string]bool{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if i := strings.Index(line, "#"); i >= 0 {
			line = strings.TrimSpace(line[:i])
		}
		if line == "" {
			continue
		}
		if rest, ok := strings.CutPrefix(line, "stop "); ok {
			s, err := parseStop(rest)
			if err != nil {
				return nil, nil, err
			}
			if stopped[s.Key()] {
				return nil, nil, fmt.Errorf("units: stop %s is declared twice", s.Key())
			}
			stopped[s.Key()] = true
			stops = append(stops, s)
			continue
		}
		if !name.MatchString(line) {
			return nil, nil, fmt.Errorf("units: %q is not a service, timer, socket or path unit", line)
		}
		for _, no := range NotOwned {
			if strings.HasPrefix(line, no) {
				return nil, nil, fmt.Errorf("units: %s is not monkeydo's to keep", line)
			}
		}
		if !seen[line] {
			seen[line] = true
			out = append(out, line)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, nil, err
	}
	for _, u := range out {
		if stopped[Root+"/"+u] {
			return nil, nil, fmt.Errorf("units: %s is listed to run and declared stopped", u)
		}
	}
	sort.Strings(out)
	sort.Slice(stops, func(i, j int) bool { return stops[i].Key() < stops[j].Key() })
	return out, stops, nil
}
