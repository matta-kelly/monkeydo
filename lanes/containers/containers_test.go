package containers

import (
	"bytes"
	"context"
	"errors"
	"github.com/matta-kelly/monkeydo/internal/releasetest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/matta-kelly/monkeydo/engine"
	"github.com/matta-kelly/monkeydo/node"
	"github.com/matta-kelly/monkeydo/units"
)

const gen = "/usr/libexec/podman/quadlet"

// sd is a stand-in for systemd and the quadlet generator. A unit is sick when its file on the node holds sickWhen.
type sd struct {
	n        *node.Fake
	refuse   bool            // the generator refuses the render
	sickWhen string          // a unit whose file holds this text fails after a restart
	started  map[string]bool // never-started units, and what was started
	never    map[string]bool
	stopped  []string
	// a restart that fails (the unit never became ready), its Result, and the journal lines it leaves
	restartErr map[string]bool // each fails once: the restart that puts the old files back holds
	result     string
	journal    string
	unit       string            // what systemd says of a unit's file and time limits
	stopErr    map[string]string // a unit whose stop fails, and the state it is then in
}

func (s *sd) fileOf(u string) string {
	base := strings.TrimSuffix(u, ".service")
	for _, ext := range []string{".container", ".kube", ".network", ".volume"} {
		name := base
		if ext != ".container" && ext != ".kube" {
			name = strings.TrimSuffix(base, "-"+ext[1:])
		}
		if data, err := os.ReadFile(s.n.Path("/etc/containers/systemd/" + name + ext)); err == nil {
			// a unit is its file and its drop-ins
			drops, _ := filepath.Glob(s.n.Path("/etc/containers/systemd/" + name + ext + ".d/*.conf"))
			for _, d := range drops {
				more, _ := os.ReadFile(d)
				data = append(data, more...)
			}
			return string(data)
		}
	}
	return ""
}

func (s *sd) do(line string, _ []byte) (string, error, bool) {
	f := strings.Fields(line)
	switch {
	case strings.HasSuffix(f[0], "quadlet"):
		if s.refuse {
			return "Loading source unit file /x/web.container\nweb.container: unsupported key 'Bogus'", errors.New("exit status 1"), true
		}
		return "", nil, true
	case f[0] == "journalctl":
		return s.journal, nil, true
	case f[0] != "systemctl":
		return "", nil, false
	case f[1] == "daemon-reload":
		return "", nil, true
	case f[1] == "restart" && s.restartErr[f[len(f)-1]]:
		s.started[f[len(f)-1]] = true
		delete(s.restartErr, f[len(f)-1])
		return "Job for failed", errors.New("exit status 1"), true
	case f[1] == "restart" || f[1] == "start":
		s.started[f[len(f)-1]] = true
		return "", nil, true
	case f[1] == "show" && f[3] == "SourcePath":
		return s.unit, nil, true
	case f[1] == "show" && f[3] == "Result":
		return s.result, nil, true
	case f[1] == "show" && f[3] == "ActiveState" && s.stopErr[f[5]] != "":
		return s.stopErr[f[5]], nil, true
	case (f[1] == "stop" || f[1] == "disable") && s.stopErr[f[len(f)-1]] != "":
		return "", errors.New("Failed to stop " + f[len(f)-1]), true
	case f[1] == "stop" || f[1] == "disable":
		s.stopped = append(s.stopped, f[len(f)-1])
		return "", nil, true
	case f[1] == "is-failed":
		if s.sickWhen != "" && strings.Contains(s.fileOf(f[3]), s.sickWhen) {
			return "", nil, true
		}
		return "", errors.New("exit status 1"), true
	case f[1] == "is-active" && len(f) == 3:
		if s.never[f[2]] {
			return "inactive", errors.New("exit status 3"), true
		}
		return "active", nil, true
	case f[1] == "is-active":
		return "", nil, true
	case f[1] == "show" && f[3] == "LoadState":
		return "loaded", nil, true
	case f[1] == "show" && f[3] == "ActiveEnterTimestampMonotonic":
		if s.never[f[5]] {
			return "0", nil, true
		}
		return "123", nil, true
	case f[1] == "show":
		return "0", nil, true
	}
	return "", nil, false
}

type world struct {
	t        *testing.T
	checkout string
	sd       *sd
	rec      *engine.Record
	log      bytes.Buffer
}

func newWorld(t *testing.T) *world {
	t.Helper()
	n := &node.Fake{Root: t.TempDir()}
	s := &sd{n: n, started: map[string]bool{}, never: map[string]bool{}}
	n.Do = s.do
	_ = os.MkdirAll(filepath.Dir(n.Path(gen)), 0o755)
	_ = os.WriteFile(n.Path(gen), []byte("#!/bin/true\n"), 0o755)
	rec, err := engine.LoadRecord(filepath.Join(t.TempDir(), "record.json"))
	if err != nil {
		t.Fatal(err)
	}
	w := &world{t: t, checkout: t.TempDir(), sd: s, rec: rec}
	w.git("vars.env", "DOMAIN=example.test\n")
	return w
}

func (w *world) git(rel, content string) {
	p := filepath.Join(w.checkout, "nodes", "mutable", "n", rel)
	if rel == "releases" {
		if err := releasetest.Write(p, content); err != nil {
			w.t.Fatal(err)
		}
		return
	}
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) box(name, content string) {
	_ = node.Write(w.sd.n, "/etc/containers/systemd/"+name, node.File{Data: []byte(content), Mode: 0o644})
}
func (w *world) onBox(name string) (string, bool) {
	data, err := os.ReadFile(w.sd.n.Path("/etc/containers/systemd/" + name))
	return string(data), err == nil
}

func (w *world) tick() engine.Result {
	w.log.Reset()
	l := Lane{Node: w.sd.n, Window: units.Window{For: 2, Step: 1}}
	return engine.Run(context.Background(), engine.Source{Checkout: w.checkout, Node: "mutable/n"}, []engine.Lane{l}, w.rec, &w.log)
}

const web = "[Container]\nImage=docker.io/library/nginx@sha256:abc\nLabel=host=web.${DOMAIN}\n"

func TestANewContainerIsRenderedWrittenAndRestartedHealthy(t *testing.T) {
	w := newWorld(t)
	w.git("web/web.container", web)

	res := w.tick()

	data, ok := w.onBox("web.container")
	if !res.OK() || !ok || !strings.Contains(data, "host=web.example.test") {
		t.Fatalf("ok %v, on box %v %q; log:\n%s", res.OK(), ok, data, w.log.String())
	}
	if !w.sd.started["web.service"] {
		t.Fatal("web.service was not restarted")
	}
}

func TestNetworksAndVolumesGoBeforeContainers(t *testing.T) {
	w := newWorld(t)
	w.git("a.container", "[Container]\nImage=x\n")
	w.git("z.network", "[Network]\n")
	w.tick()
	var order []string
	for _, c := range w.sd.n.Calls() {
		if strings.HasPrefix(c, "systemctl restart") {
			order = append(order, strings.Fields(c)[2])
		}
	}
	if strings.Join(order, " ") != "z-network.service a.service" {
		t.Fatalf("restart order %v", order)
	}
}

func TestAChangeThatDoesNotSettleIsPutBackAlone(t *testing.T) {
	w := newWorld(t)
	w.git("web.container", web)
	w.git("api.container", "[Container]\nImage=api:1\n")
	w.tick()
	w.sd.sickWhen = "Image=api:2"
	w.git("api.container", "[Container]\nImage=api:2\n")
	w.git("web.container", web+"Environment=X=1\n")

	res := w.tick()

	if data, _ := w.onBox("api.container"); res.OK() || !strings.Contains(data, "api:1") {
		t.Fatalf("ok %v, api on box %q; log:\n%s", res.OK(), data, w.log.String())
	}
	if data, _ := w.onBox("web.container"); !strings.Contains(data, "X=1") {
		t.Fatal("a healthy change was undone with the bad one")
	}
}

func TestANewContainerThatDoesNotSettleIsRemovedAndStopped(t *testing.T) {
	w := newWorld(t)
	w.sd.sickWhen = "Image=bad"
	w.git("web.container", "[Container]\nImage=bad\n")
	res := w.tick()
	if _, ok := w.onBox("web.container"); ok || res.OK() || !contains(w.sd.stopped, "web.service") {
		t.Fatalf("on box %v, ok %v, stopped %v", ok, res.OK(), w.sd.stopped)
	}
}

func TestAFileGitLacksIsStoppedBeforeItIsRemoved(t *testing.T) {
	w := newWorld(t)
	w.git("web.container", web)
	w.box("old.container", "[Container]\nImage=old\n")

	res := w.tick()

	if _, ok := w.onBox("old.container"); ok || !res.OK() || !contains(w.sd.stopped, "old.service") {
		t.Fatalf("still on box %v, ok %v, stopped %v", ok, res.OK(), w.sd.stopped)
	}
	if !contains(w.sd.n.Calls(), "systemctl reset-failed old.service") {
		t.Fatal("a removed unit's failed record was left behind")
	}
}

func TestARenderThatCannotBeProvedChangesNothing(t *testing.T) {
	cases := map[string]func(w *world){
		"a placeholder the node cannot fill": func(w *world) { w.git("ts.container", "[Container]\nEnvironment=KEY=${TS_AUTHKEY}\n") },
		"the generator refuses it":           func(w *world) { w.git("web.container", web); w.sd.refuse = true },
		"nothing rendered":                   func(w *world) { w.git("README.md", "no quadlets\n") },
	}
	for name, setup := range cases {
		w := newWorld(t)
		w.box("keep.container", "[Container]\nImage=keep\n")
		setup(w)
		res := w.tick()
		if _, ok := w.onBox("keep.container"); res.OK() || !ok {
			t.Fatalf("%s: ok %v, kept %v; log:\n%s", name, res.OK(), ok, w.log.String())
		}
	}
}

func TestAPlaceholderInACommentIsFine(t *testing.T) {
	w := newWorld(t)
	w.git("web.container", "# the key comes from ${TS_AUTHKEY} at build time, never here\n"+web)
	if res := w.tick(); !res.OK() {
		t.Fatalf("log:\n%s", w.log.String())
	}
}

func TestAnAccountsQuadletsAreNotTheSystems(t *testing.T) {
	w := newWorld(t)
	w.git("web.container", web)
	w.git("users/assembly/factory.container", "[Container]\nImage=f\n")
	w.tick()
	if _, ok := w.onBox("factory.container"); ok {
		t.Fatal("a quadlet under users/ was put in the system's folder")
	}
}

func TestAContainerNeverStartedSinceBootIsStarted(t *testing.T) {
	w := newWorld(t)
	w.git("web.container", web)
	w.tick()
	w.sd.started = map[string]bool{}
	w.sd.never["web.service"] = true
	w.tick()
	if !w.sd.started["web.service"] {
		t.Fatal("a never-started unit was not started")
	}
}

func TestASecondTickChangesNothing(t *testing.T) {
	w := newWorld(t)
	w.git("web.container", web)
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

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

func TestAGeneratorRefusalNamesOnlyItsReason(t *testing.T) {
	out := "---web.service---\n[Unit]\nDescription=x\nquadlet-generator[1]: Loading source unit file /units/t.container\n" +
		"quadlet-generator[1]: Warning: t.container specifies the image \"x\" which not a fully qualified image name.\n" +
		"quadlet-generator[1]: converting \"t.container\": unsupported key 'BogusKey' in group 'Container' in /units/t.container\n"
	if got := reasons(out); got != `converting "t.container": unsupported key 'BogusKey' in group 'Container' in /units/t.container` {
		t.Fatalf("reasons = %q", got)
	}
}

const job = "[Container]\nImage=docker.io/renovate/renovate@sha256:abc\n[Service]\nType=oneshot\n"

func TestAJobIsWrittenButNotStarted(t *testing.T) {
	w := newWorld(t)
	w.git("renovate/renovate.container", job)

	res := w.tick()

	if _, ok := w.onBox("renovate.container"); !res.OK() || !ok {
		t.Fatalf("ok %v, on box %v; log:\n%s", res.OK(), ok, w.log.String())
	}
	if w.sd.started["renovate.service"] {
		t.Fatal("a job was started: its timer starts it")
	}
}

func TestAJobNeverStartedSinceBootIsLeftToItsTimer(t *testing.T) {
	w := newWorld(t)
	w.git("renovate.container", job)
	w.tick()
	w.sd.never["renovate.service"] = true
	w.tick()
	if w.sd.started["renovate.service"] {
		t.Fatal("a job was started: its timer starts it")
	}
}

func TestAChangedJobIsNotJudgedByARun(t *testing.T) {
	w := newWorld(t)
	w.sd.sickWhen = "Image=broken"
	w.git("renovate.container", job)
	w.tick()
	w.git("renovate.container", strings.Replace(job, "Image=docker.io/renovate/renovate@sha256:abc", "Image=broken", 1))

	res := w.tick()

	if data, _ := w.onBox("renovate.container"); !res.OK() || !strings.Contains(data, "Image=broken") {
		t.Fatalf("ok %v, on box %q; log:\n%s", res.OK(), data, w.log.String())
	}
}

func TestAnAppThatLeftGitAndDoesNotStopIsAFailureUntilItStops(t *testing.T) {
	w := newWorld(t)
	w.git("web.container", "[Container]\nImage=web:1\n")
	w.git("old.container", "[Container]\nImage=old:1\n")
	w.tick()
	_ = os.Remove(filepath.Join(w.checkout, "nodes", "mutable", "n", "old.container"))
	w.sd.stopErr = map[string]string{"old.service": "active"}
	w.sd.started = map[string]bool{}

	res := w.tick()

	f := res.Failed["containers"]
	if len(f) != 1 || !strings.HasSuffix(f[0].Thing, "old.container") || !strings.Contains(f[0].Reason, "Failed to stop old.service") {
		t.Fatalf("%+v; log:\n%s", f, w.log.String())
	}
	if _, ok := w.onBox("old.container"); !ok || !w.sd.started["old.service"] {
		t.Fatalf("not put back: its file is there %v, started %v", ok, w.sd.started)
	}
	if owned := strings.Join(w.rec.Owned("containers"), " "); !strings.Contains(owned, "old.container") {
		t.Fatalf("monkeydo forgot it: the record owns %s", owned)
	}

	// the next tick tries again
	w.sd.stopErr = nil
	if res := w.tick(); !res.OK() {
		t.Fatalf("%+v", res.Failed)
	}
	if _, ok := w.onBox("old.container"); ok || strings.Contains(strings.Join(w.rec.Owned("containers"), " "), "old.container") {
		t.Fatal("still there after a stop that worked")
	}
}

func TestAnAppThatLeftGitAndDoesNotRunIsRemovedWhateverItsStopSays(t *testing.T) {
	for _, state := range []string{"inactive", "failed"} { // systemd has no such unit, or it ended failed
		w := newWorld(t)
		w.git("web.container", "[Container]\nImage=web:1\n")
		w.git("old.container", "[Container]\nImage=old:1\n")
		w.tick()
		_ = os.Remove(filepath.Join(w.checkout, "nodes", "mutable", "n", "old.container"))
		w.sd.stopErr = map[string]string{"old.service": state}
		if res := w.tick(); !res.OK() {
			t.Errorf("%s: %+v", state, res.Failed)
		}
		if _, ok := w.onBox("old.container"); ok {
			t.Errorf("%s: its file is still there", state)
		}
	}
}

func TestAJobOrAStoppedUnitWhoseRemovalFailsIsNotStarted(t *testing.T) {
	w := newWorld(t)
	w.git("web.container", "[Container]\nImage=web:1\n")
	w.git("sweep.container", "[Container]\nImage=sweep:1\n[Service]\nType=oneshot\n")
	w.git("held.container", "[Container]\nImage=held:1\n")
	w.git("units", "stop held.service the disk is out\n")
	w.tick()
	for _, f := range []string{"sweep.container", "held.container"} {
		_ = os.Remove(filepath.Join(w.checkout, "nodes", "mutable", "n", f))
	}
	w.sd.stopErr = map[string]string{"sweep.service": "activating", "held.service": "deactivating"}
	w.sd.started = map[string]bool{}
	if res := w.tick(); len(res.Failed["containers"]) != 2 || len(w.sd.started) != 0 {
		t.Fatalf("failed %+v, started %v", res.Failed, w.sd.started)
	}
}

func TestAnAppThatDoesNotStopKeepsAllItsFiles(t *testing.T) {
	w := kubeWorld(t)
	w.git("web.container", "[Container]\nImage=web:1\n")
	if res := w.tick(); !res.OK() {
		t.Fatalf("%+v", res.Failed)
	}
	files := []string{"shop.kube", "shop.kube.d/node.conf", "shop.yaml"}
	_ = os.RemoveAll(filepath.Join(w.checkout, "nodes", "mutable", "n", "apps"))
	w.sd.stopErr = map[string]string{"shop.service": "active"}

	if res := w.tick(); res.OK() {
		t.Fatal("no failure")
	}
	for _, f := range files {
		if _, ok := w.onBox(f); !ok {
			t.Errorf("%s went, and the app runs", f)
		}
	}
	w.sd.stopErr = nil
	if res := w.tick(); !res.OK() {
		t.Fatalf("%+v", res.Failed)
	}
	for _, f := range files {
		if _, ok := w.onBox(f); ok {
			t.Errorf("%s is still there", f)
		}
	}
}
