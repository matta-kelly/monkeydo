package containers

import (
	"strings"
	"testing"
	"time"

	"github.com/matta-kelly/monkeydo/engine"
)

func (w *world) restarts(unit string) int {
	n := 0
	for _, c := range w.sd.n.Calls() {
		if c == "systemctl restart "+unit {
			n++
		}
	}
	return n
}

func TestAUnitIsRestartedOnceWhateverMovedForIt(t *testing.T) {
	w := kubeWorld(t)
	if res := w.tick(); !res.OK() {
		t.Fatalf("first tick: %s", w.log.String())
	}
	// the kube file stays; a drop-in of the node's and the YAML it plays move together, as when the lane writes its
	// readiness drop-in and a new release comes in one tick
	w.git("apps/shop/shop.kube.d/node.conf", appDrop+"PublishPort=3071:3071\n")
	w.release("shop", "shop.yaml", appYaml("sha-3"))
	before := w.restarts("shop.service")

	res := w.tick()

	if !res.OK() || w.restarts("shop.service")-before != 1 {
		t.Fatalf("ok %v, %d restarts of shop.service, want one; log:\n%s", res.OK(), w.restarts("shop.service")-before, w.log.String())
	}
	drop, _ := w.onBox("shop.kube.d/node.conf")
	yaml, _ := w.onBox("shop.yaml")
	if !strings.Contains(drop, "3071") || !strings.Contains(yaml, "shop:sha-3") {
		t.Fatalf("not all written: %q %q", drop, yaml)
	}

	// and when the kube file moves too: still one
	w.release("shop", "shop.kube", kubeFile+"# moved\n")
	w.git("apps/shop/shop.kube.d/node.conf", appDrop+"PublishPort=3072:3072\n")
	w.release("shop", "shop.yaml", appYaml("sha-4"))
	before = w.restarts("shop.service")
	if res := w.tick(); !res.OK() || w.restarts("shop.service")-before != 1 {
		t.Fatalf("ok %v, %d restarts", res.OK(), w.restarts("shop.service")-before)
	}
}

func TestAUnitThatDoesNotSettleHasAllItsFilesPutBackAndIsOneFailure(t *testing.T) {
	w := appWorld(t)
	w.tick()
	w.sd.sickWhen = "PublishPort=9999"
	w.git("apps/shop/shop.kube.d/node.conf", strings.Replace(appDrop, "3070:3070", "9999:9999", 1))
	w.release("shop", "shop.kube", appFile+"ConfigMap=shop.prod.yaml\n")
	before := w.restarts("shop.service")

	res := w.tick()

	f := res.Failed["containers"]
	file, _ := w.onBox("shop.kube")
	drop, _ := w.onBox("shop.kube.d/node.conf")
	if len(f) != 1 || f[0].Step != "healthy" || !strings.HasSuffix(f[0].Thing, "shop.kube") || file != appFile || drop != appDrop {
		t.Fatalf("failed %+v, file %q, drop-in %q", f, file, drop)
	}
	// the restart that failed, and the one on the files put back
	if got := w.restarts("shop.service") - before; got != 2 {
		t.Fatalf("%d restarts, want 2", got)
	}
}

func TestAUnitTheTickHasNoTimeForIsLeftForTheNextTickWithItsFilesAndTheTotalSaysSo(t *testing.T) {
	w := newWorld(t)
	for _, u := range []string{"a", "b", "c"} {
		w.git(u+".container", "[Container]\nImage="+u+":1\n")
	}
	// the tick has 5 seconds, and a unit may need 20: the first runs, the others wait
	budget := &Budget{Deadline: time.Now().Add(5 * time.Second)}

	res := w.tickWith(Lane{Budget: budget})

	if !res.OK() || len(res.Left) != 2 {
		t.Fatalf("ok %v, left %+v; log:\n%s", res.OK(), res.Left, w.log.String())
	}
	if _, ok := w.onBox("a.container"); !ok {
		t.Fatal("the first unit was not deployed")
	}
	for _, left := range res.Left {
		u := strings.TrimSuffix(left.Thing[strings.LastIndex(left.Thing, "/")+1:], ".container")
		if _, ok := w.onBox(u + ".container"); ok || w.sd.started[u+".service"] || !strings.Contains(left.Why, "the tick has") {
			t.Fatalf("%s: written %v, started %v, why %q", u, ok, w.sd.started[u+".service"], left.Why)
		}
	}
	if !strings.Contains(w.log.String(), "left for the next tick") {
		t.Fatalf("the log does not say so:\n%s", w.log.String())
	}
	ev := res.Events(engine.TickFacts{Node: "n", Start: time.Now(), End: time.Now()})
	total := ev[len(ev)-1]
	if total.Event != "operation" || total.Verdict != engine.Pass || total.FailedCheck != "" || !strings.HasPrefix(total.Reason, "2 changes left for the next tick") ||
		!strings.Contains(total.Reason, "b.container") || !strings.Contains(total.Reason, "c.container") {
		t.Fatalf("the total: %+v", total)
	}
	tick := res.Tick(time.Now(), "v", "r")
	if len(tick.Left) != 2 || !tick.OK {
		t.Fatalf("the tick's status: %+v", tick)
	}

	// the next tick, with time, deploys the rest, and says nothing of it
	res = w.tickWith(Lane{Budget: &Budget{Deadline: time.Now().Add(time.Hour)}})
	for _, u := range []string{"b", "c"} {
		if _, ok := w.onBox(u + ".container"); !ok || !w.sd.started[u+".service"] {
			t.Fatalf("%s was not deployed by the next tick", u)
		}
	}
	if !res.OK() || len(res.Left) != 0 {
		t.Fatalf("ok %v, left %+v", res.OK(), res.Left)
	}
	// no budget at all is no limit
	w.git("d.container", "[Container]\nImage=d:1\n")
	w.git("e.container", "[Container]\nImage=e:1\n")
	if res := w.tickWith(Lane{}); !res.OK() || len(res.Left) != 0 {
		t.Fatalf("no budget: %+v", res.Left)
	}
}

func TestTheFirstUnitOfATickAlwaysRunsAndANoLimitBudgetNeverLeavesOne(t *testing.T) {
	b := &Budget{Deadline: time.Now().Add(-time.Minute)}
	if ok, _ := b.Take(time.Hour); !ok {
		t.Fatal("the first unit was left, and a unit that alone needs more than the tick would never deploy")
	}
	if ok, _ := b.Take(time.Second); ok {
		t.Fatal("a second unit ran after the deadline")
	}
	if ok, _ := (&Budget{}).Take(time.Hour); !ok {
		t.Fatal("no limit left a unit")
	}
	if ok, _ := (*Budget)(nil).Take(time.Hour); !ok {
		t.Fatal("no budget left a unit")
	}
}

func TestASlowAppThatIsPutBackIsGivenItsTimeToComeUp(t *testing.T) {
	w := gatedWorld(t, sysmanticYaml)
	w.tickWith(Lane{})
	// a start takes 70 seconds, within the app's own 78
	w.sd.n.Takes = map[string]time.Duration{"systemctl restart shop.service": 70 * time.Second}
	w.sd.unit = "SourcePath=/etc/containers/systemd/shop.kube\nTimeoutStartUSec=1min 18s"
	w.release("shop", "shop.yaml", strings.Replace(sysmanticYaml, "sst:1", "sst:2", 1))
	if res := w.tickWith(Lane{}); !res.OK() {
		t.Fatalf("a slow start within its time: %+v", res.Failed)
	}

	w.sd.restartErr = map[string]bool{"shop.service": true}
	w.release("shop", "shop.yaml", strings.Replace(sysmanticYaml, "sst:1", "sst:3", 1))
	res := w.tickWith(Lane{})

	if f := res.Failed["containers"]; len(f) != 1 || f[0].Step != "healthy" || strings.Contains(w.log.String(), "COULD NOT ROLL BACK") {
		t.Fatalf("%+v; log:\n%s", f, w.log.String())
	}
}
