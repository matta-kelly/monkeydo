package containers

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/matta-kelly/monkeydo/engine"
	"github.com/matta-kelly/monkeydo/node"
)

// An app runs as a .kube (gaps): its run file names the pod it plays, and the pod holds the readiness gate.
const (
	appFile = "[Kube]\nYaml=shop.yaml\n"
	appDrop = "[Kube]\nUserNS=auto\nNetwork=data.network\nPublishPort=3070:3070\n"
	pin     = "shop  sha-1  ghcr.io/example/shop-quadlets  sha256:" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef" + "\n"
)

// appYaml is the pod shop.kube plays, at version v: gated, with restartPolicy Never.
func appYaml(v string) string { return gatedPod("shop", "ghcr.io/example/shop:"+v) }

// gatedPod is a pod of one container, image, that the readiness gate holds.
func gatedPod(name, image string) string {
	return "apiVersion: v1\nkind: Pod\nmetadata:\n  name: " + name + "\n  annotations:\n    io.containers.sdnotify: healthy\nspec:\n" +
		"  restartPolicy: Never\n  containers:\n    - name: " + name + "\n      image: " + image + "\n" +
		"      livenessProbe:\n        httpGet: { path: /, port: 8080 }\n"
}

// release puts an app's run files on the node, as the releases lane leaves them.
func (w *world) release(app, file, content string) {
	if _, err := os.Readlink(w.sd.n.Path(filepath.Join(releaseDir, app, "current"))); err != nil {
		_ = os.MkdirAll(w.sd.n.Path(filepath.Join(releaseDir, app, "sha-1")), 0o755)
		_ = os.Symlink("sha-1", w.sd.n.Path(filepath.Join(releaseDir, app, "current")))
	}
	_ = node.Write(w.sd.n, filepath.Join(releaseDir, app, "current", file), node.File{Data: []byte(content), Mode: 0o644})
}

// app is a node with one dazoo quadlet and the app shop: its release on the node, and its drop-in and pin in git.
func appWorld(t *testing.T) *world {
	w := newWorld(t)
	w.git("web.container", web)
	w.git("releases", pin)
	w.git("apps/shop/shop.kube.d/node.conf", appDrop)
	w.release("shop", "shop.kube", appFile)
	w.release("shop", "shop.yaml", appYaml("sha-1"))
	return w
}

func TestAnAppsRunFilesAndDropInsAreWrittenAndItsUnitRestarted(t *testing.T) {
	w := appWorld(t)
	res := w.tick()
	file, ok1 := w.onBox("shop.kube")
	drop, ok2 := w.onBox("shop.kube.d/node.conf")
	if !res.OK() || !ok1 || !ok2 || file != appFile || drop != appDrop {
		t.Fatalf("ok %v, file %v %q, drop-in %v %q; log:\n%s", res.OK(), ok1, file, ok2, drop, w.log.String())
	}
	if !w.sd.started["shop.service"] {
		t.Fatal("shop.service was not restarted")
	}
	n := 0
	for _, c := range w.sd.n.Calls() {
		if c == "systemctl restart shop.service" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("shop.service restarted %d times, not once", n)
	}
}

func TestASystemAppIsRefusedBeforeAnythingChanges(t *testing.T) {
	cases := map[string]func(w *world){
		"a kube with no drop-in":       func(w *world) { w.release("shop", "cart.kube", appFile) },
		"its own file sets UserNS":     func(w *world) { w.release("shop", "shop.kube", appFile+"UserNS=host\n") },
		"a drop-in not UserNS=auto":    func(w *world) { w.git("apps/shop/shop.kube.d/node.conf", "[Kube]\nUserNS=host\n") },
		"a drop-in for a missing file": func(w *world) { w.git("apps/shop/gone.kube.d/node.conf", appDrop) },
		"a name dazoo has too":         func(w *world) { w.git("shop.kube", appFile) },
		"its release gone, and its files here": func(w *world) {
			_ = os.RemoveAll(w.sd.n.Path(releaseDir))
			w.box("shop.kube.d/node.conf", appDrop)
			w.box("shop.kube", "")
		},
		"a stray file in its folder": func(w *world) { w.git("apps/shop/notes.txt", "x\n") },
	}
	for name, setup := range cases {
		w := appWorld(t)
		w.box("keep.container", "[Container]\nImage=keep\n")
		setup(w)
		res := w.tick()
		if _, ok := w.onBox("keep.container"); res.OK() || !ok {
			t.Fatalf("%s: ok %v, kept %v; log:\n%s", name, res.OK(), ok, w.log.String())
		}
		if run, _ := w.onBox("shop.kube"); run != "" {
			t.Fatalf("%s: the app was written", name)
		}
	}
}

func TestADropInThatBreaksItsUnitIsPutBack(t *testing.T) {
	w := appWorld(t)
	w.tick()
	w.sd.sickWhen = "PublishPort=9999"
	w.git("apps/shop/shop.kube.d/node.conf", strings.Replace(appDrop, "3070:3070", "9999:9999", 1))

	res := w.tick()

	if drop, _ := w.onBox("shop.kube.d/node.conf"); res.OK() || drop != appDrop {
		t.Fatalf("ok %v, drop-in %q; log:\n%s", res.OK(), drop, w.log.String())
	}
}

func TestANewReleaseRewritesAndRestartsTheAppsUnit(t *testing.T) {
	w := appWorld(t)
	w.tick()
	w.sd.started = map[string]bool{}
	// a new release moves the image in the YAML the .kube plays, which is a file of the .kube's unit
	w.release("shop", "shop.yaml", appYaml("sha-2"))

	res := w.tick()

	if file, _ := w.onBox("shop.yaml"); !res.OK() || !strings.Contains(file, "shop:sha-2") || !w.sd.started["shop.service"] {
		t.Fatalf("ok %v, yaml %q, restarted %v; log:\n%s", res.OK(), file, w.sd.started["shop.service"], w.log.String())
	}
	if w.sd.started["web.service"] {
		t.Fatal("a unit the release does not touch was restarted")
	}
}

func TestASecondTickWithAnAppChangesNothing(t *testing.T) {
	w := appWorld(t)
	w.tick()
	n := len(w.sd.n.Calls())
	res := w.tick()
	for _, c := range w.sd.n.Calls()[n:] {
		if strings.Contains(c, "restart") || strings.Contains(c, "daemon-reload") || strings.Contains(c, "disable") {
			t.Fatalf("a second tick changed something: %s", c)
		}
	}
	if !res.OK() || w.log.Len() != 0 {
		t.Fatalf("ok %v, log %q", res.OK(), w.log.String())
	}
}

func TestAnAppThatLeavesGitIsStoppedAndRemovedWithItsDropIns(t *testing.T) {
	w := appWorld(t)
	w.tick()
	_ = os.RemoveAll(filepath.Join(w.checkout, "nodes", "mutable", "n", "apps"))

	res := w.tick()

	_, f := w.onBox("shop.kube")
	_, err := os.Stat(w.sd.n.Path("/etc/containers/systemd/shop.kube.d"))
	d := err == nil
	if !res.OK() || f || d || !contains(w.sd.stopped, "shop.service") {
		t.Fatalf("ok %v, file %v, drop-in folder %v, stopped %v; log:\n%s", res.OK(), f, d, w.sd.stopped, w.log.String())
	}
}

func TestTheSystemsAppsAndAnAccountsAppRunInTheirOwnScopes(t *testing.T) {
	w := appWorld(t)
	// the same app, in an account's git: the system's tick must not see it, and an account's must see only its own
	w.git("users/assembly/apps/other/other.kube.d/node.conf", appDrop)
	w.release("other", "other.kube", appFile)
	w.git("releases", pin+"other  sha-1  ghcr.io/example/other-quadlets  sha256:"+strings.Repeat("0", 64)+"\n")

	res := w.tick()

	if file, ok := w.onBox("shop.kube"); !res.OK() || !ok || file != appFile {
		t.Fatalf("the system's own app: ok %v, %v %q; log:\n%s", res.OK(), ok, file, w.log.String())
	}
	if _, ok := w.onBox("other.kube"); ok {
		t.Fatal("an account's app went into the system's folder")
	}
}

func TestCheckAppsWantsAPinAndUserNSAuto(t *testing.T) {
	w := appWorld(t)
	src := engine.Source{Checkout: w.checkout, Node: "mutable/n"}
	if n, err := CheckApps(src); err != nil || n != 1 {
		t.Fatalf("a good app: %d, %v", n, err)
	}
	w.git("releases", "other  sha-1  ghcr.io/example/other-quadlets  sha256:"+strings.Repeat("0", 64)+"\n")
	if _, err := CheckApps(src); err == nil || !strings.Contains(err.Error(), "no pin") {
		t.Fatalf("an app with no pin: %v", err)
	}
	w.git("releases", pin)
	w.git("apps/shop/shop.kube.d/node.conf", "[Kube]\nNetwork=data.network\n")
	if _, err := CheckApps(src); err == nil || !strings.Contains(err.Error(), "UserNS=auto") {
		t.Fatalf("a drop-in without UserNS=auto: %v", err)
	}
}

const (
	kubeFile = "[Kube]\nYaml=shop.yaml\nConfigMap=shop.prod.yaml\n"
	kubeVals = "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: shop\ndata:\n  A: \"1\"\n"
)

// kubeWorld is appWorld with a ConfigMap: the app shop as a definition, its .kube and both YAML files on the node, and
// its drop-in and pin in git.
func kubeWorld(t *testing.T) *world {
	w := newWorld(t)
	w.git("web.container", web)
	w.git("releases", pin)
	w.git("apps/shop/shop.kube.d/node.conf", appDrop)
	w.release("shop", "shop.kube", kubeFile)
	w.release("shop", "shop.yaml", appYaml("sha-1"))
	w.release("shop", "shop.prod.yaml", kubeVals)
	return w
}

func TestAnAppsKubeAndItsYamlAreWrittenAndItsUnitRestarted(t *testing.T) {
	w := kubeWorld(t)
	res := w.tick()
	for file, want := range map[string]string{"shop.kube": kubeFile, "shop.yaml": appYaml("sha-1"), "shop.prod.yaml": kubeVals, "shop.kube.d/node.conf": appDrop} {
		if got, ok := w.onBox(file); !ok || got != want {
			t.Fatalf("%s: on the box %v, %q; ok %v; log:\n%s", file, ok, got, res.OK(), w.log.String())
		}
	}
	if !res.OK() || !w.sd.started["shop.service"] {
		t.Fatalf("ok %v, shop.service restarted %v; log:\n%s", res.OK(), w.sd.started["shop.service"], w.log.String())
	}
	for _, c := range w.sd.n.Calls() {
		if strings.Contains(c, "shop.prod.service") || strings.Contains(c, "shop.yaml") && strings.Contains(c, "systemctl") {
			t.Fatalf("a YAML is no unit of its own: %s", c)
		}
	}
}

func TestAFailedAppUnitNamesItsAppAndAnUnchangedAppsFilesNameNone(t *testing.T) {
	w := appWorld(t)
	w.tick()
	w.sd.sickWhen = "PublishPort=9999"
	w.git("apps/shop/shop.kube.d/node.conf", strings.Replace(appDrop, "3070:3070", "9999:9999", 1))
	w.git("web.container", web+"# changed\n")

	res := w.tick()

	named := map[string]string{}
	for _, a := range res.Applied {
		if a.Lane == "containers" {
			named[filepath.Base(a.Thing)] = a.App + "@" + a.Version
		}
	}
	if named["shop.kube"] != "shop@sha-1" || named["web.container"] != "@" {
		t.Fatalf("each change's app: %v", named)
	}
	var shop []engine.Event
	for _, e := range res.Events(engine.TickFacts{Node: "n", Commit: strings.Repeat("a", 40), Start: time.Now(), End: time.Now()}) {
		if e.App != "" {
			shop = append(shop, e)
		}
	}
	if len(shop) != 1 || shop[0].App != "shop" || shop[0].Version != "sha-1" || shop[0].Verdict != "fail" || !strings.HasSuffix(shop[0].FailedCheck, "shop.kube") {
		t.Fatalf("the app's line: %+v", shop)
	}
}
