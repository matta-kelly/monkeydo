package units

import (
	"reflect"
	"strings"
	"testing"

	"github.com/matta-kelly/monkeydo/engine"
	"github.com/matta-kelly/monkeydo/node"
)

func TestAStopNeedsAUnitAndAReasonAndNeverContradictsTheList(t *testing.T) {
	for what, content := range map[string]string{
		"no reason":              "stop a.service\n",
		"a blank reason":         "stop a.service   \n",
		"no unit":                "stop \n",
		"not a unit":             "stop a.conf because\n",
		"no account":             "stop /a.service because\n",
		"the tick's own unit":    "stop dazoo-sync.service because\n",
		"listed and stopped":     "a.service\nstop a.service because\n",
		"declared twice":         "stop a.service one\nstop a.service two\n",
		"an account's unit, bad": "stop loke/a.conf because\n",
	} {
		w := newWorld(t, systemd{})
		w.list(content)
		if _, err := Stops(engine.Source{Checkout: w.checkout, Node: "mutable/n"}); err == nil {
			t.Errorf("%s: a stop that says too little, or too much, was taken", what)
		}
		if _, err := Read(engine.Source{Checkout: w.checkout, Node: "mutable/n"}); err == nil {
			t.Errorf("%s: check's read does not refuse it", what)
		}
	}
	// a reason, a comment after it is cut, the same unit in an account is another stop, and a listed unit is another
	w := newWorld(t, systemd{})
	w.list("b.service\nstop a.service moved to the new host # not part of the reason\nstop loke/a.service the account's own\n")
	stops, err := Stops(engine.Source{Checkout: w.checkout, Node: "mutable/n"})
	want := []Stop{{"loke", "a.service", "the account's own"}, {"root", "a.service", "moved to the new host"}}
	if err != nil || !reflect.DeepEqual(stops, want) {
		t.Fatalf("%+v, %v", stops, err)
	}
	if listed, _ := Read(engine.Source{Checkout: w.checkout, Node: "mutable/n"}); !reflect.DeepEqual(listed, []string{"b.service"}) {
		t.Fatalf("listed %v", listed)
	}
}

func TestAUnitGitDeclaresStoppedIsStoppedAndKeptStopped(t *testing.T) {
	w := newWorld(t, systemd{"a.service": {load: "loaded", file: "enabled", active: true}, "b.service": {load: "loaded", file: "enabled", active: true}})
	w.list("b.service\nstop a.service the move to the new host\n")

	res := w.tick()

	if !res.OK() || w.sd["a.service"].active || !w.sd["b.service"].active {
		t.Fatalf("ok %v, a %+v; log:\n%s", res.OK(), w.sd["a.service"], w.log.String())
	}
	if !reflect.DeepEqual(w.rec.Owned("units"), []string{"stopped:root/a.service"}) {
		t.Fatalf("owned %v", w.rec.Owned("units"))
	}
	// a second tick has nothing to do
	before := w.ran("systemctl stop")
	w.tick()
	if w.ran("systemctl stop") != before || w.sd["a.service"].active {
		t.Fatal("a stopped unit was stopped again, or started")
	}
	// a unit stopped on purpose, started by hand, is stopped again at the next tick
	w.sd["a.service"].active = true
	w.tick()
	if w.sd["a.service"].active {
		t.Fatal("the unit that git declares stopped was left running")
	}
}

func TestAStopThatLeavesGitStartsTheUnitOnce(t *testing.T) {
	w := newWorld(t, systemd{"a.service": {load: "loaded", file: "enabled", active: true}})
	w.list("stop a.service for now\n")
	w.tick()
	if w.sd["a.service"].active {
		t.Fatal("not stopped")
	}
	w.list("")

	res := w.tick()

	if !res.OK() || !w.sd["a.service"].active || len(w.rec.Owned("units")) != 0 {
		t.Fatalf("ok %v, a %+v, owned %v; log:\n%s", res.OK(), w.sd["a.service"], w.rec.Owned("units"), w.log.String())
	}
	// once: the next tick starts nothing
	starts := w.ran("systemctl restart")
	w.tick()
	if w.ran("systemctl restart") != starts {
		t.Fatal("started again")
	}
}

func TestAUnitStoppedByHandAndNotDeclaredIsLeftStopped(t *testing.T) {
	// monkeydo does not start an inactive unit by itself: starting is the operator's act, and a unit that stays down
	// is an alert
	w := newWorld(t, systemd{"a.service": {load: "loaded", file: "enabled", active: true}})
	w.list("# a.service runs, and is not listed\n")
	w.tick()
	w.sd["a.service"].active = false
	w.tick()
	if w.sd["a.service"].active {
		t.Fatal("monkeydo started a unit that was stopped by hand")
	}
}

func TestAStopOfAnAccountsUnitIsKeptInThatAccountsSystemd(t *testing.T) {
	w := newWorld(t, systemd{"loke.service": {load: "loaded", file: "enabled", active: true}})
	w.node.Answers = map[string]string{"getent passwd loke": "loke:x:1001:1001::/home/loke:/bin/bash"}
	do := w.node.Do
	w.node.Do = func(line string, stdin []byte) (string, error, bool) {
		// systemctl --user -M loke@ <verb> ...: the account's own, answered as the unit's
		return do(strings.Replace(line, "--user -M loke@ ", "", 1), stdin)
	}
	w.list("stop loke/loke.service the agent is moved\n")

	res := w.tick()

	if !res.OK() || w.sd["loke.service"].active || w.ran("systemctl --user -M loke@ stop loke.service") != 1 {
		t.Fatalf("ok %v, unit %+v, calls %v", res.OK(), w.sd["loke.service"], w.node.Calls())
	}
	if !reflect.DeepEqual(w.rec.Owned("units"), []string{"stopped:loke/loke.service"}) {
		t.Fatalf("owned %v", w.rec.Owned("units"))
	}
}

func TestAStopOfAnAccountNotOnTheNodeIsHeldByALaterTick(t *testing.T) {
	w := newWorld(t, systemd{})
	w.list("stop ghost/a.service not yet\n")
	// getent answers nothing for it: no account
	w.node.Do = func(line string, stdin []byte) (string, error, bool) {
		if strings.HasPrefix(line, "getent") {
			return "", &node.Exit{Code: 2}, true
		}
		return systemd{}.do(line, stdin)
	}
	if res := w.tick(); !res.OK() || len(w.rec.Owned("units")) != 0 {
		t.Fatalf("ok %v, owned %v", res.OK(), w.rec.Owned("units"))
	}
}
