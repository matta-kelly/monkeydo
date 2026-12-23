package live

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/matta-kelly/monkeydo/lanes/containers"
	"github.com/matta-kelly/monkeydo/node"
	"github.com/matta-kelly/monkeydo/units"
)

// Acted is what an act did to one thing: its outcome (updated, unchanged, refused, not_found, failed) and why.
type Acted struct {
	Scope   string `json:"scope"`
	Unit    string `json:"unit,omitempty"`
	Name    string `json:"name,omitempty"`
	Kind    string `json:"kind,omitempty"` // rm: container or pod
	Outcome string `json:"outcome"`
	Reason  string `json:"reason"`
	Active  string `json:"active,omitempty"`
	// Restarts is the unit's own restart count after the act: one that grew while it settled is not healthy
	Restarts *int `json:"restarts,omitempty"`
}

// Removed is what rm did to each thing it was given.
type Removed struct {
	Scope   string  `json:"scope"`
	Results []Acted `json:"results"`
}

// OK is whether every thing rm was given is removed.
func (r Removed) OK() bool {
	for _, a := range r.Results {
		if a.Outcome != "updated" {
			return false
		}
	}
	return true
}

// lock is monkeydo's own lock, taken with no wait: an act never runs beside a tick, so a tick never judges a restart it
// did not make, and never rolls one back. The returned func lets it go.
func (l Live) lock() (func(), error) {
	f, err := os.OpenFile(filepath.Join(l.N.Path(l.State), "lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, &Error{Outcome: "not_finished", Reason: "a tick is running: try again in a minute"}
	}
	return func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN); _ = f.Close() }, nil
}

// Restart restarts one unit the scope has installed, and judges it as a tick does: active at the end of the window,
// never failed in it, and no restart of its own.
func (l Live) Restart(ctx context.Context, name, unit string, w units.Window) (Acted, error) {
	scope, err := l.scope(name)
	if err != nil {
		return Acted{}, err
	}
	us, err := l.units(ctx, scope)
	if err != nil {
		return Acted{}, err
	}
	var u *Unit
	var installed []string
	for i := range us {
		if us[i].Installed {
			installed = append(installed, us[i].Unit)
		}
		if us[i].Unit == unit {
			u = &us[i]
		}
	}
	switch {
	case u == nil:
		return Acted{}, notFound("%s has no unit %q: its installed units are %s", scope, unit, strings.Join(installed, ", "))
	case !u.Installed:
		return Acted{}, notFound("the last tick did not install %s: read `monkeydo status %s` for why", unit, scope)
	case unit == syncUnit:
		return Acted{}, &Error{Outcome: "refused", Reason: unit + " is the tick itself: it runs on its timer"}
	case strings.Contains(unit, "@"):
		return Acted{}, &Error{Outcome: "refused", Reason: unit + " is a template or its instance: restarting it stops what runs under it"}
	case units.Job(u.file):
		return Acted{}, &Error{Outcome: "refused", Reason: unit + " is a job: its timer starts it, and it never stays active to be judged"}
	}
	unlock, err := l.lock()
	if err != nil {
		return Acted{}, err
	}
	defer unlock()
	ctl := l.ctl(scope)
	// a gated .kube's restart returns when its pod is healthy, which takes as long as its probe needs: as a tick gives it
	rctx := ctx
	lane := containers.Lane{Node: l.N}
	if scope != Root {
		lane.Account = scope
	}
	if limit := lane.RestartLimit(ctx, l.Src, unit); limit > 0 {
		rctx = node.WithLimit(ctx, limit)
	}
	base, err := units.Restart(rctx, ctl, unit)
	if err != nil {
		return Acted{}, &Error{Outcome: "failed", Reason: fmt.Sprintf("restart %s: %v: read `monkeydo logs %s %s`", unit, err, scope, unit)}
	}
	if err := units.Settle(ctx, ctl, unit, base, w); err != nil {
		return Acted{}, &Error{Outcome: "failed", Reason: fmt.Sprintf("%v: read `monkeydo logs %s %s`", err, scope, unit)}
	}
	after := Unit{Unit: unit}
	if err := l.show(ctx, scope, &after); err != nil {
		return Acted{}, err
	}
	return Acted{Scope: scope, Unit: unit, Outcome: "updated", Active: after.Active, Restarts: &after.Restarts,
		Reason: fmt.Sprintf("restarted: active after %s, with no restart of its own", w.For)}, nil
}

// Remove removes each container or pod the scope's podman has that a unit of the scope made and that does not run, by
// podman rm with no force: the unit makes it again at its next start, so a removal is undone by a start. It never
// removes a running one, one no unit made (a sandbox), a volume, an image, a secret or a network.
func (l Live) Remove(ctx context.Context, name string, things []string) (Removed, error) {
	unlock, err := l.lock()
	if err != nil {
		return Removed{}, err
	}
	defer unlock()
	cs, err := l.PS(ctx, name)
	if err != nil {
		return Removed{}, err
	}
	acct, err := l.account(ctx, cs.Scope)
	if err != nil {
		return Removed{}, err
	}
	us, err := l.units(ctx, cs.Scope)
	if err != nil {
		return Removed{}, err
	}
	ours := map[string]bool{}
	for _, u := range us {
		ours[u.Unit] = true
	}
	out := Removed{Scope: cs.Scope, Results: []Acted{}}
	for _, thing := range things {
		a := Acted{Scope: cs.Scope, Name: thing}
		kind, state, unit, found := "", "", "", false
		for _, c := range cs.Containers {
			if c.Name == thing {
				kind, state, unit, found = "container", c.State, c.Unit, true
			}
		}
		for _, p := range cs.Pods {
			if p.Name == thing {
				kind, state, unit, found = "pod", strings.ToLower(p.State), p.Unit, true
			}
		}
		a.Kind = kind
		switch {
		case !found:
			a.Outcome, a.Reason = "not_found", fmt.Sprintf("%s has no container or pod %q: read `monkeydo ps %s`", cs.Scope, thing, cs.Scope)
		case unit == "" || !ours[unit]:
			a.Outcome, a.Reason = "refused", fmt.Sprintf("no unit of %s made it: monkeydo removes only what a unit makes", cs.Scope)
		case state == "running":
			a.Outcome, a.Reason = "refused", fmt.Sprintf("it runs: `monkeydo restart %s %s` makes it again", cs.Scope, unit)
		default:
			args := []string{"rm", thing}
			if kind == "pod" {
				args = []string{"pod", "rm", thing}
			}
			if _, err := l.podman(ctx, acct, args...); err != nil {
				a.Outcome, a.Reason = "failed", fmt.Sprintf("podman %s: %v", strings.Join(args, " "), err)
			} else {
				a.Outcome, a.Reason = "updated", fmt.Sprintf("removed: it was %s; %s makes it again on its next start", state, unit)
			}
		}
		out.Results = append(out.Results, a)
	}
	return out, nil
}
