package containers

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/matta-kelly/monkeydo/engine"
	"github.com/matta-kelly/monkeydo/units"
)

// A unit is restarted once in a tick, after all its files are written: its Quadlet file, its drop-ins (the lane's own
// readiness drop-in among them) and the YAML it plays. Writing a file and restarting the unit for each of them would
// restart a gated app twice, and each start waits for its probe, so a tick that touches several apps would pass the
// limit of dazoo-sync.service and be ended in the middle. A unit that fails to settle is put back whole: each of its files
// as it was, and the unit restarted on them. The failure is the unit's, named by its Quadlet file.

// Budget is the time a tick has for the units it restarts, shared by all the containers lanes of the node (the system's
// and each account's). A unit whose start may take longer than what is left is not started: it is left, files and all, for
// the next tick, which says so in its total. The first unit of a tick always runs: a unit that alone needs more than the
// tick has is the probe rule's to warn of, and never deploying it would be worse.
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

// unitChange writes a unit's files and restarts it, once.
type unitChange struct {
	sc     scope
	w      units.Window
	file   string // the unit's Quadlet file
	app    *engine.AppRef
	gate   Gate
	budget *Budget
	write  map[string][]byte // what it writes: the Quadlet file, its drop-ins, the YAML it plays
	back   map[string]prior  // each file that moved for it, as it was: what the undo puts back, a used build's included
}

func (c *unitChange) Thing() string              { return c.sc.path(c.file) }
func (c *unitChange) App() (engine.AppRef, bool) { return appRef(c.app) }
func (c *unitChange) Owned() bool                { return true }

// need is the longest the unit may take to start: a gated pod's start timeout and the stop that follows a start that ends
// at it, or the settle window and what a restart takes.
func (c *unitChange) need() time.Duration {
	if c.gate.Gated() {
		return c.gate.Limit() + c.w.For
	}
	return c.w.For + 20*time.Second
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
	_, err := c.sc.ctl()(ctx, "daemon-reload")
	return err
}

// Fix writes the unit's files, which are all of its changes of this tick, and reloads. A unit the tick has no time for is
// not written either: the next tick finds it as it was.
func (c *unitChange) Fix(ctx context.Context) (engine.Undo, error) {
	if ok, left := c.budget.Take(c.need()); !ok {
		return nil, engine.Deferred{Why: fmt.Sprintf("%s may need %s to start and the tick has %s left", Unit(c.file), c.need().Round(time.Second), left.Round(time.Second))}
	}
	undo := func(ctx context.Context) error {
		u := Unit(c.file)
		existed := c.back[c.file].had || !c.moved(c.file)
		if !existed {
			_, _ = c.sc.ctl()(ctx, "stop", u)
		}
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
		if err := c.reload(ctx); err != nil {
			return err
		}
		if existed {
			_, err := c.sc.ctl()(ctx, "restart", u)
			return err
		}
		return nil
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

// moved is whether the unit's file is one of the files that moved for it.
func (c *unitChange) moved(name string) bool { _, ok := c.write[name]; return ok }

// Healthy restarts the unit and watches it settle: a gated pod is READY when its probe passes.
func (c *unitChange) Healthy(ctx context.Context) error {
	return settle(ctx, c.sc, Unit(c.file), c.w, c.gate)
}
