package engine

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

// EventsSchemaVersion is the version of the change_event contract: dazoo's nodes/immutable/zookeeper/loki/change-event.schema.json
// (JSON Schema, version 1), which every line monkeydo writes validates against (the tests check each line against the
// schema crate gives every check: internal/contract).
const EventsSchemaVersion = 1

// Event is one change_event line: monkeydo's record of one deploy on one node, for Loki. Its fields are the contract's,
// and its descriptions are there. One tick makes one line for each app release it changed (step "release") and one for
// the tick (step "total").
type Event struct {
	SchemaVersion int     `json:"schema_version"`
	TS            string  `json:"ts"`
	Source        string  `json:"source"`
	Event         string  `json:"event"`
	Layer         string  `json:"layer"`
	Run           string  `json:"run"`
	Step          string  `json:"step"`
	Verdict       string  `json:"verdict"`
	Repo          string  `json:"repo,omitempty"`
	Commit        string  `json:"commit,omitempty"`
	App           string  `json:"app,omitempty"`
	Version       string  `json:"version,omitempty"`
	Node          string  `json:"node,omitempty"`
	DurationS     float64 `json:"duration_s"`
	FailedCheck   string  `json:"failed_check,omitempty"`
	Reason        string  `json:"reason,omitempty"`
	LogRef        string  `json:"log_ref,omitempty"`
}

// The verdicts of the contract. fail: the change is wrong; error: the layer could not judge it.
const (
	Pass  = "pass"
	Fail  = "fail"
	Error = "error"
)

// declarationRepo is the repo the checkout is: what monkeydo reads a node from is dazoo's main.
const declarationRepo = "dazoo"

// reasonMax is the contract's longest reason, in characters.
const reasonMax = 500

// TickFacts are what the result does not hold and the events need: where and when the tick ran, and what it ran.
type TickFacts struct {
	Node       string    // this node's name, as the fleet knows it (the last part of --node)
	Commit     string    // the full sha of the checkout the tick applied
	Start, End time.Time // the tick, from its first lane to its last
	LogRef     string    // where the tick's output is kept when it failed: <node>:<absolute path>
}

// Run is the id every line of the tick shares: the node and the start of the tick, to the millisecond.
func (f TickFacts) Run() string { return f.Node + "-" + f.Start.UTC().Format("20060102T150405.000Z") }

// Events are the change_event lines of the tick: one for each app release it tried to change, then its total. The
// verdicts and the reasons are the ones the result holds: nothing is judged twice.
func (r Result) Events(f TickFacts) []Event {
	base := func(step string, end time.Time, took time.Duration) Event {
		return Event{SchemaVersion: EventsSchemaVersion, TS: end.UTC().Format(time.RFC3339), Source: "monkeydo", Event: "deployed",
			Layer: "deploy", Run: f.Run(), Step: step, Repo: declarationRepo, Commit: f.Commit, Node: f.Node,
			DurationS: took.Seconds()}
	}
	var out []Event
	for _, g := range r.apps() {
		e := base("release", g.end, g.took)
		e.App, e.Version, e.Verdict = g.app, strings.TrimPrefix(g.version, "v"), Pass
		if g.failed != nil {
			check := checkName(g.failed.Lane, *g.failed.Failure)
			e.Verdict = g.failed.Failure.verdict()
			e.FailedCheck, e.Reason, e.LogRef = check, g.failed.Failure.account(check, 0), f.LogRef
			if g.verdict == Fail {
				e.Verdict = Fail
			}
		}
		out = append(out, e)
	}
	total := base("total", f.End, f.End.Sub(f.Start))
	total.Verdict = Pass
	var first *Failure
	firstCheck, n := "", 0
	for _, lane := range r.Lanes {
		for _, fl := range r.Failed[lane] {
			if first == nil {
				first, firstCheck = &fl, checkName(lane, fl)
				total.Verdict = fl.verdict()
			}
			if fl.verdict() == Fail {
				total.Verdict = Fail
			}
			n++
		}
	}
	if first != nil {
		total.FailedCheck, total.Reason, total.LogRef = firstCheck, first.account(firstCheck, n-1), f.LogRef
	} else if len(r.Left) > 0 {
		// a tick that left changes for the next one is a pass, and says what it left
		var things []string
		for _, l := range r.Left {
			things = append(things, filepath.Base(l.Thing))
		}
		total.Reason = fmt.Sprintf("%d changes left for the next tick, for want of time (the tick's limit): %s", len(r.Left), strings.Join(things, ", "))
		if rs := []rune(total.Reason); len(rs) > reasonMax {
			total.Reason = string(rs[:reasonMax-3]) + "..."
		}
	}
	return append(out, total)
}

// appDeploy is what the tick did to one app: every change that belongs to its release, the release's own and the
// Quadlet files that run it.
type appDeploy struct {
	app, version string
	end          time.Time
	took         time.Duration
	failed       *Applied // the first change of the app that failed
	verdict      string   // fail when any failure of the app's is a fail
}

// apps are the apps the tick deployed, in the order their first change was made: each one whose version the tick
// changed, and each one a change of which failed (a container that did not settle on the release that did, or on an
// unchanged one). One line each, since one app's deploy on one node is one thing: its verdict is its worst change's.
func (r Result) apps() []appDeploy {
	var out []appDeploy
	index := map[string]int{}
	changed := map[string]bool{}
	for i := range r.Applied {
		a := &r.Applied[i]
		if a.App == "" {
			continue
		}
		n, ok := index[a.App]
		if !ok {
			n = len(out)
			index[a.App] = n
			out = append(out, appDeploy{app: a.App, version: a.Version})
		}
		g := &out[n]
		if a.New {
			changed[a.App] = true
			g.version = a.Version
		}
		g.took += a.Took
		if a.End.After(g.end) {
			g.end = a.End
		}
		if a.Failure != nil {
			if g.failed == nil {
				g.failed = a
			}
			if a.Failure.verdict() == Fail {
				g.verdict = Fail
			}
		}
	}
	var kept []appDeploy
	for _, g := range out {
		if changed[g.app] || g.failed != nil {
			kept = append(kept, g)
		}
	}
	return kept
}

// checkName names what failed: the lane and its thing, or the lane alone when the lane itself failed.
func checkName(lane string, f Failure) string {
	if f.Thing == lane {
		return lane
	}
	return lane + ":" + f.Thing
}

// verdict is fail when the change was tried and did not hold (it did not take, or it could not be put back), and
// error when it could not be tried (the lane refused its input, or the change could not be made, and nothing changed).
func (f Failure) verdict() string {
	if f.Step == "healthy" || f.Step == "rollback" {
		return Fail
	}
	return Error
}

// account is the reason a line gives: what broke, from the failure's own reason, and how to recover, by the step it
// failed at. more is how many other failures the tick had. It fits the contract's length by cutting the failure's own
// words, never the recovery.
func (f Failure) account(check string, more int) string {
	var how string
	switch f.Step {
	case "plan":
		how = "Nothing changed. Fix what git declares for it."
	case "fix":
		how = "It is left as it was. The next tick tries again; if it fails again, read the output at log_ref."
	case "healthy":
		how = "It was rolled back. Fix the change in git."
	case "rollback":
		how = "It could not be put back, so it may be neither the old nor the new. Read the output at log_ref and repair it on the node."
	default:
		how = "Read the output at log_ref."
	}
	if more > 0 {
		how += fmt.Sprintf(" %d more failed in this tick.", more)
	}
	head := fmt.Sprintf("%s failed at %s: ", check, f.Step)
	tail := " " + how
	room := reasonMax - utf8.RuneCountInString(head) - utf8.RuneCountInString(tail)
	reason := strings.Join(strings.Fields(f.Reason), " ")
	if utf8.RuneCountInString(reason) > room {
		reason = string([]rune(reason)[:room-3]) + "..."
	}
	return head + reason + tail
}
