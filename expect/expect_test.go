package expect

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/matta-kelly/monkeydo/engine"
	"github.com/matta-kelly/monkeydo/node"
)

// props are what systemd says of a unit of the test's node.
type props struct{ load, active, typ, remain, triggeredBy string }

// machine is a node's systemd, and its passwd.
func machine(t *testing.T, dir string, system, loke map[string]props) *node.Fake {
	t.Helper()
	show := func(units map[string]props, unit string) string {
		p, ok := units[unit]
		if !ok {
			p = props{load: "not-found", active: "inactive"}
		}
		return "LoadState=" + p.load + "\nActiveState=" + p.active + "\nType=" + p.typ + "\nRemainAfterExit=" + p.remain + "\nTriggeredBy=" + p.triggeredBy
	}
	return &node.Fake{Root: dir, Do: func(line string, _ []byte) (string, error, bool) {
		f := strings.Fields(line)
		switch {
		case f[0] == "getent" && f[2] == "loke":
			return "loke:x:1001:1001::/home/loke:/bin/bash", nil, true
		case f[0] == "getent":
			return "", &node.Exit{Code: 2}, true
		case f[0] == "systemctl" && f[1] == "show":
			return show(system, f[len(f)-1]), nil, true
		case f[0] == "systemctl" && f[1] == "--user" && f[2] == "-M" && f[3] == "loke@" && f[4] == "show":
			return show(loke, f[len(f)-1]), nil, true
		}
		return "", nil, false
	}}
}

func git(t *testing.T, checkout, rel, content string) {
	t.Helper()
	p := filepath.Join(checkout, "nodes", "mutable", "n", rel)
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func world(t *testing.T) (string, engine.Source) {
	checkout := t.TempDir()
	git(t, checkout, "vars.env", "DOMAIN=example.test\n")
	git(t, checkout, "web.container", "[Container]\nImage=x\n")
	git(t, checkout, "api.container", "[Container]\nImage=x\n")
	git(t, checkout, "gone.container", "[Container]\nImage=x\n")
	git(t, checkout, "backup.container", "[Container]\nImage=x\n[Service]\nType=oneshot\n")
	git(t, checkout, "users/loke/loke.container", "[Container]\nImage=x\n")
	git(t, checkout, "units", "# what runs outside a container\nfoo.service\nbar.timer\ntick.service\nstop old.service moved to the new host: see the migration note\n")
	return checkout, engine.Source{Checkout: checkout, Node: "mutable/n"}
}

func TestEachUnitAKeptUnitIsSaidWithItsStateAndWhatShouldNotBeIsLeftOut(t *testing.T) {
	_, src := world(t)
	n := machine(t, t.TempDir(), map[string]props{
		"web.service":    {load: "loaded", active: "active", typ: "notify"},                               // running
		"api.service":    {load: "loaded", active: "inactive", typ: "notify"},                             // stopped by hand, exit 0
		"backup.service": {load: "loaded", active: "inactive", typ: "oneshot", remain: "no"},              // a job
		"foo.service":    {load: "loaded", active: "active", typ: "simple"},                               // listed, running
		"bar.timer":      {load: "loaded", active: "active"},                                              // a timer is active, waiting
		"tick.service":   {load: "loaded", active: "inactive", typ: "oneshot", triggeredBy: "tick.timer"}, // a timer starts it
		"old.service":    {load: "loaded", active: "inactive", typ: "simple"},                             // declared stopped
	}, map[string]props{"loke.service": {load: "loaded", active: "inactive", typ: "notify"}})

	units, err := Collect(context.Background(), n, src, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := Text(units)
	for _, want := range []string{
		`monkeydo_unit_expected{scope="root",unit="web.service"} 1`,
		`monkeydo_unit_state{scope="root",unit="web.service",state="active"} 1`,
		// stopped by hand: still expected, and its state is the alert's to read
		`monkeydo_unit_expected{scope="root",unit="api.service"} 1`,
		`monkeydo_unit_state{scope="root",unit="api.service",state="inactive"} 1`,
		// a unit that is in git and not on the node
		`monkeydo_unit_expected{scope="root",unit="gone.service"} 1`,
		`monkeydo_unit_state{scope="root",unit="gone.service",state="not-found"} 1`,
		`monkeydo_unit_expected{scope="root",unit="foo.service"} 1`,
		`monkeydo_unit_expected{scope="root",unit="bar.timer"} 1`,
		// declared stopped: 0, with its reason
		`monkeydo_unit_expected{scope="root",unit="old.service",reason="moved to the new host: see the migration note"} 0`,
		// an account's unit: its state is said here, since node_exporter does not see an account's systemd
		`monkeydo_unit_expected{scope="loke",unit="loke.service"} 1`,
		`monkeydo_unit_state{scope="loke",unit="loke.service",state="inactive"} 1`,
	} {
		if !strings.Contains(got, want+"\n") {
			t.Errorf("missing %s in:\n%s", want, got)
		}
	}
	for _, not := range []string{`unit="backup.service"`, `unit="tick.service"`} {
		if strings.Contains(got, not) {
			t.Errorf("%s is normally inactive, and is said: \n%s", not, got)
		}
	}
	// a unit that was removed from git has no series: nothing says it
	if strings.Contains(got, "ghost") {
		t.Errorf("a removed unit is said")
	}
}

func TestAUnitRemovedFromGitIsNoLongerSaid(t *testing.T) {
	checkout, src := world(t)
	n := machine(t, t.TempDir(), map[string]props{"api.service": {load: "loaded", active: "active", typ: "notify"}}, nil)
	before, _ := Collect(context.Background(), n, src, nil)
	if !strings.Contains(Text(before), `unit="api.service"`) {
		t.Fatal("api.service is not said while git has it")
	}
	_ = os.Remove(filepath.Join(checkout, "nodes", "mutable", "n", "api.container"))
	after, err := Collect(context.Background(), n, src, nil)
	if err != nil || strings.Contains(Text(after), `unit="api.service"`) {
		t.Fatalf("a removed unit is still said (%v):\n%s", err, Text(after))
	}
}

func TestADeclaredStopOfAnAccountsUnitAndALongReasonFitTheLabel(t *testing.T) {
	checkout, src := world(t)
	git(t, checkout, "units", "stop loke/loke.service "+strings.Repeat("a long reason ", 10)+"with \"quotes\"\n")
	n := machine(t, t.TempDir(), nil, map[string]props{"loke.service": {load: "loaded", active: "inactive", typ: "notify"}})
	units, err := Collect(context.Background(), n, src, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(Text(units), "\n") {
		if strings.HasPrefix(line, `monkeydo_unit_expected{scope="loke"`) {
			if !strings.HasSuffix(line, `...",unit`) && !strings.Contains(line, `reason="a long reason a long reason`) || !strings.HasSuffix(line, "} 0") || strings.Contains(line, `\"`) {
				t.Fatalf("%s", line)
			}
			if i := strings.Index(line, `reason="`); len(line[i+8:strings.LastIndex(line, `"`)]) > ReasonMax {
				t.Fatalf("the reason is longer than %d: %s", ReasonMax, line)
			}
			return
		}
	}
	t.Fatalf("the declared stop is not said:\n%s", Text(units))
}

func TestTheMetricsAreWrittenWholeOrNotAtAll(t *testing.T) {
	path := filepath.Join(t.TempDir(), "textfile", File)
	if err := Write(path, []Unit{{Scope: "root", Name: "a.service", Expected: true, Load: "loaded", State: "active"}}); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	if !strings.Contains(string(data), `monkeydo_unit_expected{scope="root",unit="a.service"} 1`) {
		t.Fatalf("%s", data)
	}
	if _, err := os.Stat(path + ".tmp"); err == nil {
		t.Fatal("a temporary file is left")
	}
}
