package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/matta-kelly/monkeydo/internal/schema"
)

const testSHA = "0123456789abcdef0123456789abcdef01234567"

// releaseChange is a fake change that is a release.
type releaseChange struct {
	fakeChange
	app, version string
}

func (c *releaseChange) Release() (string, string, bool) { return c.app, c.version, true }

type releaseLane struct{ fakeLane }

func (l *releaseLane) Plan(_ context.Context, _ Source, _ []string) ([]Change, []string, error) {
	var out []Change
	for _, c := range l.changes {
		out = append(out, &releaseChange{fakeChange: *c, app: c.thing, version: "v2"})
	}
	return out, l.want, nil
}

func eventsOf(t *testing.T, lanes ...Lane) []Event {
	t.Helper()
	res := Run(context.Background(), Source{}, lanes, newRecord(t), &bytes.Buffer{})
	now := time.Now()
	evs := res.Events(TickFacts{Node: "n", Commit: testSHA, Start: now.Add(-2 * time.Second), End: now, LogRef: "n:/var/lib/monkeydo/logs/n.log"})
	contract, err := os.ReadFile("../testdata/change-event.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range evs {
		line, _ := json.Marshal(e)
		if err := schema.Validate(contract, line); err != nil {
			t.Fatalf("%s: %v", line, err)
		}
	}
	return evs
}

func TestARolledBackReleaseIsAFailAndTheTotalFailsWithItsRecovery(t *testing.T) {
	evs := eventsOf(t, &releaseLane{fakeLane{name: "releases", changes: []*fakeChange{{thing: "crate", owned: true, healthyErr: errors.New("crate.service restarted twice")}}}})
	if len(evs) != 2 || evs[0].Verdict != Fail || evs[1].Verdict != Fail || evs[1].FailedCheck != "releases:crate" ||
		!strings.Contains(evs[1].Reason, "restarted twice") || !strings.Contains(evs[1].Reason, "rolled back") || evs[1].LogRef == "" {
		t.Fatalf("events: %+v", evs)
	}
}

func TestALaneThatRefusesItsInputIsAnErrorNamedByTheLane(t *testing.T) {
	evs := eventsOf(t, &fakeLane{name: "packages", err: errors.New("line 3: no such package name")})
	if len(evs) != 1 || evs[0].Verdict != Error || evs[0].FailedCheck != "packages" || !strings.Contains(evs[0].Reason, "Nothing changed") {
		t.Fatalf("events: %+v", evs)
	}
}

func TestOneFailAmongManyFailuresMakesTheTotalAFailAndNamesTheFirst(t *testing.T) {
	evs := eventsOf(t,
		&fakeLane{name: "files", changes: []*fakeChange{{thing: "/etc/a", owned: true, fixErr: errors.New("read-only")}}},
		&fakeLane{name: "units", changes: []*fakeChange{{thing: "x.timer", owned: true, healthyErr: errors.New("failed")}}})
	total := evs[len(evs)-1]
	if total.Verdict != Fail || total.FailedCheck != "files:/etc/a" || !strings.Contains(total.Reason, "1 more failed") {
		t.Fatalf("total: %+v", total)
	}
	for _, e := range evs[:len(evs)-1] {
		t.Fatalf("a change that is no release is no app line: %+v", e)
	}
}

func TestALongReasonIsCutAndTheRecoveryStays(t *testing.T) {
	evs := eventsOf(t, &fakeLane{name: "units", changes: []*fakeChange{{thing: "x.timer", owned: true, healthyErr: errors.New(strings.Repeat("é long ", 200))}}})
	r := evs[0].Reason
	if utf8.RuneCountInString(r) > 500 || !strings.HasSuffix(r, "Fix the change in git.") || !strings.Contains(r, "...") {
		t.Fatalf("%d characters: %s", utf8.RuneCountInString(r), r)
	}
}

func TestATickThatHeldIsAPassWithNoFailureFields(t *testing.T) {
	evs := eventsOf(t, &fakeLane{name: "files", changes: []*fakeChange{{thing: "/etc/a", owned: true}}})
	if len(evs) != 1 || evs[0].Verdict != Pass || evs[0].FailedCheck != "" || evs[0].LogRef != "" || evs[0].DurationS != 2 {
		t.Fatalf("events: %+v", evs)
	}
}
