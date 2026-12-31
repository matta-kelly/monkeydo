// Package engine is monkeydo's loop: each lane compares git with the node and names its differences, and the engine
// takes each difference through fix, then health, and puts back the one that fails. A difference is the unit of
// rollback: one bad change never undoes the others.
package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"sync"
	"time"
)

// Source is what a tick reads: the declaration's checkout, and this node's folder in it.
type Source struct {
	Checkout string // the dazoo checkout, e.g. /var/lib/dazoo/repo
	Node     string // this node's folder under nodes/, e.g. mutable/monkeybusiness
}

// Undo puts a change back: the thing as it was, live again.
type Undo func(ctx context.Context) error

// NoWayBack is the undo of a change that cannot be put back, and why. A change that needs it and fails is a rollback
// that failed. A Fix that made its change and returned no undo is taken as one of these, so it is never a crash.
func NoWayBack(why string) Undo {
	return func(context.Context) error { return fmt.Errorf("there is no way back: %s", why) }
}

// A Change is one difference between git and the node.
type Change interface {
	// Thing names what it changes, as the log says it: a path, a package, an account.
	Thing() string
	// Fix makes the thing match git, and returns how to put it back (NoWayBack when nothing can). With an error, no undo
	// means that nothing was changed.
	Fix(ctx context.Context) (Undo, error)
	// Healthy says whether the change took: the reload passed, the value reads back, the unit stays up.
	Healthy(ctx context.Context) error
	// Owned says whether the lane owns the thing once the change holds: true for a thing git has, false for one it
	// removes.
	Owned() bool
}

// AppRef names the app release a change belongs to, and whether the change puts that release's version in place.
type AppRef struct {
	App, Version string
	New          bool // the change is the deploy: when it holds, the app runs Version, and it did not before
}

// An AppChange is a change that belongs to an app's release: the release itself, or a Quadlet file or drop-in that
// runs it. A tick says which version of which app it deployed from them, and a failure names its app. ok is false for a
// change that is no app's.
type AppChange interface {
	App() (ref AppRef, ok bool)
}

// Deferred is what a change's Fix returns when the change is left for the next tick for want of time: nothing was
// changed, and it is no failure. The thing stays as it was, and the tick says what it left.
type Deferred struct{ Why string }

func (d Deferred) Error() string { return d.Why }

// A Lane is one kind of thing a node has.
type Lane interface {
	Name() string
	// Plan reads git and the node, and returns one Change per difference, and every thing git has for this lane. owned
	// is what the lane owned after the last tick, so a thing that left git can be removed. A Plan that cannot read or
	// prove git returns an error, and the lane changes nothing this tick.
	Plan(ctx context.Context, src Source, owned []string) (changes []Change, want []string, err error)
}

// A ReleaseReporter is a lane that says what releases the node holds after the tick. changed holds the things the
// tick changed and that held.
type ReleaseReporter interface {
	Releases(src Source, changed map[string]bool) []ReleaseStatus
}

// Result is what a tick did: the lanes it ran, in order, and each lane's failures. An empty Failed is a node true to
// git.
type Result struct {
	Lanes  []string
	Failed map[string][]Failure // lane -> its failures; the lane itself is the thing when its Plan failed
	// Releases are the releases the node holds, from the lane that reports them
	Releases []ReleaseStatus
	// Applied is each change the tick tried, in the order they ended, with how long each took: the events of a deploy
	// come from it
	Applied []Applied
	// Left are the changes the tick left for the next one, for want of time
	Left []Left
}

// Left is a change a tick did not make, because it had no time for it, and why.
type Left struct {
	Lane  string `json:"lane"`
	Thing string `json:"thing"`
	Why   string `json:"why"`
}

// Applied is one change the tick tried: its lane and thing, the app release it belongs to when it does (AppChange),
// when it ended and how long it took, and its failure, nil when it held.
type Applied struct {
	Lane, Thing string
	AppRef
	End     time.Time
	Took    time.Duration
	Failure *Failure
}

// A Failure is one thing a tick could not make true, the step it failed at, and why.
type Failure struct {
	Thing string `json:"thing"`
	// Step is where it failed: plan (the lane refused, and changed nothing), fix (the change could not be made, and the
	// thing is as it was), healthy (it was made, did not take, and was rolled back), or rollback (it did not take, and
	// could not be put back either: the thing may be neither)
	Step   string `json:"step"`
	Reason string `json:"reason"`
}

// OK is whether every lane ran and every change held.
func (r Result) OK() bool { return len(r.Failed) == 0 }

// Things are the things a lane failed at, in the order it met them.
func (r Result) Things(lane string) []string {
	var out []string
	for _, f := range r.Failed[lane] {
		out = append(out, f.Thing)
	}
	return out
}

// Together is how many app deploys a lane judges at once. A node's boot starts all its apps with no limit, so this is not
// what a node can carry: it bounds the image pulls and the starts beside the apps that serve.
const Together = 8

// Run takes each lane through one tick, in order, and keeps rec up to date: what each lane owns after it. Each change it
// tried is given to each when it ends, so what is said of a change does not wait for the rest of the tick, which may be
// ended before it is done.
//
// The changes of a lane are fixed one at a time, in the lane's order. The deploys of apps that follow one another in it
// are judged together, up to Together at once, since an app's health is its own and most of a deploy is the wait for it.
// Any other change waits until all before it are judged, and is judged before the next is fixed.
func Run(ctx context.Context, src Source, lanes []Lane, rec *Record, log io.Writer, each ...func(Applied)) Result {
	res := Result{Failed: map[string][]Failure{}}
	// held for what the tick has done and said so far: res, what a lane owns, the log, and each, which reads the log
	var mu sync.Mutex
	log = &lines{mu: &mu, w: log}
	for _, lane := range lanes {
		name := lane.Name()
		res.Lanes = append(res.Lanes, name)
		prev := rec.Owned(name)
		changes, want, err := lane.Plan(ctx, src, prev)
		if err != nil {
			fmt.Fprintf(log, "monkeydo: %s: refused, nothing changed: %v\n", name, err)
			res.Failed[name] = append(res.Failed[name], Failure{Thing: name, Step: "plan", Reason: err.Error()})
			continue
		}
		owned := set(want)
		was := set(prev)
		// own is whether the lane owns a thing after the tick
		own := func(thing string, is bool) {
			if is {
				owned[thing] = true
			} else {
				delete(owned, thing)
			}
		}
		ended := func(c Change, ref AppRef, start time.Time, f *Failure) {
			mu.Lock()
			defer mu.Unlock()
			ap := Applied{Lane: name, Thing: c.Thing(), AppRef: ref, End: time.Now(), Took: time.Since(start), Failure: f}
			res.Applied = append(res.Applied, ap)
			for _, say := range each {
				say(ap)
			}
			if f != nil {
				res.Failed[name] = append(res.Failed[name], *f)
				own(c.Thing(), was[c.Thing()]) // the thing stays as it was, so its ownership does too
				return
			}
			own(c.Thing(), c.Owned())
		}
		var judged sync.WaitGroup
		slots := make(chan struct{}, Together)
		for _, c := range changes {
			var ref AppRef
			if r, ok := c.(AppChange); ok {
				if a, ok := r.App(); ok {
					ref = a
				}
			}
			if !ref.New {
				judged.Wait()
			}
			slots <- struct{}{}
			start := time.Now()
			undo, f, left := fix(ctx, name, c, log)
			if left != nil {
				<-slots
				fmt.Fprintf(log, "monkeydo: %s: %s: left for the next tick: %s\n", name, c.Thing(), left.Why)
				mu.Lock()
				res.Left = append(res.Left, Left{Lane: name, Thing: c.Thing(), Why: left.Why})
				own(c.Thing(), was[c.Thing()])
				mu.Unlock()
				continue
			}
			judged.Go(func() {
				defer func() { <-slots }()
				if f == nil {
					f = judge(ctx, name, c, undo, log)
				}
				ended(c, ref, start, f)
			})
			if !ref.New {
				judged.Wait()
			}
		}
		judged.Wait()
		rec.Set(name, keys(owned))
	}
	// what the node holds is said after every lane has run: an app's version is current only once its units run it
	for _, lane := range lanes {
		if rr, ok := lane.(ReleaseReporter); ok {
			res.Releases = append(res.Releases, rr.Releases(src, res.deployed())...)
		}
	}
	return res
}

// lines is the tick's log, which changes judged together write to: each write is one whole line.
type lines struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l *lines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// deployed names each app or program whose version the tick changed.
func (r Result) deployed() map[string]bool {
	out := map[string]bool{}
	for _, a := range r.Applied {
		if a.New && a.Failure == nil {
			out[a.App] = true
		}
	}
	return out
}

// fix makes one change, and puts back what it made of one that could not be made whole. It returns how to undo the
// change, or the failure, or why it was left.
func fix(ctx context.Context, lane string, c Change, log io.Writer) (Undo, *Failure, *Deferred) {
	undo, err := c.Fix(ctx)
	var left Deferred
	if errors.As(err, &left) {
		return nil, nil, &left
	}
	if err != nil {
		fmt.Fprintf(log, "monkeydo: %s: %s: could not change it, left as it was: %v\n", lane, c.Thing(), err)
		f := &Failure{Thing: c.Thing(), Step: "fix", Reason: err.Error()}
		if undo != nil {
			if uerr := undo(ctx); uerr != nil {
				fmt.Fprintf(log, "monkeydo: %s: %s: COULD NOT ROLL BACK: %v\n", lane, c.Thing(), uerr)
				f.Step, f.Reason = "rollback", fmt.Sprintf("%v; then could not put it back: %v", err, uerr)
			}
		}
		return nil, f, nil
	}
	if undo == nil {
		undo = NoWayBack("the change gave none")
	}
	return undo, nil, nil
}

// judge says whether a change that was made took, and puts it back when it did not. It returns the failure, or nil when
// the change holds.
func judge(ctx context.Context, lane string, c Change, undo Undo, log io.Writer) *Failure {
	if err := c.Healthy(ctx); err != nil {
		fmt.Fprintf(log, "monkeydo: %s: %s: unhealthy, rolling back: %v\n", lane, c.Thing(), err)
		f := &Failure{Thing: c.Thing(), Step: "healthy", Reason: err.Error()}
		if uerr := undo(ctx); uerr != nil {
			fmt.Fprintf(log, "monkeydo: %s: %s: COULD NOT ROLL BACK: %v\n", lane, c.Thing(), uerr)
			f.Step, f.Reason = "rollback", fmt.Sprintf("%v; then could not put it back: %v", err, uerr)
		} else {
			fmt.Fprintf(log, "monkeydo: %s: %s: rolled back\n", lane, c.Thing())
		}
		return f
	}
	fmt.Fprintf(log, "monkeydo: %s: %s: ok\n", lane, c.Thing())
	return nil
}

func set(xs []string) map[string]bool {
	m := make(map[string]bool, len(xs))
	for _, x := range xs {
		m[x] = true
	}
	return m
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
