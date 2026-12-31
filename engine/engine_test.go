package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// fakeChange records what the engine did with it.
type fakeChange struct {
	thing      string
	owned      bool
	fixErr     error
	healthyErr error
	fixed      bool
	undone     bool
}

func (c *fakeChange) Thing() string { return c.thing }
func (c *fakeChange) Owned() bool   { return c.owned }
func (c *fakeChange) Fix(context.Context) (Undo, error) {
	c.fixed = true
	return func(context.Context) error { c.undone = true; return nil }, c.fixErr
}
func (c *fakeChange) Healthy(context.Context) error { return c.healthyErr }

type fakeLane struct {
	name    string
	changes []*fakeChange
	want    []string
	err     error
	gotOwn  []string
}

func (l *fakeLane) Name() string { return l.name }
func (l *fakeLane) Plan(_ context.Context, _ Source, owned []string) ([]Change, []string, error) {
	l.gotOwn = owned
	if l.err != nil {
		return nil, nil, l.err
	}
	out := make([]Change, len(l.changes))
	for i, c := range l.changes {
		out[i] = c
	}
	return out, l.want, nil
}

func newRecord(t *testing.T) *Record {
	t.Helper()
	r, err := LoadRecord(filepath.Join(t.TempDir(), "record.json"))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestAnUnhealthyChangeIsRolledBackAloneAndTheRestHold(t *testing.T) {
	good := &fakeChange{thing: "/etc/a", owned: true}
	bad := &fakeChange{thing: "/etc/b", owned: true, healthyErr: errors.New("value did not read back")}
	after := &fakeChange{thing: "/etc/c", owned: true}
	lane := &fakeLane{name: "files", changes: []*fakeChange{good, bad, after}, want: []string{"/etc/a", "/etc/b", "/etc/c"}}
	rec := newRecord(t)
	var log bytes.Buffer

	res := Run(context.Background(), Source{}, []Lane{lane}, rec, &log)

	if good.undone || after.undone || !bad.undone {
		t.Fatalf("undone: good %v, bad %v, after %v; want only bad", good.undone, bad.undone, after.undone)
	}
	if !after.fixed {
		t.Fatal("the change after the failed one was not applied")
	}
	if got := res.Things("files"); !reflect.DeepEqual(got, []string{"/etc/b"}) {
		t.Fatalf("failed = %v, want [/etc/b]", got)
	}
	if got := rec.Owned("files"); !reflect.DeepEqual(got, []string{"/etc/a", "/etc/c"}) {
		t.Fatalf("owned = %v; a failed new thing is not owned", got)
	}
	if !strings.Contains(log.String(), "/etc/b: rolled back") {
		t.Fatalf("log does not say the rollback:\n%s", log.String())
	}
}

func TestAChangeThatCannotBeMadeIsLeftAsItWas(t *testing.T) {
	c := &fakeChange{thing: "/etc/a", owned: true, fixErr: errors.New("read-only")}
	lane := &fakeLane{name: "files", changes: []*fakeChange{c}, want: []string{"/etc/a"}}
	res := Run(context.Background(), Source{}, []Lane{lane}, newRecord(t), &bytes.Buffer{})
	if res.OK() || !c.undone {
		t.Fatalf("ok %v, undone %v; want failed and undone", res.OK(), c.undone)
	}
}

func TestARemovalDropsOwnershipAndAFailedOneKeepsIt(t *testing.T) {
	rec := newRecord(t)
	rec.Set("files", []string{"/etc/gone", "/etc/stuck"})
	gone := &fakeChange{thing: "/etc/gone", owned: false}
	stuck := &fakeChange{thing: "/etc/stuck", owned: false, healthyErr: errors.New("reload failed")}
	lane := &fakeLane{name: "files", changes: []*fakeChange{gone, stuck}}

	Run(context.Background(), Source{}, []Lane{lane}, rec, &bytes.Buffer{})

	if !reflect.DeepEqual(lane.gotOwn, []string{"/etc/gone", "/etc/stuck"}) {
		t.Fatalf("the lane was given %v, not what it owned", lane.gotOwn)
	}
	if got := rec.Owned("files"); !reflect.DeepEqual(got, []string{"/etc/stuck"}) {
		t.Fatalf("owned = %v; want the failed removal still owned", got)
	}
}

func TestARefusedLaneChangesNothingAndTheNextLaneRuns(t *testing.T) {
	rec := newRecord(t)
	rec.Set("files", []string{"/etc/a"})
	refused := &fakeLane{name: "files", err: errors.New("a file names a path monkeydo may not own")}
	next := &fakeLane{name: "packages", changes: []*fakeChange{{thing: "catatonit", owned: true}}, want: []string{"catatonit"}}
	var log bytes.Buffer

	res := Run(context.Background(), Source{}, []Lane{refused, next}, rec, &log)

	if !reflect.DeepEqual(rec.Owned("files"), []string{"/etc/a"}) {
		t.Fatalf("a refused lane changed its record: %v", rec.Owned("files"))
	}
	if !reflect.DeepEqual(rec.Owned("packages"), []string{"catatonit"}) {
		t.Fatalf("the next lane did not run: %v", rec.Owned("packages"))
	}
	if !reflect.DeepEqual(res.Things("files"), []string{"files"}) || !strings.Contains(log.String(), "files: refused") {
		t.Fatalf("failed %v, log:\n%s", res.Failed, log.String())
	}
}

func TestATickWithNoDifferenceChangesNothingAndSaysNothing(t *testing.T) {
	rec := newRecord(t)
	lane := &fakeLane{name: "files", want: []string{"/etc/a"}}
	var log bytes.Buffer
	res := Run(context.Background(), Source{}, []Lane{lane}, rec, &log)
	if !res.OK() || log.Len() != 0 {
		t.Fatalf("ok %v, log %q; want ok and silent", res.OK(), log.String())
	}
	if !reflect.DeepEqual(rec.Owned("files"), []string{"/etc/a"}) {
		t.Fatalf("owned = %v; what git has and the node matches is owned", rec.Owned("files"))
	}
}

func TestTheRecordSurvivesASaveAndALoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "record.json")
	r, _ := LoadRecord(path)
	r.Set("files", []string{"/etc/b", "/etc/a"})
	if err := r.Save(); err != nil {
		t.Fatal(err)
	}
	again, err := LoadRecord(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(again.Owned("files"), []string{"/etc/a", "/etc/b"}) {
		t.Fatalf("owned after a load = %v", again.Owned("files"))
	}
}

func TestTheRecordNamesEachLaneThatOwnsSomething(t *testing.T) {
	r := newRecord(t)
	r.Set("containers@b", []string{"x"})
	r.Set("containers@a", []string{"y"})
	r.Set("files", nil)
	if got := strings.Join(r.Lanes(), ","); got != "containers@a,containers@b" {
		t.Fatalf("lanes = %s", got)
	}
}

func TestEachFailureKeepsItsStepAndItsReasonForTheTicksStatus(t *testing.T) {
	refused := &fakeLane{name: "files", err: errors.New("a file names a path monkeydo may not own")}
	unmade := &fakeChange{thing: "catatonit", owned: true, fixErr: errors.New("no such package")}
	unhealthy := &fakeChange{thing: "loke.kube", owned: true, healthyErr: errors.New("loke.service failed")}
	held := &fakeLane{name: "units", changes: []*fakeChange{{thing: "a.timer", owned: true}}, want: []string{"a.timer"}}
	lanes := []Lane{refused, &fakeLane{name: "packages", changes: []*fakeChange{unmade}}, &fakeLane{name: "containers@loke", changes: []*fakeChange{unhealthy}}, held}

	res := Run(context.Background(), Source{}, lanes, newRecord(t), &bytes.Buffer{})
	at := time.Date(2026, 12, 8, 14, 6, 16, 0, time.UTC)
	tick := res.Tick(at, "0.11.0", "5224a70")

	want := Tick{At: at, Version: "0.11.0", Rev: "5224a70", OK: false, Lanes: []TickLane{
		{Lane: "files", Failed: []Failure{{Thing: "files", Step: "plan", Reason: "a file names a path monkeydo may not own"}}},
		{Lane: "packages", Failed: []Failure{{Thing: "catatonit", Step: "fix", Reason: "no such package"}}},
		{Lane: "containers@loke", Failed: []Failure{{Thing: "loke.kube", Step: "healthy", Reason: "loke.service failed"}}},
		{Lane: "units", OK: true},
	}}
	if !reflect.DeepEqual(tick, want) {
		t.Fatalf("the tick's status:\n got %+v\nwant %+v", tick, want)
	}
}

func TestAChangeThatCouldNotBePutBackSaysSo(t *testing.T) {
	stuck := &stuckChange{}
	res := Run(context.Background(), Source{}, []Lane{&anyLane{name: "files", changes: []Change{stuck}}}, newRecord(t), &bytes.Buffer{})
	f := res.Failed["files"]
	if len(f) != 1 || f[0].Step != "rollback" || !strings.Contains(f[0].Reason, "did not take") || !strings.Contains(f[0].Reason, "disk full") {
		t.Fatalf("failures %+v; want one at rollback, with both reasons", f)
	}
}

func TestTheTicksStatusIsWrittenWholeAndOnlyRootReadsIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tick.json")
	tick := Tick{At: time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC), Version: "dev", OK: true, Lanes: []TickLane{{Lane: "files", OK: true}}}
	if err := SaveTick(path, tick); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("stat %v, mode %v; want 0600", err, info.Mode().Perm())
	}
	data, _ := os.ReadFile(path)
	var back Tick
	if err := json.Unmarshal(data, &back); err != nil || !reflect.DeepEqual(back, tick) {
		t.Fatalf("read back %+v, %v; want %+v", back, err, tick)
	}
	if _, err := os.Stat(path + ".new"); !os.IsNotExist(err) {
		t.Fatal("the temporary file was left behind")
	}
}

// stuckChange does not take, and cannot be put back.
type stuckChange struct{}

func (stuckChange) Thing() string { return "/etc/a" }
func (stuckChange) Owned() bool   { return true }
func (stuckChange) Fix(context.Context) (Undo, error) {
	return func(context.Context) error { return errors.New("disk full") }, nil
}
func (stuckChange) Healthy(context.Context) error { return errors.New("did not take") }

type anyLane struct {
	name    string
	changes []Change
}

func (l *anyLane) Name() string { return l.name }
func (l *anyLane) Plan(context.Context, Source, []string) ([]Change, []string, error) {
	return l.changes, nil, nil
}

func TestAChangeLeftForTheNextTickIsNoFailureAndStaysAsItWas(t *testing.T) {
	good := &fakeChange{thing: "/etc/a", owned: true}
	late := &fakeChange{thing: "/etc/b", owned: true, fixErr: Deferred{Why: "b may need 20s and the tick has 5s left"}}
	lane := &fakeLane{name: "containers", changes: []*fakeChange{good, late}, want: []string{"/etc/a", "/etc/b"}}
	rec := newRecord(t)
	var log bytes.Buffer

	res := Run(context.Background(), Source{}, []Lane{lane}, rec, &log)

	if !res.OK() || len(res.Failed) != 0 || len(res.Applied) != 1 {
		t.Fatalf("ok %v, failed %v, applied %d", res.OK(), res.Failed, len(res.Applied))
	}
	if !reflect.DeepEqual(res.Left, []Left{{Lane: "containers", Thing: "/etc/b", Why: "b may need 20s and the tick has 5s left"}}) {
		t.Fatalf("left %+v", res.Left)
	}
	// it is not the lane's yet: a thing that was not owned before stays out of the record
	if !reflect.DeepEqual(rec.Owned("containers"), []string{"/etc/a"}) || late.undone {
		t.Fatalf("owned %v, undone %v", rec.Owned("containers"), late.undone)
	}
	if !strings.Contains(log.String(), "/etc/b: left for the next tick: b may need 20s") || strings.Contains(log.String(), "could not change it") {
		t.Fatalf("log:\n%s", log.String())
	}
	if tick := res.Tick(time.Now(), "v", "r"); !tick.OK || len(tick.Left) != 1 {
		t.Fatalf("tick %+v", tick)
	}
}

// deployChange is the deploy of an app, which says when it is fixed and when it is judged.
type deployChange struct {
	fakeChange
	ref   AppRef
	fix   func()
	judge func()
}

func (c *deployChange) App() (AppRef, bool) { return c.ref, c.ref.App != "" }
func (c *deployChange) Fix(ctx context.Context) (Undo, error) {
	c.fix()
	return c.fakeChange.Fix(ctx)
}
func (c *deployChange) Healthy(ctx context.Context) error {
	c.judge()
	return c.fakeChange.Healthy(ctx)
}

type changesLane []Change

func (l changesLane) Name() string { return "containers" }
func (l changesLane) Plan(context.Context, Source, []string) ([]Change, []string, error) {
	return l, nil, nil
}

func TestDeploysAreFixedInTurnAndJudgedTogetherUpToTheLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		fixing, judging, most := 0, 0, 0
		var lane changesLane
		for i := range 2*Together + 1 {
			lane = append(lane, &deployChange{ref: AppRef{App: strconv.Itoa(i), New: true}, fakeChange: fakeChange{thing: strconv.Itoa(i), owned: true},
				fix: func() {
					if fixing++; fixing != 1 {
						t.Error("two changes were made at once")
					}
					time.Sleep(time.Millisecond)
					fixing--
				},
				judge: func() {
					mu.Lock()
					judging++
					most = max(most, judging)
					mu.Unlock()
					time.Sleep(time.Minute)
					mu.Lock()
					judging--
					mu.Unlock()
				}})
		}
		start := time.Now()

		res := Run(context.Background(), Source{}, []Lane{lane}, newRecord(t), &bytes.Buffer{})

		if !res.OK() || len(res.Applied) != len(lane) || most != Together {
			t.Fatalf("ok %v, %d applied, %d judged at once, want %d", res.OK(), len(res.Applied), most, Together)
		}
		if took := time.Since(start).Round(time.Minute); took != 3*time.Minute {
			t.Fatalf("%d deploys of a minute took %s, want three rounds", len(lane), took)
		}
	})
}

func TestAChangeThatIsNoDeployIsJudgedBetweenWhatIsBeforeAndAfterIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var got []string
		say := func(s string) func() { return func() { mu.Lock(); got = append(got, s); mu.Unlock() } }
		change := func(name string, deploy bool, takes time.Duration) Change {
			ref := AppRef{App: name, New: deploy}
			return &deployChange{ref: ref, fakeChange: fakeChange{thing: name, owned: true}, fix: say("fix " + name), judge: func() {
				time.Sleep(takes)
				say("judged " + name)()
			}}
		}
		lane := changesLane{change("a", true, 2*time.Minute), change("b", true, time.Minute), change("db", false, time.Minute), change("c", true, 0)}

		Run(context.Background(), Source{}, []Lane{lane}, newRecord(t), &bytes.Buffer{})

		want := "fix a, fix b, judged b, judged a, fix db, judged db, fix c, judged c"
		if s := strings.Join(got, ", "); s != want {
			t.Fatalf("got  %s\nwant %s", s, want)
		}
	})
}

// oneWay is a change whose Fix gives the undo it is told to, and which does not take.
type oneWay struct {
	fakeChange
	undo Undo
}

func (c *oneWay) Fix(context.Context) (Undo, error) { return c.undo, nil }

type oneWayLane struct{ c *oneWay }

func (oneWayLane) Name() string { return "units" }
func (l oneWayLane) Plan(context.Context, Source, []string) ([]Change, []string, error) {
	return []Change{l.c}, nil, nil
}

func TestAChangeWithNoWayBackThatDoesNotTakeIsARollbackThatFailedAndTheTickGoesOn(t *testing.T) {
	for name, undo := range map[string]Undo{"none given": nil, "said": NoWayBack("the folder is gone")} {
		c := &oneWay{fakeChange: fakeChange{thing: "old.service", healthyErr: errors.New("still failed")}, undo: undo}
		after := &fakeChange{thing: "/etc/a", owned: true}
		var log bytes.Buffer

		res := Run(context.Background(), Source{}, []Lane{oneWayLane{c}, &fakeLane{name: "files", changes: []*fakeChange{after}}}, newRecord(t), &log)

		f := res.Failed["units"]
		if len(f) != 1 || f[0].Step != "rollback" || !strings.Contains(f[0].Reason, "still failed") || !strings.Contains(f[0].Reason, "no way back") {
			t.Errorf("%s: %+v", name, f)
		}
		if undo != nil && !strings.Contains(f[0].Reason, "the folder is gone") {
			t.Errorf("%s: the reason does not say why: %q", name, f[0].Reason)
		}
		if !after.fixed {
			t.Errorf("%s: the tick stopped there", name)
		}
	}
}
