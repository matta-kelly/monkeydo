package containers

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/matta-kelly/monkeydo/engine"
	"github.com/matta-kelly/monkeydo/node"
	"github.com/matta-kelly/monkeydo/units"
)

// getUser answers for any account with a home: an account's apps need no entry in nodes/<node>/accounts, since their
// git is nodes/<node>/users/<account>/apps/.
func (b *acctBox) getUser(name string) (string, error, bool) {
	if !b.exists {
		return "", &node.Exit{Code: 2}, true // getent's "no such key": the lane reads it as an account not on the node yet
	}
	return name + ":x:1002:1002::/home/" + name + ":/usr/sbin/nologin", nil, true
}

const (
	acctAppFile = "[Container]\nImage=ghcr.io/example/shop:sha-1\nContainerName=shop\n"
	acctAppDrop = "[Container]\nNetwork=data.network\nPublishPort=3070:3070\n"
	shopPin     = "shop  sha-1  ghcr.io/example/shop-quadlets  sha256:" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef" + "\n"
	acctFactory = "[Container]\nImage=assembly.build\n"
	acctBuild   = "[Build]\nImageTag=localhost/assembly\nFile=/x/Containerfile\n"
)

// accountAppWorld is the account "assembly" with the app shop. The account's side of its app is in git under apps/,
// beside its own Quadlets; the app's run files are its release on the node, and its pin is in releases. The account
// keeps a factory Quadlet of its own, so a tick that put nothing in would still render that.
func accountAppWorld(t *testing.T) *acctWorld {
	w := newAcctWorld(t)
	w.git("users/assembly/assembly.build", acctBuild)
	w.git("users/assembly/assembly.container", acctFactory)
	w.git("users/assembly/apps/shop/shop.container.d/node.conf", acctAppDrop)
	w.git("releases", shopPin)
	w.release("shop", "shop.container", acctAppFile)
	return w
}

// release puts an app's run files on the node, as the releases lane leaves them.
func (w *acctWorld) release(app, file, content string) {
	if home := w.box.n.Path(filepath.Join(releaseDir, app)); os.MkdirAll(filepath.Join(home, "sha-1"), 0o755) == nil {
		_ = os.Symlink("sha-1", filepath.Join(home, "current"))
	}
	_ = node.Write(w.box.n, filepath.Join(releaseDir, app, "current", file), node.File{Data: []byte(content), Mode: 0o644})
}

// appTick runs one lane for an account, as the command does.
func (w *acctWorld) appTick(account string) engine.Result {
	w.log.Reset()
	l := Lane{Node: w.box.n, Window: units.Window{For: 2, Step: 1}, Account: account}
	return engine.Run(context.Background(), engine.Source{Checkout: w.checkout, Node: "mutable/n"}, []engine.Lane{l}, w.rec, &w.log)
}

// at is what the account reads as the account in the account's Quadlet folder.
func (w *acctWorld) at(account, file string) (string, bool) {
	data, err := os.ReadFile(w.box.n.Path("/home/" + account + "/.config/containers/systemd/" + file))
	return string(data), err == nil
}

func TestAnAccountsAppWhoseOwnFileSetsUserNSStillRuns(t *testing.T) {
	w := accountAppWorld(t)
	// the rule that an app's own file may not set UserNS is the system's alone: a system app is refused for it, an
	// account's runs, since a rootless container's UserNS is the account's own to set
	w.release("shop", "shop.container", acctAppFile+"UserNS=host\n")

	res := w.appTick("assembly")

	run, runOK := w.at("assembly", "shop.container")
	if !res.OK() || !runOK || run != acctAppFile+"UserNS=host\n" {
		t.Fatalf("ok %v, run %v %q", res.OK(), runOK, run)
	}
	if !contains(w.box.restarted, "shop.service") {
		t.Fatalf("the account's systemd did not restart shop: %v", w.box.restarted)
	}
}

func TestAnAccountsAppRunsFromItsReleaseBesideItsDropInsInTheAccountsScope(t *testing.T) {
	w := accountAppWorld(t)

	res := w.appTick("assembly")

	run, runOK := w.at("assembly", "shop.container")
	drop, dropOK := w.at("assembly", "shop.container.d/node.conf")
	if !res.OK() || !runOK || !dropOK || run != acctAppFile || drop != acctAppDrop {
		t.Fatalf("ok %v, run %v %q, drop %v %q", res.OK(), runOK, run, dropOK, drop)
	}
	if !contains(w.box.restarted, "shop.service") {
		t.Fatalf("the account's systemd did not restart shop: %v", w.box.restarted)
	}
	for _, c := range w.box.n.Calls() {
		if strings.Contains(c, "/home/assembly") && !strings.HasPrefix(c, "runuser -u assembly -- ") {
			t.Fatalf("root touched the account's home: %s", c)
		}
	}
	if _, err := os.Stat(w.box.n.Path("/etc/containers/systemd/shop.container")); err == nil {
		t.Fatal("an account's app went into the system's folder")
	}
}

func TestANewReleaseOrDropInOfAnAccountsAppRestartsItsUnit(t *testing.T) {
	sha2 := strings.Replace(acctAppFile, "sha-1", "sha-2", 1)
	drop2 := acctAppDrop + "Environment=SHOP=1\n"
	cases := map[string]struct {
		change         func(w *acctWorld)
		run, dropInNow string
	}{
		"a new release": {
			change:    func(w *acctWorld) { w.release("shop", "shop.container", sha2) },
			run:       sha2,
			dropInNow: acctAppDrop,
		},
		"a new drop-in": {
			change:    func(w *acctWorld) { w.git("users/assembly/apps/shop/shop.container.d/node.conf", drop2) },
			run:       acctAppFile,
			dropInNow: drop2,
		},
		// both together: the drop-in must not restart the unit on its own, or the unit runs on the new drop-in with
		// the old release in between. One restart, after both files are written.
		"a new release and a new drop-in together": {
			change: func(w *acctWorld) {
				w.release("shop", "shop.container", sha2)
				w.git("users/assembly/apps/shop/shop.container.d/node.conf", drop2)
			},
			run:       sha2,
			dropInNow: drop2,
		},
	}
	for name, c := range cases {
		w := accountAppWorld(t)
		if res := w.appTick("assembly"); !res.OK() {
			t.Fatalf("%s: the first tick did not hold", name)
		}
		w.box.restarted = nil
		c.change(w)

		res := w.appTick("assembly")

		restarts := 0
		for _, u := range w.box.restarted {
			if u == "shop.service" {
				restarts++
			}
		}
		if !res.OK() || restarts != 1 {
			t.Fatalf("%s: ok %v, shop.service restarts %d %v", name, res.OK(), restarts, w.box.restarted)
		}
		if run, _ := w.at("assembly", "shop.container"); run != c.run {
			t.Fatalf("%s: the run file is %q, not the new one", name, run)
		}
		if drop, _ := w.at("assembly", "shop.container.d/node.conf"); drop != c.dropInNow {
			t.Fatalf("%s: the drop-in is %q, not the new one", name, drop)
		}
		if contains(w.box.restarted, "assembly.service") {
			t.Fatalf("%s: the account's own unit restarted too", name)
		}
	}
}

func TestADropInOfAnAccountsAppThatDoesNotSettleIsPutBackAlone(t *testing.T) {
	w := accountAppWorld(t)
	w.appTick("assembly")
	if _, ok := w.at("assembly", "assembly.container"); !ok {
		t.Fatal("the account's own Quadlet was not written")
	}
	w.box.sickWhen = "Environment=SHOP=bad"
	w.git("users/assembly/apps/shop/shop.container.d/node.conf", acctAppDrop+"Environment=SHOP=bad\n")

	res := w.appTick("assembly")

	if drop, _ := w.at("assembly", "shop.container.d/node.conf"); res.OK() || drop != acctAppDrop {
		t.Fatalf("ok %v, drop-in %q", res.OK(), drop)
	}
	if _, ok := w.at("assembly", "assembly.container"); !ok {
		t.Fatal("the account's own Quadlet was undone with the app's change")
	}
}

func TestANewReleaseOfAnAccountsAppThatDoesNotSettleIsPutBackAlone(t *testing.T) {
	w := accountAppWorld(t)
	w.appTick("assembly")
	w.box.sickWhen = "sha-2"
	w.release("shop", "shop.container", strings.Replace(acctAppFile, "sha-1", "sha-2", 1))

	res := w.appTick("assembly")

	if run, _ := w.at("assembly", "shop.container"); res.OK() || run != acctAppFile {
		t.Fatalf("ok %v, run %q", res.OK(), run)
	}
}

func TestAnAccountAppWithADropInForAFileItsReleaseLacksIsRefused(t *testing.T) {
	w := accountAppWorld(t)
	if res := w.appTick("assembly"); !res.OK() {
		t.Fatalf("the first tick did not hold")
	}
	before, ok := w.at("assembly", "shop.container")
	if !ok {
		t.Fatal("the app did not land first")
	}
	// the drop-in is for gone.container, which the release does not have: the app is refused, so the tick changes
	// nothing of it, and the file it already runs stays as it was
	w.git("users/assembly/apps/shop/gone.container.d/node.conf", acctAppDrop)

	res := w.appTick("assembly")

	after, still := w.at("assembly", "shop.container")
	if res.OK() || !still || after != before {
		t.Fatalf("ok %v, run %v %q, was %q", res.OK(), still, after, before)
	}
	if _, there := w.at("assembly", "gone.container.d/node.conf"); there {
		t.Fatal("the drop-in for a file the release lacks was written")
	}
}

func TestAnAppWithTwoDropInsLeavesAnAccountWhole(t *testing.T) {
	w := accountAppWorld(t)
	w.git("users/assembly/apps/shop/shop.container.d/other.conf", acctAppDrop)
	if res := w.appTick("assembly"); !res.OK() {
		t.Fatalf("the first tick did not hold: %v", res.Failed)
	}
	_ = os.RemoveAll(w.checkout + "/nodes/mutable/n/users/assembly/apps")

	res := w.appTick("assembly")

	_, first := w.at("assembly", "shop.container.d/node.conf")
	_, second := w.at("assembly", "shop.container.d/other.conf")
	if !res.OK() || first || second {
		t.Fatalf("ok %v (%v), first drop-in left %v, second %v", res.OK(), res.Failed, first, second)
	}
	if _, err := os.Stat(w.box.n.Path("/home/assembly/.config/containers/systemd/shop.container.d")); err == nil {
		t.Fatal("the app's drop-in folder was left behind")
	}
}

func TestAnAppThatLeavesAnAccountsGitIsStoppedAndRemovedFromIt(t *testing.T) {
	w := accountAppWorld(t)
	w.appTick("assembly")
	_ = os.RemoveAll(w.checkout + "/nodes/mutable/n/users/assembly/apps")

	res := w.appTick("assembly")

	_, run := w.at("assembly", "shop.container")
	_, drop := w.at("assembly", "shop.container.d/node.conf")
	if !res.OK() || run || drop || !contains(w.box.stopped, "shop.service") {
		t.Fatalf("ok %v, run %v, drop %v, stopped %v", res.OK(), run, drop, w.box.stopped)
	}
	if _, err := os.Stat(w.box.n.Path("/home/assembly/.config/containers/systemd/shop.container.d")); err == nil {
		t.Fatal("the app's empty drop-in folder was left behind")
	}
	if _, ok := w.at("assembly", "assembly.container"); !ok {
		t.Fatal("the account's own Quadlet went with the app")
	}
}

func TestCheckRefusesAnAccountsAppForWhatASystemAppsCheckRefuses(t *testing.T) {
	cases := map[string]func(w *acctWorld){
		"no pin in releases": func(w *acctWorld) {
			w.git("releases", "other  sha-1  ghcr.io/example/other-quadlets  sha256:"+strings.Repeat("0", 64)+"\n")
		},
		"something in its folder that is not a drop-in": func(w *acctWorld) {
			w.git("users/assembly/apps/shop/notes.txt", "x\n")
		},
		"a drop-in folder that is not <file>.<kind>.d": func(w *acctWorld) {
			w.git("users/assembly/apps/shop/shop.container.d/node.txt", "[Container]\n")
		},
	}
	for name, setup := range cases {
		w := accountAppWorld(t)
		setup(w)
		// the good twin below counts the app it takes; this one must be refused, not passed over
		if n, err := CheckApps(engine.Source{Checkout: w.checkout, Node: "mutable/n"}); err == nil {
			t.Fatalf("%s: check passed, %d apps", name, n)
		}
	}
}

func TestCheckTakesAnAccountsAppWithoutAUserNamespaceDropIn(t *testing.T) {
	w := accountAppWorld(t)
	w.git("users/assembly/apps/shop/shop.container.d/node.conf", "[Container]\nNetwork=data.network\n")

	if n, err := CheckApps(engine.Source{Checkout: w.checkout, Node: "mutable/n"}); err != nil || n != 1 {
		t.Fatalf("an account's app with no UserNS=auto drop-in: counted %d, refused %v; the rule is the system's alone", n, err != nil)
	}
}

func TestAnAccountsAppIsAtItsNewVersionOnlyWhenItsUnitHeld(t *testing.T) {
	w := accountAppWorld(t)
	w.appTick("assembly")
	// sha-2 is fetched, as the releases lane leaves it: beside the one that runs, with the digest git pins
	w.git("releases", strings.Replace(shopPin, "sha-1", "sha-2", 1))
	dir := filepath.Join(releaseDir, "shop", "sha-2")
	digest := strings.Fields(shopPin)[3]
	_ = node.Write(w.box.n, filepath.Join(dir, "shop.container"), node.File{Data: []byte(strings.Replace(acctAppFile, "sha-1", "sha-2", 1)), Mode: 0o644})
	_ = node.Write(w.box.n, filepath.Join(dir, ".monkeydo-digest"), node.File{Data: []byte(digest + "\n"), Mode: 0o644})
	current := func() string {
		v, _ := os.Readlink(w.box.n.Path(filepath.Join(releaseDir, "shop", "current")))
		return v
	}

	w.box.sickWhen = "sha-2"
	res := w.appTick("assembly")
	if run, _ := w.at("assembly", "shop.container"); res.OK() || run != acctAppFile || current() != "sha-1" {
		t.Fatalf("ok %v, run %q, current %s", res.OK(), run, current())
	}

	w.box.sickWhen = ""
	res = w.appTick("assembly")
	evs := res.Events(engine.TickFacts{Node: "n"})
	if !res.OK() || current() != "sha-2" || len(evs) != 2 || evs[0].App != "shop" || evs[0].Version != "sha-2" || evs[0].Verdict != engine.Pass {
		t.Fatalf("ok %v, current %s, events %+v", res.OK(), current(), evs)
	}
}

func TestAnAppInTwoScopesIsRefused(t *testing.T) {
	w := accountAppWorld(t)
	w.git("apps/shop/shop.container.d/node.conf", appDrop)
	if _, err := CheckApps(engine.Source{Checkout: w.checkout, Node: "mutable/n"}); err == nil || !strings.Contains(err.Error(), "another scope") {
		t.Fatalf("error %v", err)
	}
}
