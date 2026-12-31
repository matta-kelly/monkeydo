package containers

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/matta-kelly/monkeydo/engine"
	"github.com/matta-kelly/monkeydo/lanes/releases"
	"github.com/matta-kelly/monkeydo/units"
)

// A unit is restarted once in a tick, after all its files are written: its Quadlet file, its drop-ins (the lane's own
// readiness drop-in among them) and the YAML it plays. Writing a file and restarting the unit for each of them would
// restart a gated app twice, and each start waits for its probe, so a tick that touches several apps would pass the
// limit of dazoo-sync.service and be ended in the middle. A unit that fails to settle is put back whole: each of its files
// as it was, and the unit restarted on them. The failure is the unit's, named by its Quadlet file.
//
// An app is one change, whatever its units: all its files are written, each unit that they move is restarted and judged,
// and one that does not settle puts the whole app back. A new version moves the app's current link when the last unit
// held. That move is the deploy, and the last step of it: a tick that leaves the app for the next one, refuses, fails or
// is ended leaves current at the version that ran, so the next tick finds the difference and takes the change again.

// Budget is the time a tick has for the units it restarts, shared by all the containers lanes of the node (the system's
// and each account's). A unit whose start may take longer than what is left is not started: it is left, files and all, for
// the next tick, which says so in its total. The first unit of a tick always runs: a unit that alone needs more than the
// tick has is the probe rule's to refuse, and never deploying it would be worse.
type Budget struct {
	// Deadline is when the tick must have done its restarts: the start of the tick and its limit, less what the rest of the
	// tick needs. The zero time is no limit.
	Deadline time.Time

	mu  sync.Mutex
	ran int
}

// Take says whether a unit that may need up to need can start now, and counts it when it can.
func (b *Budget) Take(need time.Duration) (bool, time.Duration) {
	if b == nil || b.Deadline.IsZero() {
		return true, 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	left := time.Until(b.Deadline)
	if b.ran > 0 && left < need {
		return false, left
	}
	b.ran++
	return true, left
}

// Reserve is what a tick keeps for what follows the containers lanes (the units lane, the record, the events), and for the
// fetch of git that comes before them: monkeydo is given the tick's limit less this.
const Reserve = 30 * time.Second

// TickBudget is a Budget for a tick that began at start, of the limit dazoo-sync.service gives it (the checkout's: 0 is no
// limit, and gives a budget with none).
func TickBudget(src engine.Source, start time.Time) *Budget {
	limit := tickLimit(src)
	if limit == 0 {
		return &Budget{}
	}
	return &Budget{Deadline: start.Add(limit - Reserve)}
}

// Downloads is the time the tick has for the downloads of the releases lane: a third of its limit from the first, and none
// after two thirds of it, however long the lanes before took. The rest is for the restarts, which need the most.
func Downloads(src engine.Source, start time.Time) releases.Time {
	limit := tickLimit(src)
	if limit == 0 {
		return releases.Time{}
	}
	return releases.Time{Total: limit / 3, By: start.Add(limit * 2 / 3)}
}

// unitChange writes the files of a unit, or of an app, and restarts each unit they move, once.
type unitChange struct {
	sc     scope
	w      units.Window
	file   string // what names it: the Quadlet file of its first unit
	app    *engine.AppRef
	runs   []run           // the units it restarts, in order
	deploy func() error    // makes the app's new version current: nil when the app is at its version already
	leaves []engine.Change // the app's files that its new version lacks, each to remove
	budget *Budget
	files  *sync.Mutex       // held while files are written and reloaded: apps are judged together, so one may be put back as another is written
	write  map[string][]byte // what it writes: the Quadlet file, its drop-ins, the YAML it plays
	back   map[string]prior  // each file that moved for it, as it was: what the undo puts back, a used build's included
}

func (c *unitChange) Thing() string { return c.sc.path(c.file) }
func (c *unitChange) App() (engine.AppRef, bool) {
	ref, ok := appRef(c.app)
	ref.New = c.deploy != nil
	return ref, ok
}
func (c *unitChange) Owned() bool { return true }

// run is one unit to restart and judge: its Quadlet file, and its gate.
type run struct {
	file string
	gate Gate
}

// need is the longest its units may take to start: a gated pod's start timeout and the stop that follows a start that ends
// at it, or the settle window and what a restart takes.
func (c *unitChange) need() time.Duration {
	var need time.Duration
	for _, r := range c.runs {
		if r.gate.Gated() {
			need += r.gate.Limit() + c.w.For
		} else {
			need += c.w.For + 20*time.Second
		}
	}
	return need
}

// units names what it restarts.
func (c *unitChange) units() string {
	var out []string
	for _, r := range c.runs {
		out = append(out, Unit(r.file))
	}
	return strings.Join(out, " and ")
}

func (c *unitChange) names() []string {
	out := make([]string, 0, len(c.back))
	for name := range c.back {
		out = append(out, name)
	}
	sort.Slice(out, func(i, j int) bool {
		if rank(out[i]) != rank(out[j]) {
			return rank(out[i]) < rank(out[j])
		}
		return out[i] < out[j]
	})
	return out
}

func (c *unitChange) reload(ctx context.Context) error {
	_, err := c.sc.ctl()(ctx, units.DaemonReload)
	return err
}

// Fix writes the unit's files, which are all of its changes of this tick, and reloads. A unit the tick has no time for is
// not written either: the next tick finds it as it was.
func (c *unitChange) Fix(ctx context.Context) (engine.Undo, error) {
	if ok, left := c.budget.Take(c.need()); !ok {
		return nil, engine.Deferred{Why: fmt.Sprintf("%s may need %s to start and the tick has %s left", c.units(), c.need().Round(time.Second), left.Round(time.Second))}
	}
	var left []engine.Undo
	undo := func(ctx context.Context) error {
		existed := func(r run) bool { return c.back[r.file].had || !c.moved(r.file) }
		var errs []error
		for _, r := range c.runs {
			if !existed(r) {
				errs = append(errs, units.Stop(ctx, c.sc.ctl(), Unit(r.file)))
			}
		}
		if err := c.putBack(ctx); err != nil {
			return errors.Join(append(errs, err)...)
		}
		// a unit's file left first and its drop-ins and YAML after it, so in reverse they are back before it starts
		for i := len(left) - 1; i >= 0; i-- {
			errs = append(errs, left[i](ctx))
		}
		for _, r := range c.runs {
			if existed(r) {
				_, err := units.Restart(ctx, c.sc.ctl(), Unit(r.file))
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	}
	c.files.Lock()
	defer c.files.Unlock()
	// what leaves goes first: a unit under a new name may need the port of the one it takes over from
	for _, l := range c.leaves {
		back, err := l.Fix(ctx)
		if back != nil {
			left = append(left, back)
		}
		if err != nil {
			return undo, err
		}
	}
	for _, name := range c.names() {
		data, wrote := c.write[name]
		if !wrote {
			continue
		}
		if err := c.sc.write(ctx, name, data); err != nil {
			return undo, err
		}
	}
	return undo, c.reload(ctx)
}

// putBack writes each file as it was, and reloads.
func (c *unitChange) putBack(ctx context.Context) error {
	c.files.Lock()
	defer c.files.Unlock()
	// the files a restart needs come first, the Quadlet file last: a drop-in's folder goes with its last drop-in
	names := c.names()
	for i := len(names) - 1; i >= 0; i-- {
		name := names[i]
		if _, wrote := c.write[name]; !wrote {
			continue
		}
		var err error
		if p := c.back[name]; p.had {
			err = c.sc.write(ctx, name, p.data)
		} else {
			err = c.sc.remove(ctx, name)
		}
		if err != nil {
			return err
		}
	}
	return c.reload(ctx)
}

// moved is whether a file is one of the files it writes.
func (c *unitChange) moved(name string) bool { _, ok := c.write[name]; return ok }

// Healthy restarts each unit and watches it settle: a gated pod is READY when its probe passes. When all of them held, the
// app is at its new version, and only then.
func (c *unitChange) Healthy(ctx context.Context) error {
	for _, r := range c.runs {
		if err := settle(ctx, c.sc, Unit(r.file), c.w, r.gate); err != nil {
			return err
		}
	}
	if c.deploy == nil {
		return nil
	}
	return c.deploy()
}
