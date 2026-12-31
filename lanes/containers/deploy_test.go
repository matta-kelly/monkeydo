package containers_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/matta-kelly/monkeydo/engine"
	"github.com/matta-kelly/monkeydo/lanes/containers"
	"github.com/matta-kelly/monkeydo/lanes/releases"
	"github.com/matta-kelly/monkeydo/node"
	"github.com/matta-kelly/monkeydo/units"
)

// The promise: when the record says an app is deployed at a version, the app runs it. These tests take whole ticks, the
// releases lane and the containers lane on one node, with releases that are really fetched, and compare what the record
// says with what each unit was last started on.

type box struct {
	t        *testing.T
	n        *node.Fake
	checkout string
	rec      *engine.Record
	blobs    string
	held     map[string]string // the releases tick.json lists
	log      bytes.Buffer

	mu       sync.Mutex
	sick     string            // a unit that does not start on this image
	runs     map[string]string // unit -> the image it was last started on: what really runs
	evs      []engine.Event    // the lines of the tick
	starting int               // the restarts under way, and the most there were at once
	most     int
	takes    time.Duration // how long a restart takes

	// systemd ends the tick at the restart of kill: files written, nothing restarted. When killAfter is set, that is once
	// the tick has said that app
	kill, killAfter string
	ended           chan struct{}
}

func (b *box) do(line string, _ []byte) (string, error, bool) {
	for _, verb := range []string{"systemctl restart ", "systemctl start "} {
		if unit, ok := strings.CutPrefix(line, verb); ok {
			return b.restart(strings.TrimSuffix(unit, ".service"))
		}
	}
	switch {
	case strings.Contains(line, "is-failed"):
		return "", os.ErrInvalid, true
	case strings.Contains(line, "is-active"):
		return "active", nil, true
	case strings.Contains(line, "NRestarts"):
		return "0", nil, true
	}
	return "", nil, true
}

func (b *box) restart(app string) (string, error, bool) {
	b.mu.Lock()
	if b.kill == app {
		b.kill = ""
		for b.killAfter != "" && passes(b.evs)[b.killAfter] == "" {
			b.mu.Unlock()
			time.Sleep(time.Millisecond)
			b.mu.Lock()
		}
		b.mu.Unlock()
		close(b.ended)
		select {} // the process is gone: nothing after this runs
	}
	b.starting++
	b.most = max(b.most, b.starting)
	b.mu.Unlock()
	time.Sleep(b.takes)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.starting--
	// what runs is the image of the pod the app's .kube plays
	data, _ := os.ReadFile(b.n.Path("/etc/containers/systemd/" + app + ".yaml"))
	img, _, _ := strings.Cut(string(data[bytes.Index(data, []byte("image: "))+7:]), "\n")
	if b.sick != "" && strings.HasSuffix(img, b.sick) {
		b.runs[app] = "nothing"
		return "", os.ErrInvalid, true
	}
	b.runs[app] = img
	return "", nil, true
}

func newBox(t *testing.T) *box {
	rec, _ := engine.LoadRecord(filepath.Join(t.TempDir(), "record.json"))
	b := &box{t: t, n: &node.Fake{Root: t.TempDir()}, checkout: t.TempDir(), rec: rec, blobs: t.TempDir(), runs: map[string]string{}}
	b.n.Do = b.do
	gen := b.n.Path("/usr/libexec/podman/quadlet")
	_ = os.MkdirAll(filepath.Dir(gen), 0o755)
	_ = os.WriteFile(gen, []byte("#!/bin/true\n"), 0o755)
	return b
}

func (b *box) git(rel, s string) {
	p := filepath.Join(b.checkout, "nodes/mutable/n", rel)
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	_ = os.WriteFile(p, []byte(s), 0o644)
}

// blob keeps data in the store of fetched releases, and is its digest.
func (b *box) blob(data string) string {
	sum := fmt.Sprintf("%x", sha256.Sum256([]byte(data)))
	dir := filepath.Join(b.blobs, "blobs/sha256")
	_ = os.MkdirAll(dir, 0o755)
	_ = os.WriteFile(filepath.Join(dir, sum), []byte(data), 0o644)
	return "sha256:" + sum
}

// publish gives the pin line of version v of app, whose artifact holds files, by name.
func (b *box) publish(app, v string, files map[string]string) string {
	var layers []string
	for name, data := range files {
		layers = append(layers, fmt.Sprintf(`{"digest":%q,"annotations":{"org.opencontainers.image.title":%q}}`, b.blob(data), name))
	}
	slices.Sort(layers)
	return app + " " + v + " ghcr.io/x/" + app + "-quadlets " + b.blob(`{"schemaVersion":2,"layers":[`+strings.Join(layers, ",")+`]}`) + "\n"
}

const dropIn = "[Kube]\nUserNS=auto\n"

func image(app, v string) string { return "[Container]\nImage=ghcr.io/x/" + app + ":" + v + "\n" }

// kube is the run files of unit at version v, as an app ships them: its .kube, and the pod it plays, which the readiness
// gate holds. more are other files of the same release.
func kube(unit, v string, more map[string]string) map[string]string {
	files := map[string]string{
		unit + ".kube": "[Kube]\nYaml=" + unit + ".yaml\n",
		unit + ".yaml": "apiVersion: v1\nkind: Pod\nmetadata:\n  name: " + unit + "\n  annotations:\n    io.containers.sdnotify: healthy\nspec:\n" +
			"  restartPolicy: Never\n  containers:\n    - name: " + unit + "\n      image: ghcr.io/x/" + unit + ":" + v + "\n" +
			"      livenessProbe:\n        httpGet: { path: /, port: 8080 }\n",
	}
	for name, data := range more {
		files[name] = data
	}
	return files
}

// pin publishes version v of each app, one .kube each, and lands its pin in git.
func (b *box) pin(v string, apps ...string) {
	for _, a := range apps {
		b.git("releases/"+a, b.publish(a, v, kube(a, v, nil)))
		b.git("apps/"+a+"/"+a+".kube.d/node.conf", dropIn)
	}
}

// pinPair is pin for the app shop of two units, shop-api and shop-web.
func (b *box) pinPair(v string) {
	b.git("releases/shop", b.publish("shop", v, kube("shop-api", v, kube("shop-web", v, nil))))
	for _, u := range []string{"shop-api", "shop-web"} {
		b.git("apps/shop/"+u+".kube.d/node.conf", dropIn)
	}
}

// tick runs one tick and gives its lines, as they were written: those of a tick that is ended are the ones before its end.
func (b *box) tick(budget time.Duration) []engine.Event {
	b.log.Reset()
	b.evs, b.ended = nil, make(chan struct{})
	src := engine.Source{Checkout: b.checkout, Node: "mutable/n"}
	facts := engine.TickFacts{Node: "n", Commit: strings.Repeat("a", 40), Start: time.Now(), LogRef: "n:/x"}
	done := make(chan engine.Result, 1)
	go func() {
		done <- engine.Run(context.Background(), src, []engine.Lane{
			releases.Lane{Node: b.n, Blobs: b.blobs, Apps: containers.AppReleases(src)},
			containers.Lane{Node: b.n, Window: units.Window{For: 2, Step: 1}, Budget: &containers.Budget{Deadline: time.Now().Add(budget)}},
		}, b.rec, &b.log, func(a engine.Applied) {
			if e, ok := facts.App(a); ok {
				b.mu.Lock()
				b.evs = append(b.evs, e)
				b.mu.Unlock()
			}
		})
	}()
	select {
	case <-b.ended:
		return b.evs
	case res := <-done:
		b.held = map[string]string{}
		for _, r := range res.Releases {
			b.held[r.App] = r.Build
		}
		facts.End = time.Now()
		return append(b.evs, res.Total(facts))
	}
}

func (b *box) current(app string) string {
	v, _ := os.Readlink(b.n.Path("/usr/local/lib/" + app + "/current"))
	return v
}

func (b *box) versions(app string) []string {
	entries, _ := os.ReadDir(b.n.Path("/usr/local/lib/" + app))
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			out = append(out, e.Name())
		}
	}
	return out
}

// passes are the versions the tick's lines say are deployed.
func passes(evs []engine.Event) map[string]string {
	out := map[string]string{}
	for _, e := range evs {
		if e.Step == "release" && e.Verdict == engine.Pass {
			out[e.App] = e.Version
		}
	}
	return out
}

// honest fails the test for a line that says an app is deployed at a version it does not run.
func (b *box) honest(evs []engine.Event) {
	b.t.Helper()
	for app, v := range passes(evs) {
		if !strings.HasSuffix(b.runs[app], ":"+v) {
			b.t.Errorf("the record says %s %s is deployed, and the node runs %q\n%s", app, v, b.runs[app], b.log.String())
		}
	}
}

func TestAnAppLeftForTheNextTickIsDeployedByTheTickThatStartsIt(t *testing.T) {
	b := newBox(t)
	b.pin("294", "odoo", "sales")
	b.honest(b.tick(time.Hour))
	b.pin("295", "odoo", "sales")

	evs := b.tick(5 * time.Second)
	b.honest(evs)
	if p := passes(evs); p["odoo"] != "295" || p["sales"] != "" {
		t.Errorf("the short tick says %v", p)
	}
	if b.held["sales"] != "294" {
		t.Errorf("tick.json says the node holds sales %s, and 294 runs", b.held["sales"])
	}
	evs = b.tick(time.Hour)
	b.honest(evs)
	if p := passes(evs); p["sales"] != "295" {
		t.Errorf("the tick that started sales 295 says %v", p)
	}
	if p := passes(b.tick(time.Hour)); len(p) != 0 {
		t.Errorf("a tick with nothing to do says %v", p)
	}
}

func TestAFailThenAPassAndANewerVersionWhileOneWaits(t *testing.T) {
	b := newBox(t)
	b.pin("294", "odoo", "sales")
	b.tick(time.Hour)
	b.sick = ":295"
	b.pin("295", "sales")
	evs := b.tick(time.Hour)
	b.honest(evs)
	if evs[0].Verdict != engine.Fail || evs[0].App != "sales" || evs[0].Version != "295" {
		t.Errorf("%+v", evs[0])
	}
	b.sick = "" // the outside cause is gone: the next tick's try holds
	if p := passes(b.tick(time.Hour)); p["sales"] != "295" {
		t.Errorf("the try that held says %v", p)
	}
	b.pin("296", "odoo", "sales")
	b.honest(b.tick(5 * time.Second)) // sales waits at 296
	b.pin("297", "sales")
	evs = b.tick(time.Hour)
	b.honest(evs)
	if p := passes(evs); p["sales"] != "297" {
		t.Errorf("sales went to 297 and the record says %v", p)
	}
}

func TestATickEndedBetweenItsWriteAndItsRestartIsNoPassUntilTheUnitRestarts(t *testing.T) {
	b := newBox(t)
	b.pin("294", "odoo", "sales")
	b.tick(time.Hour)
	b.pin("295", "sales")
	b.kill = "sales"
	b.tick(time.Hour) // the file is 295's, and 294 runs
	evs := b.tick(time.Hour)
	b.honest(evs)
	if p := passes(evs); p["sales"] != "295" {
		t.Errorf("the record says %v and the node runs %s", p, b.runs["sales"])
	}
}

func TestALaneThatRefusesDeploysNothing(t *testing.T) {
	b := newBox(t)
	b.pin("294", "odoo", "sales")
	b.tick(time.Hour)
	b.pin("295", "sales")
	b.git("apps/odoo/gone.kube.d/node.conf", dropIn)
	b.honest(b.tick(time.Hour))
}

func TestATickEndedAtItsRestartOfABadVersionIsPutBackByTheNextTick(t *testing.T) {
	b := newBox(t)
	b.pin("294", "odoo", "sales")
	b.tick(time.Hour)
	b.pin("295", "sales")
	b.kill = "sales"
	b.tick(time.Hour)
	b.sick = ":295"
	evs := b.tick(time.Hour)
	b.honest(evs)
	cur := b.current("sales")
	data, _ := os.ReadFile(b.n.Path("/etc/containers/systemd/sales.yaml"))
	if evs[0].Verdict != engine.Fail || cur != "294" || !strings.Contains(string(data), ":294") || !strings.HasSuffix(b.runs["sales"], ":294") {
		t.Errorf("%+v\ncurrent %s, file %s, runs %s", evs[0], cur, data, b.runs["sales"])
	}
}

func TestATickThatLeftWorkIsNoDeployOfItsCommit(t *testing.T) {
	b := newBox(t)
	b.pin("294", "odoo", "sales")
	evs := b.tick(5 * time.Second)
	if total := evs[len(evs)-1]; total.Event == "deployed" {
		t.Errorf("the total says the node is at the commit: %+v", total)
	}
	evs = b.tick(time.Hour)
	if total := evs[len(evs)-1]; total.Event != "deployed" {
		t.Errorf("the total of the tick that finished: %+v", total)
	}
}

func TestAnAppOfTwoUnitsIsDeployedWholeOrNotAtAll(t *testing.T) {
	b := newBox(t)
	b.pinPair("1")
	if p := passes(b.tick(time.Hour)); p["shop"] != "1" {
		t.Fatalf("the first deploy says %v", p)
	}
	b.pinPair("2")
	b.sick = "shop-web:2"
	evs := b.tick(time.Hour)
	if len(evs) != 2 || evs[0].Verdict != engine.Fail || evs[0].App != "shop" || evs[0].Version != "2" {
		t.Errorf("one unit of two did not start, and the record says %+v", evs)
	}
	if b.current("shop") != "1" || !strings.HasSuffix(b.runs["shop-api"], ":1") || !strings.HasSuffix(b.runs["shop-web"], ":1") {
		t.Errorf("current %s, runs %v", b.current("shop"), b.runs)
	}
	b.sick = ""
	if p := passes(b.tick(time.Hour)); p["shop"] != "2" || !strings.HasSuffix(b.runs["shop-api"], ":2") || !strings.HasSuffix(b.runs["shop-web"], ":2") {
		t.Errorf("the record says %v, and the units run %v", p, b.runs)
	}
}

func TestAnAppStoppedOnPurposeIsDeployedWhenTheStopEnds(t *testing.T) {
	b := newBox(t)
	b.pin("294", "sales")
	b.tick(time.Hour)
	b.git("units", "stop sales.service the host is being moved\n")
	b.pin("295", "sales")
	for range 2 {
		if evs := b.tick(time.Hour); len(passes(evs)) != 0 || b.current("sales") != "294" {
			t.Errorf("sales is stopped, and the record says %v, current %s", passes(evs), b.current("sales"))
		}
	}
	b.git("units", "")
	evs := b.tick(time.Hour)
	b.honest(evs)
	if p := passes(evs); p["sales"] != "295" {
		t.Errorf("the stop ended, and the record says %v", p)
	}
}

func TestADeployThatHeldIsSaidThoughItsTickIsEndedLater(t *testing.T) {
	b := newBox(t)
	b.pin("294", "odoo", "sales")
	b.tick(time.Hour)
	b.pin("295", "odoo", "sales")
	b.kill, b.killAfter = "sales", "odoo"
	evs := b.tick(time.Hour)
	b.honest(evs)
	if p := passes(evs); p["odoo"] != "295" || p["sales"] != "" {
		t.Errorf("the ended tick says %v", p)
	}
	evs = b.tick(time.Hour)
	b.honest(evs)
	if p := passes(evs); p["sales"] != "295" || p["odoo"] != "" {
		t.Errorf("the next tick says %v", p)
	}
}

// suite is the apps of one release, as landl-ai-kit's.
var suite = []string{"artifacts", "ecom", "gateway", "odoo", "product", "sales", "warehouse"}

func TestTheAppsOfOneReleaseAreRestartedTogetherInOneTick(t *testing.T) {
	b := newBox(t)
	b.pin("335", suite...)
	b.tick(time.Hour)
	b.pin("337", suite...)
	b.takes, b.most = time.Second, 0

	// the tick has time for one restart after another only until the first ends: each gated pod may need 1m48s (its
	// probe, of Kubernetes's defaults, fails in 33 seconds, then the margin and the settle window)
	evs := b.tick(108*time.Second + 900*time.Millisecond)

	b.honest(evs)
	if p := passes(evs); len(p) != len(suite) {
		t.Errorf("the tick deployed %v; log:\n%s", p, b.log.String())
	}
	if b.most != len(suite) {
		t.Errorf("%d restarts at once, want %d", b.most, len(suite))
	}
}

func TestAnAppThatCannotServeIsPutBackAloneWhenItsReleaseIsRestartedTogether(t *testing.T) {
	b := newBox(t)
	b.pin("335", suite...)
	b.tick(time.Hour)
	b.pin("337", suite...)
	b.takes, b.sick = 10*time.Millisecond, "ecom:337"

	evs := b.tick(time.Hour)

	b.honest(evs)
	for _, app := range suite {
		want := "337"
		if app == "ecom" {
			want = "335"
		}
		if b.current(app) != want || !strings.HasSuffix(b.runs[app], ":"+want) {
			t.Errorf("%s: current %s, runs %s, want %s", app, b.current(app), b.runs[app], want)
		}
	}
	for _, e := range evs {
		if e.App != "" && (e.Verdict == engine.Pass) == (e.App == "ecom") {
			t.Errorf("%s: %s %s", e.App, e.Verdict, e.Reason)
		}
	}
}

func TestAReleaseThatDoesNotFetchHoldsBackItsOwnAppOnly(t *testing.T) {
	b := newBox(t)
	b.pin("294", "odoo", "sales")
	b.tick(time.Hour)
	b.pin("295", "odoo", "sales", "fresh")
	for _, a := range []string{"odoo", "fresh"} { // one that runs, and one that never ran here
		b.git("releases/"+a, a+" 295 ghcr.io/x/"+a+"-quadlets sha256:"+strings.Repeat("0", 64)+"\n")
	}
	evs := b.tick(time.Hour)
	b.honest(evs)
	if p := passes(evs); p["sales"] != "295" || len(p) != 1 {
		t.Errorf("the record says %v; log:\n%s", p, b.log.String())
	}
	failed := map[string]string{}
	for _, e := range evs[:len(evs)-1] {
		if e.Verdict != engine.Pass {
			failed[e.App] = e.Verdict
		}
	}
	if failed["odoo"] != engine.Error || failed["fresh"] != engine.Error || !strings.HasSuffix(b.runs["odoo"], ":294") {
		t.Errorf("failed %v, runs %v", failed, b.runs)
	}
	b.pin("295", "odoo", "fresh")
	if p := passes(b.tick(time.Hour)); p["odoo"] != "295" || p["fresh"] != "295" {
		t.Errorf("both fetch now, and the record says %v", p)
	}
}

func TestAnAppThatNeedsMoreThanATickHasIsFirstInTheNextOne(t *testing.T) {
	b := newBox(t)
	b.pin("1", "odoo")
	b.pinPair("1") // two units: 40 seconds and more, in a tick of 5
	evs := b.tick(5 * time.Second)
	if p := passes(evs); p["odoo"] != "1" || p["shop"] != "" || !strings.Contains(evs[len(evs)-1].Reason, "left for the next tick") {
		t.Errorf("the first tick says %+v", evs)
	}
	if p := passes(b.tick(5 * time.Second)); p["shop"] != "1" {
		t.Errorf("the second tick says %v", p)
	}
}

func TestACurrentThatCannotMovePutsTheAppBack(t *testing.T) {
	b := newBox(t)
	b.pin("294", "sales")
	b.tick(time.Hour)
	b.pin("295", "sales")
	// the new link cannot be made: a folder is where it is made first
	block := b.n.Path("/usr/local/lib/sales/.current.new/x")
	_ = os.MkdirAll(block, 0o755)
	evs := b.tick(time.Hour)
	b.honest(evs)
	if evs[0].Verdict != engine.Fail || b.current("sales") != "294" || !strings.HasSuffix(b.runs["sales"], ":294") {
		t.Errorf("%+v\ncurrent %s, runs %s", evs[0], b.current("sales"), b.runs["sales"])
	}
	_ = os.RemoveAll(filepath.Dir(block))
	if p := passes(b.tick(time.Hour)); p["sales"] != "295" {
		t.Errorf("the record says %v", p)
	}
}

func TestAVersionTheAppNeverTookGoes(t *testing.T) {
	b := newBox(t)
	b.pin("294", "odoo", "sales")
	b.tick(time.Hour)
	b.pin("295", "odoo", "sales")
	b.tick(5 * time.Second) // sales waits at 295
	b.pin("294", "sales")   // and git takes it back
	b.tick(time.Hour)
	b.pin("296", "sales")
	b.tick(time.Hour)
	if v := b.versions("sales"); !slices.Equal(v, []string{"294", "296"}) {
		t.Errorf("the node keeps %v, and the app ran 294 and 296", v)
	}
	b.pin("297", "sales")
	b.tick(time.Hour)
	if v := b.versions("sales"); !slices.Equal(v, []string{"296", "297"}) {
		t.Errorf("the node keeps %v, not the current version and the one before it", v)
	}
}

func TestAVersionThatMovesNoFileIsDeployedWithNoRestart(t *testing.T) {
	b := newBox(t)
	b.pin("294", "sales")
	b.tick(time.Hour)
	b.git("releases/sales", b.publish("sales", "295", kube("sales", "294", map[string]string{"NOTES": "a change of words"})))
	b.runs = map[string]string{}
	if p := passes(b.tick(time.Hour)); p["sales"] != "295" || b.current("sales") != "295" || len(b.runs) != 0 {
		t.Errorf("the record says %v, current %s, restarted %v", p, b.current("sales"), b.runs)
	}
}

func TestAnAppOfJobsAloneIsAtItsVersionWhenItsFilesAre(t *testing.T) {
	b := newBox(t)
	// a job is the one app run file that may be a .container: its timer starts it, so it has no service to probe
	job := func(v string) string { return image("load", v) + "[Service]\nType=oneshot\n" }
	b.git("releases/load", b.publish("load", "1", map[string]string{"load.container": job("1")}))
	b.git("apps/load/load.container.d/node.conf", "[Container]\nUserNS=auto\n")
	evs := b.tick(time.Hour)
	if p := passes(evs); p["load"] != "1" || b.current("load") != "1" || b.runs["load"] != "" {
		t.Errorf("the record says %v, current %s, started on %q", p, b.current("load"), b.runs["load"])
	}
	if evs := b.tick(time.Hour); len(evs) != 1 {
		t.Errorf("a tick with nothing to do says %+v", evs)
	}
}

func TestAUnitANewVersionDropsLeavesWithItAndComesBackWithTheApp(t *testing.T) {
	b := newBox(t)
	b.pin("1", "odoo")
	b.pinPair("1")
	b.tick(time.Hour)
	there := func() bool {
		_, err := os.Stat(b.n.Path("/etc/containers/systemd/shop-web.kube"))
		return err == nil
	}
	// version 2 has no shop-web
	b.git("releases/shop", b.publish("shop", "2", kube("shop-api", "2", nil)))
	_ = os.RemoveAll(filepath.Join(b.checkout, "nodes/mutable/n/apps/shop/shop-web.kube.d"))
	b.pin("2", "odoo")

	b.tick(5 * time.Second)
	if b.current("shop") != "1" || !there() {
		t.Errorf("shop is left for the next tick at version 1, and its shop-web is there: %v", there())
	}
	b.sick = "shop-api:2"
	b.runs["shop-web"] = ""
	if evs := b.tick(time.Hour); evs[0].Verdict != engine.Fail || b.current("shop") != "1" || !there() || b.runs["shop-web"] != "ghcr.io/x/shop-web:1" {
		t.Errorf("shop is put back to 1: there %v, runs %v, %+v", there(), b.runs, evs)
	}
	b.sick = ""
	if p := passes(b.tick(time.Hour)); p["shop"] != "2" || there() {
		t.Errorf("the record says %v, and shop-web is there: %v", p, there())
	}
}
