package containers

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/matta-kelly/monkeydo/engine"
)

func TestAProbeThatFailsAfterTheTickCanWaitIsSaidByAppAndFailTime(t *testing.T) {
	owners := map[string]engine.AppRef{"app.kube": {App: "hearsay-bay"}}
	// hearsay-bay: 1930s to fail, and a tick of 300s less 90s is 210s
	lines, err := gaps(render(bayYaml, nil), owners, 300*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(lines, "\n")
	if !strings.Contains(got, "hearsay-bay: its probe takes 1930s to fail (initialDelaySeconds + failureThreshold x (periodSeconds + timeoutSeconds)), longer than the tick can wait, 210s (dazoo-sync.service TimeoutStartSec=300s, less 90s); a deploy that cannot serve ends the tick, not the probe") {
		t.Fatalf("lines %q, err %v", lines, err)
	}
	// sysmantic fails in 48s: inside the tick
	if lines, _ := gaps(render(sysmanticYaml, nil), nil, 300*time.Second); len(lines) != 0 {
		t.Fatalf("sysmantic: %q", lines)
	}
	// at the edge: 210s holds, 211s does not
	edge := func(timeout int) []string {
		y := strings.NewReplacer("initialDelaySeconds: 10\n        periodSeconds: 30\n        timeoutSeconds: 610", "initialDelaySeconds: 0\n        periodSeconds: 60\n        timeoutSeconds: "+itoa(timeout)).Replace(bayYaml)
		l, _ := gaps(render(y, nil), nil, 300*time.Second)
		return l
	}
	// 3 x (60 + 10) = 210s
	if l := edge(10); len(l) != 0 {
		t.Fatalf("210s: %q", l)
	}
	if l := edge(11); len(l) != 1 {
		t.Fatalf("213s: %q", l)
	}
	// no limit says nothing
	if lines, _ := gaps(render(bayYaml, nil), nil, 0); len(lines) != 0 {
		t.Fatalf("no limit: %q", lines)
	}
}

func TestAnAppWhoseProbesTogetherOutlastTheTickIsSaid(t *testing.T) {
	want := render(sysmanticYaml, nil)
	// the same app with a second unit: each fails in 48s, inside a tick of 180s less 90s, and the two in 96s, outside it
	want["web.kube"], want["web.yaml"] = []byte(strings.ReplaceAll(string(want["app.kube"]), "app.yaml", "web.yaml")), want["app.yaml"]
	owners := map[string]engine.AppRef{"app.kube": {App: "shop"}, "web.kube": {App: "shop"}}
	lines, err := gaps(want, owners, 180*time.Second)
	if err != nil || len(lines) != 1 || !strings.Contains(lines[0], "shop: its first 2 units start in one change, and their probes together take 96s") {
		t.Fatalf("lines %q, err %v", lines, err)
	}
	if lines, _ := gaps(want, owners, 300*time.Second); len(lines) != 0 {
		t.Fatalf("inside the tick: %q", lines)
	}
}

func itoa(n int) string { return fmt.Sprint(n) }

func TestTheTickLimitIsReadFromTheCheckoutsUnit(t *testing.T) {
	src := engine.Source{Checkout: t.TempDir(), Node: "mutable/n"}
	if got := tickLimit(src); got != defaultTick {
		t.Fatalf("no file: %s", got)
	}
	unit := filepath.Join(src.Checkout, tickUnit)
	_ = os.MkdirAll(filepath.Dir(unit), 0o755)
	_ = os.WriteFile(unit, []byte("[Service]\nType=oneshot\n# a hung fetch\nTimeoutStartSec=10min\nExecStart=x\n"), 0o644)
	if got := tickLimit(src); got != 10*time.Minute {
		t.Fatalf("unit: %s", got)
	}
	_ = os.WriteFile(unit, []byte("[Service]\nType=oneshot\n"), 0o644)
	if got := tickLimit(src); got != 0 {
		t.Fatalf("a unit with no limit: %s", got)
	}
}

func TestTheDownloadsHaveAThirdOfTheTickAndEndByTwoThirds(t *testing.T) {
	start := time.Now()
	src := engine.Source{Checkout: t.TempDir(), Node: "mutable/n"} // no unit file: 300 seconds
	if got := Downloads(src, start); got.Total != 100*time.Second || !got.By.Equal(start.Add(200*time.Second)) {
		t.Fatalf("%+v", got)
	}
}
