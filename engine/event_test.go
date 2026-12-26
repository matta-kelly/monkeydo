package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/matta-kelly/monkeydo/internal/contract"
)

const testSHA = "0123456789abcdef0123456789abcdef01234567"

// releaseChange is a fake change that is a release.
type releaseChange struct {
	fakeChange
	app, version string
	new          bool // the change is the deploy of that version
}

func (c *releaseChange) App() (AppRef, bool) {
	return AppRef{App: c.app, Version: c.version, New: c.new}, true
}

// releaseLane's changes belong to the app release app; new says they deploy it.
type releaseLane struct {
	fakeLane
	app string
	new bool
}

func (l *releaseLane) Plan(_ context.Context, _ Source, _ []string) ([]Change, []string, error) {
	var out []Change
	for _, c := range l.changes {
		out = append(out, &releaseChange{fakeChange: *c, app: l.app, version: "v2", new: l.new})
	}
	return out, l.want, nil
}

func eventsOf(t *testing.T, lanes ...Lane) []Event {
	t.Helper()
	res := Run(context.Background(), Source{}, lanes, newRecord(t), &bytes.Buffer{})
	now := time.Now()
	evs := res.Events(TickFacts{Node: "n", Commit: testSHA, Start: now.Add(-2 * time.Second), End: now, LogRef: "n:/var/lib/monkeydo/logs/n.log"})
	for _, e := range evs {
		line, _ := json.Marshal(e)
		contract.Check(t, line)
	}
	return evs
}

func TestARolledBackReleaseIsAFailAndTheTotalFailsWithItsRecovery(t *testing.T) {
	evs := eventsOf(t, &releaseLane{fakeLane: fakeLane{name: "releases", changes: []*fakeChange{{thing: "crate", owned: true, healthyErr: errors.New("crate.service restarted twice")}}}, app: "crate", new: true})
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

func TestADeployWhoseUnitFailsIsOneFailLineAfterItsReleaseWasFetched(t *testing.T) {
	evs := eventsOf(t,
		&releaseLane{fakeLane: fakeLane{name: "releases", changes: []*fakeChange{{thing: "shop", owned: true}}}, app: "shop"},
		&releaseLane{fakeLane: fakeLane{name: "containers", changes: []*fakeChange{
			{thing: "/etc/containers/systemd/shop.container", owned: true, healthyErr: errors.New("shop.service is not active")}}}, app: "shop", new: true})
	if len(evs) != 2 {
		t.Fatalf("one line for the app and one for the tick: %+v", evs)
	}
	app, total := evs[0], evs[1]
	if app.App != "shop" || app.Version != "2" || app.Verdict != Fail || app.FailedCheck != "containers:/etc/containers/systemd/shop.container" ||
		!strings.Contains(app.Reason, "shop.service is not active") || app.LogRef == "" {
		t.Fatalf("app line: %+v", app)
	}
	if total.App != "" || total.Verdict != Fail || total.FailedCheck != app.FailedCheck {
		t.Fatalf("total: %+v", total)
	}
}

func TestAContainerThatFailsOnAnUnchangedReleaseStillNamesItsApp(t *testing.T) {
	evs := eventsOf(t, &releaseLane{fakeLane: fakeLane{name: "containers", changes: []*fakeChange{
		{thing: "/etc/containers/systemd/shop.container.d/node.conf", owned: true, healthyErr: errors.New("shop.service is not active")}}}, app: "shop"})
	if len(evs) != 2 || evs[0].App != "shop" || evs[0].Verdict != Fail {
		t.Fatalf("events: %+v", evs)
	}
}

func TestAContainerThatHeldOnAnUnchangedReleaseIsNoAppLine(t *testing.T) {
	evs := eventsOf(t, &releaseLane{fakeLane: fakeLane{name: "containers", changes: []*fakeChange{{thing: "/etc/containers/systemd/shop.container", owned: true}}}, app: "shop"})
	if len(evs) != 1 || evs[0].Step != "total" {
		t.Fatalf("events: %+v", evs)
	}
}

func TestATickThatFailedSaysWhatItLeftToo(t *testing.T) {
	res := Result{Lanes: []string{"containers"}, Failed: map[string][]Failure{"containers": {{Thing: "a", Step: "healthy", Reason: "a is not active"}}},
		Left: []Left{{Lane: "containers", Thing: "b"}, {Lane: "containers", Thing: "c"}}}
	total := res.Total(TickFacts{Node: "n", Commit: testSHA, Start: time.Now(), End: time.Now(), LogRef: "n:/x"})
	if total.Event != "deployed" || total.Verdict != Fail || !strings.Contains(total.Reason, "2 changes left for the next tick") {
		t.Fatalf("total: %+v", total)
	}
}
