// Package units is the lane for what runs on a node outside a container: systemd units git lists in nodes/<node>/units,
// one name a line. The lane enables and starts each one that is not, and watches it settle; one that will not is put
// back as it was. A unit's file is the files lane's (etc/systemd/system/), or a package's, so the lane never writes one.
// It owns only the units it enabled or started, so a unit that left git is stopped and disabled only if monkeydo did
// that: a unit the node already ran is never stopped.
//
// A retired unit leaves the node clean: its files are gone (the files lane), it is stopped, and systemd holds no state
// for it. A unit that failed and then lost its file stays "not-found, failed" until a reboot, so each tick resets
// the failed state of a not-found unit whose file git once declared for this node, and never of any other.
//
// List a timer, not the oneshot service it fires: a oneshot ends inactive, so it would never read as healthy.
package units

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/matta-kelly/monkeydo/engine"
	"github.com/matta-kelly/monkeydo/node"
	sd "github.com/matta-kelly/monkeydo/units"
)

var name = regexp.MustCompile(`^[A-Za-z0-9:_.\\-]+(@[A-Za-z0-9:_.\\-]+)?\.(service|timer|socket|path)$`)

// NotOwned are the units the lane never keeps: those that run monkeydo itself.
var NotOwned = []string{"dazoo-"}

// Lane is the units lane on one node. Window is how long a unit it starts is watched.
type Lane struct {
	Node   node.Node
	Window sd.Window
}

func (Lane) Name() string { return "units" }

// Read is the node's unit list in git: a missing file is no units.
func Read(src engine.Source) ([]string, error) {
	f, err := os.Open(filepath.Join(src.Checkout, "nodes", src.Node, "units"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	seen := map[string]bool{}
	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if i := strings.Index(line, "#"); i >= 0 {
			line = strings.TrimSpace(line[:i])
		}
		if line == "" {
			continue
		}
		if !name.MatchString(line) {
			return nil, fmt.Errorf("units: %q is not a service, timer, socket or path unit", line)
		}
		for _, no := range NotOwned {
			if strings.HasPrefix(line, no) {
				return nil, fmt.Errorf("units: %s is not monkeydo's to keep", line)
			}
		}
		if !seen[line] {
			seen[line] = true
			out = append(out, line)
		}
	}
	sort.Strings(out)
	return out, sc.Err()
}

// state is a unit as systemd has it.
type state struct {
	load      string // loaded, not-found, masked, ...
	enabled   bool   // it starts at boot, or has no [Install] to enable (static and the like)
	canEnable bool   // disabled, and has an [Install] that enable acts on
	active    bool
}

func look(ctx context.Context, ctl sd.Ctl, unit string) (state, error) {
	out, err := ctl(ctx, "show", "-p", "LoadState", "-p", "UnitFileState", "-p", "ActiveState", unit)
	if err != nil {
		return state{}, err
	}
	var st state
	for _, line := range strings.Split(out, "\n") {
		k, v, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch k {
		case "LoadState":
			st.load = v
		case "UnitFileState":
			st.canEnable = v == "disabled"
			st.enabled = v != "disabled" && v != "masked" && v != ""
		case "ActiveState":
			st.active = v == "active"
		}
	}
	return st, nil
}

// Plan starts each listed unit that is not enabled and running, and stops each unit monkeydo started that left git.
func (l Lane) Plan(ctx context.Context, src engine.Source, owned []string) ([]engine.Change, []string, error) {
	want, err := Read(src)
	if err != nil {
		return nil, nil, err
	}
	ctl := sd.System(l.Node)
	was := map[string]bool{}
	for _, u := range owned {
		was[u] = true
	}
	var changes []engine.Change
	var keep []string // what the lane owns: what it started before, and what it starts now
	listed := map[string]bool{}
	for _, u := range want {
		listed[u] = true
		st, err := look(ctx, ctl, u)
		if err != nil {
			return nil, nil, err
		}
		if st.load == "loaded" && st.enabled && st.active {
			if was[u] {
				keep = append(keep, u)
			}
			continue
		}
		changes = append(changes, &change{n: l.Node, w: l.Window, unit: u, st: st, start: true})
		keep = append(keep, u)
	}
	for _, u := range owned {
		if listed[u] {
			continue
		}
		st, err := look(ctx, ctl, u)
		if err != nil {
			return nil, nil, err
		}
		changes = append(changes, &change{n: l.Node, w: l.Window, unit: u, st: st, start: false})
	}
	resets, err := l.resets(ctx, src, ctl, listed, was)
	if err != nil {
		return nil, nil, err
	}
	return append(changes, resets...), keep, nil
}

// resets names a reset of the failed state of each unit that is failed, has no unit file (not-found), and whose file
// git declared for this node at some commit of the checkout (its own etc/systemd/system, or the shared one). A unit
// git still declares, one the lane keeps, and one this tick stops are left: their failure is real, or not yet a
// retirement. A checkout whose history cannot be read has nothing to reset.
func (l Lane) resets(ctx context.Context, src engine.Source, ctl sd.Ctl, listed, owned map[string]bool) ([]engine.Change, error) {
	out, err := ctl(ctx, "list-units", "--plain", "--no-legend", "--no-pager", "--state=failed")
	if err != nil {
		return nil, err
	}
	var failed []string
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 && f[1] == "not-found" && name.MatchString(f[0]) && !listed[f[0]] && !owned[f[0]] && !notOwned(f[0]) {
			failed = append(failed, f[0])
		}
	}
	if len(failed) == 0 {
		return nil, nil
	}
	retired, err := retiredUnits(ctx, l.Node, src)
	if err != nil {
		return nil, nil
	}
	var changes []engine.Change
	for _, u := range failed {
		if retired[u] && !declaredNow(src, u) {
			changes = append(changes, &reset{n: l.Node, unit: u})
		}
	}
	return changes, nil
}

func notOwned(u string) bool {
	for _, no := range NotOwned {
		if strings.HasPrefix(u, no) {
			return true
		}
	}
	return false
}

// retiredUnits are the names of the unit files git declared for this node at any commit of the checkout.
func retiredUnits(ctx context.Context, n node.Node, src engine.Source) (map[string]bool, error) {
	out, err := n.Run(ctx, "git", "-c", "safe.directory=*", "-C", src.Checkout, "log", "--all", "--format=", "--name-only", "--",
		"nodes/_shared/etc/systemd/system", filepath.Join("nodes", src.Node, "etc/systemd/system"))
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		if b := filepath.Base(strings.TrimSpace(line)); name.MatchString(b) {
			seen[b] = true
		}
	}
	return seen, nil
}

// declaredNow is whether git holds the unit's file now, for this node or shared.
func declaredNow(src engine.Source, u string) bool {
	for _, dir := range []string{filepath.Join("nodes", "_shared"), filepath.Join("nodes", src.Node)} {
		if _, err := os.Stat(filepath.Join(src.Checkout, dir, "etc/systemd/system", u)); err == nil {
			return true
		}
	}
	return false
}

// reset clears the failed state systemd keeps for a unit that has no file. There is nothing to put back.
type reset struct {
	n    node.Node
	unit string
}

func (c *reset) Thing() string { return c.unit }
func (c *reset) Owned() bool   { return false }

func (c *reset) Fix(ctx context.Context) (engine.Undo, error) {
	_, err := sd.System(c.n)(ctx, "reset-failed", c.unit)
	return nil, err
}

func (c *reset) Healthy(ctx context.Context) error {
	if _, err := sd.System(c.n)(ctx, "is-failed", "--quiet", c.unit); err == nil {
		return fmt.Errorf("%s is still failed after reset-failed", c.unit)
	}
	return nil
}

type change struct {
	n     node.Node
	w     sd.Window
	unit  string
	st    state // as it was before the change
	start bool  // false: the unit left git, and stops
	base  string
}

func (c *change) Thing() string { return c.unit }
func (c *change) Owned() bool   { return c.start }

func (c *change) ctl() sd.Ctl { return sd.System(c.n) }

func (c *change) Fix(ctx context.Context) (engine.Undo, error) {
	if c.start {
		return c.up(ctx)
	}
	return c.down(ctx)
}

// up enables the unit if it can be, and starts it if it is not running. Undo puts back both.
func (c *change) up(ctx context.Context) (engine.Undo, error) {
	switch c.st.load {
	case "loaded":
	case "masked":
		return nil, fmt.Errorf("%s is masked", c.unit)
	default:
		return nil, fmt.Errorf("%s is not a unit on this node (%s): its file is in no package and not in etc/systemd/system/", c.unit, c.st.load)
	}
	ctl := c.ctl()
	enabled, started := false, false
	undo := func(ctx context.Context) error {
		var errs []error
		if started {
			if _, err := ctl(ctx, "stop", c.unit); err != nil {
				errs = append(errs, err)
			}
		}
		if enabled {
			if _, err := ctl(ctx, "disable", c.unit); err != nil {
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	}
	if c.st.canEnable {
		if _, err := ctl(ctx, "enable", c.unit); err != nil {
			return undo, err
		}
		enabled = true
	}
	if !c.st.active {
		started = true
		base, err := sd.Restart(ctx, ctl, c.unit)
		if err != nil {
			return undo, err
		}
		c.base = base
	}
	return undo, nil
}

// down stops and disables a unit that left git. A unit whose file left git too is gone from systemd's view once the
// files lane reloaded, so disable cannot find it: its links are removed by hand.
func (c *change) down(ctx context.Context) (engine.Undo, error) {
	ctl := c.ctl()
	stopped, disabled := false, false
	undo := func(ctx context.Context) error {
		var errs []error
		if disabled {
			if _, err := ctl(ctx, "enable", c.unit); err != nil {
				errs = append(errs, err)
			}
		}
		if stopped {
			if _, err := ctl(ctx, "start", c.unit); err != nil {
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	}
	if c.st.active {
		if _, err := ctl(ctx, "stop", c.unit); err != nil {
			return undo, err
		}
		stopped = true
	}
	if c.st.load == "loaded" {
		if c.st.enabled {
			if _, err := ctl(ctx, "disable", c.unit); err != nil {
				return undo, err
			}
			disabled = true
		}
		return undo, nil
	}
	links, err := filepath.Glob(c.n.Path(filepath.Join("/etc/systemd/system", "*", c.unit)))
	if err != nil {
		return undo, err
	}
	for _, l := range links {
		if info, err := os.Lstat(l); err == nil && info.Mode()&os.ModeSymlink != 0 {
			if err := os.Remove(l); err != nil {
				return undo, err
			}
		}
	}
	if len(links) > 0 {
		_, err = ctl(ctx, "daemon-reload")
	}
	return undo, err
}

// Healthy: a unit it started settles (never fails, ends active, no restart of its own), and is enabled; a unit it
// stopped is not running.
func (c *change) Healthy(ctx context.Context) error {
	ctl := c.ctl()
	if !c.start {
		if _, err := ctl(ctx, "is-active", "--quiet", c.unit); err == nil {
			return fmt.Errorf("%s is still running after stop", c.unit)
		}
		return nil
	}
	if !c.st.active {
		if err := sd.Settle(ctx, ctl, c.unit, c.base, c.w); err != nil {
			return err
		}
	}
	st, err := look(ctx, ctl, c.unit)
	if err != nil {
		return err
	}
	if !st.enabled || !st.active {
		return fmt.Errorf("%s is not enabled and running after enable and start", c.unit)
	}
	return nil
}
