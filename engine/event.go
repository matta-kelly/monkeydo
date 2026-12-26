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
// and its descriptions are there. One tick makes one line for each app it deployed or failed to change (step "release")
// and one for the tick (step "total").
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

// line is what every line of the tick holds: a step that ended, how long it took, and a pass until something says else.
func (f TickFacts) line(step string, end time.Time, took time.Duration) Event {
	return Event{SchemaVersion: EventsSchemaVersion, TS: end.UTC().Format(time.RFC3339), Source: "monkeydo", Event: "deployed",
		Layer: "deploy", Run: f.Run(), Step: step, Verdict: Pass, Repo: declarationRepo, Commit: f.Commit, Node: f.Node,
		DurationS: took.Seconds()}
}

// App is the line of one change: a deploy that held (the change's New), or an app's change that failed. ok is false for
// any other change, which deploys no app.
func (f TickFacts) App(a Applied) (e Event, ok bool) {
	if a.App == "" || (!a.New && a.Failure == nil) {
		return Event{}, false
	}
	e = f.line("release", a.End, a.Took)
	e.App, e.Version = a.App, strings.TrimPrefix(a.Version, "v")
	if a.Failure != nil {
		check := checkName(a.Lane, *a.Failure)
		e.Verdict, e.FailedCheck, e.Reason, e.LogRef = a.Failure.verdict(), check, a.Failure.account(check, ""), f.LogRef
	}
	return e, true
}

// Events are the change_event lines of the tick, in order: one for each app it deployed or failed to change, then its
// total.
func (r Result) Events(f TickFacts) []Event {
	var out []Event
	for _, a := range r.Applied {
		if e, ok := f.App(a); ok {
			out = append(out, e)
		}
	}
	return append(out, r.Total(f))
}

// Total is the tick's own line. The node is at the commit, "deployed", when the tick left nothing: one that left changes
// for the next tick is the emitter's own work so far, an "operation". A failure is a deploy of the commit that failed.
func (r Result) Total(f TickFacts) Event {
	total := f.line("total", f.End, f.End.Sub(f.Start))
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
		more := ""
		if n > 1 {
			more = fmt.Sprintf(" %d more failed in this tick.", n-1)
		}
		if len(r.Left) > 0 {
			more += fmt.Sprintf(" %d changes left for the next tick.", len(r.Left))
		}
		total.FailedCheck, total.Reason, total.LogRef = firstCheck, first.account(firstCheck, more), f.LogRef
	} else if len(r.Left) > 0 {
		var things []string
		for _, l := range r.Left {
			things = append(things, filepath.Base(l.Thing))
		}
		total.Event = "operation"
		total.Reason = fmt.Sprintf("%d changes left for the next tick, for want of time (the tick's limit): %s", len(r.Left), strings.Join(things, ", "))
		if rs := []rune(total.Reason); len(rs) > reasonMax {
			total.Reason = string(rs[:reasonMax-3]) + "..."
		}
	}
	return total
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
// failed at, and more, what else the tick has to say. It fits the contract's length by cutting the failure's own
// words, never the recovery.
func (f Failure) account(check, more string) string {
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
	how += more
	head := fmt.Sprintf("%s failed at %s: ", check, f.Step)
	tail := " " + how
	room := reasonMax - utf8.RuneCountInString(head) - utf8.RuneCountInString(tail)
	reason := strings.Join(strings.Fields(f.Reason), " ")
	if utf8.RuneCountInString(reason) > room {
		reason = string([]rune(reason)[:room-3]) + "..."
	}
	return head + reason + tail
}
