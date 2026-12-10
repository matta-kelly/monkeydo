package releases

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/matta-kelly/monkeydo/engine"
	"github.com/matta-kelly/monkeydo/internal/schema"
)

const sha = "0123456789abcdef0123456789abcdef01234567"

// events are the lines the tick would write, each one held to the contract.
func (w *world) events(res engine.Result) []engine.Event {
	w.t.Helper()
	contract, err := os.ReadFile("../../testdata/change-event.schema.json")
	if err != nil {
		w.t.Fatal(err)
	}
	now := time.Now()
	evs := res.Events(engine.TickFacts{Node: "n", Commit: sha, Start: now.Add(-time.Second), End: now, LogRef: "n:/var/lib/monkeydo/logs/x.log"})
	for _, e := range evs {
		line, _ := json.Marshal(e)
		if err := schema.Validate(contract, line); err != nil {
			w.t.Fatalf("%s: %v", line, err)
		}
	}
	return evs
}

func TestANewVersionIsAnAppLineAndATickThatChangesNothingIsOnlyATotal(t *testing.T) {
	w := newWorld(t)
	w.list(w.crate("v3.4.0"))
	evs := w.events(w.tick())
	if len(evs) != 2 || evs[0].Step != "release" || evs[0].App != "crate" || evs[0].Version != "v3.4.0" || evs[0].Verdict != "pass" ||
		evs[1].Step != "total" || evs[1].Verdict != "pass" || evs[1].Commit != sha || evs[1].Run != evs[0].Run {
		t.Fatalf("events: %+v", evs)
	}

	evs = w.events(w.tick())
	if len(evs) != 1 || evs[0].Step != "total" || evs[0].App != "" {
		t.Fatalf("a tick that changes nothing: %+v", evs)
	}
}

func TestARemovalIsNoAppLine(t *testing.T) {
	w := newWorld(t)
	w.list(w.crate("v3.4.0"))
	w.tick()
	w.list("")
	if evs := w.events(w.tick()); len(evs) != 1 || evs[0].Step != "total" {
		t.Fatalf("events: %+v", evs)
	}
}

func TestARelinkOfTheVersionInPlaceIsNoAppLine(t *testing.T) {
	w := newWorld(t)
	line := w.crate("v3.4.0")
	w.list(line)
	w.tick()
	w.list(strings.TrimSpace(line) + " bin=bin/crate\n")
	res := w.tick()
	if len(res.Applied) != 1 {
		t.Fatalf("the tick tried %+v, want the relink", res.Applied)
	}
	if evs := w.events(res); len(evs) != 1 || evs[0].Step != "total" {
		t.Fatalf("events: %+v", evs)
	}
}

func TestAReleaseThatDoesNotMatchItsDigestIsAnErrorAppLineAndAnErrorTotalWithTheReason(t *testing.T) {
	w := newWorld(t)
	line := w.crate("v3.4.0")
	for p := range w.web.files {
		w.web.files[p] = append(w.web.files[p], 0)
	}
	w.list(line)
	evs := w.events(w.tick())
	if len(evs) != 2 {
		t.Fatalf("events: %+v", evs)
	}
	for _, e := range evs {
		if e.Verdict != "error" || e.FailedCheck != "releases:crate" || e.LogRef == "" || !strings.Contains(e.Reason, "does not match its pinned digest") || !strings.Contains(e.Reason, "tries again") {
			t.Fatalf("%s: %+v", e.Step, e)
		}
	}
	if evs[0].App != "crate" || evs[0].Version != "v3.4.0" {
		t.Fatalf("the app line names what was tried: %+v", evs[0])
	}
}
