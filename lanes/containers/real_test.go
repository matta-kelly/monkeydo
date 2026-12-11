package containers

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/matta-kelly/monkeydo/engine"
	"github.com/matta-kelly/monkeydo/node"
	"github.com/matta-kelly/monkeydo/units"
)

// This test runs a real pod. It pins the behavior the readiness gate rests on, which Podman does not document (its man
// pages have no io.containers.sdnotify; the source has: pkg/domain/infra/abi/play.go): a pod with the annotation and
// a probe holds its unit's READY until the probe passes, so a restart of a pod that cannot serve fails. A Podman that
// changes it fails here.
//
// It needs rootless Podman and the user's own systemd, which the check's container does not have, so it runs on a
// machine that has them, by `just check-podman` (MONKEYDO_REAL_PODMAN=1): with the variable set, a missing one fails the
// test. Without it the test is skipped. It writes the user's ~/.config/containers/systemd, which the lane owns whole, so
// it refuses to run when any other Quadlet is there.

const realImage = "docker.io/library/alpine:latest"

// rootless is the machine the test runs on, as a lane reaches an account: the lane's runuser and `systemctl --user -M`
// are the root's way into an account, and here the account is the caller, so they run as it is. The node's release
// folder is a scratch folder.
type rootless struct {
	node.Real
	releases string
}

func (r rootless) Path(p string) string {
	if rel, ok := strings.CutPrefix(p, releaseDir+"/"); ok {
		return filepath.Join(r.releases, rel)
	}
	return p
}

func (r rootless) Run(ctx context.Context, name string, args ...string) (string, error) {
	return r.RunCmd(ctx, node.Cmd{Name: name, Args: args})
}

func (r rootless) RunCmd(ctx context.Context, c node.Cmd) (string, error) {
	switch {
	case c.Name == "runuser":
		// runuser -u <account> -- [env XDG_RUNTIME_DIR=...] <command>
		c.Name, c.Args = c.Args[3], c.Args[4:]
		if c.Name == "env" {
			c.Name, c.Args = c.Args[1], c.Args[2:]
		}
	case c.Name == "systemctl" && len(c.Args) > 2 && c.Args[0] == "--user" && c.Args[1] == "-M":
		c.Args = append([]string{"--user"}, c.Args[3:]...)
	}
	return r.Real.RunCmd(ctx, c)
}

func realPodmanOrSkip(t *testing.T) *user.User {
	t.Helper()
	if os.Getenv("MONKEYDO_REAL_PODMAN") == "" {
		t.Skip("a real pod: it runs with MONKEYDO_REAL_PODMAN=1 (just check-podman), on a machine with rootless Podman and the user's systemd")
	}
	missing := func(format string, a ...any) {
		t.Helper()
		t.Fatalf(format+": rootless Podman and the user's systemd are needed", a...)
	}
	if _, err := exec.LookPath("podman"); err != nil {
		missing("no podman")
	}
	if out, err := exec.Command("systemctl", "--user", "show", "-p", "Version", "--value").CombinedOutput(); err != nil {
		missing("no user systemd: %v: %s", err, out)
	}
	if _, err := os.Stat(gen); err != nil {
		missing("no quadlet generator")
	}
	u, err := user.Current()
	if err != nil || u.Uid == "0" {
		missing("the test runs as a rootless account, not %v", u)
	}
	dir := filepath.Join(u.HomeDir, ".config", "containers", "systemd")
	if left, _ := os.ReadDir(dir); len(left) > 0 {
		missing("%s holds a Quadlet that is not the test's, which the lane would remove", dir)
	}
	return u
}

// podYaml is a Pod that the test plays: an app that says its line, with a probe that passes or does not.
func podYaml(name, say string, probe, gated bool) string {
	annotation, cmd := "", "[\"false\"]"
	if gated {
		annotation = "  annotations:\n    io.containers.sdnotify: healthy\n"
	}
	if probe {
		cmd = "[\"true\"]"
	}
	return fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: %s
%sspec:
  restartPolicy: Always
  containers:
    - name: app
      image: %s
      command: ["sh", "-c", "echo %s >&2; sleep 600"]
      livenessProbe:
        exec: { command: %s }
        periodSeconds: 2
`, name, annotation, realImage, say, cmd)
}

// realWorld is a node that is the caller's own account, with one app, and the ways to deploy it and to look at it.
type realWorld struct {
	u       *user.User
	app     string
	unit    string
	dir     string
	release func(yaml string)
	tick    func() engine.Result
	onNode  func() string
	active  func() bool
	log     *strings.Builder
}

func newRealWorld(t *testing.T) realWorld {
	u := realPodmanOrSkip(t)
	app := fmt.Sprintf("mdtest%d%d", os.Getpid(), time.Now().UnixNano()%1000)
	unit := app + ".service"
	dir := filepath.Join(u.HomeDir, ".config", "containers", "systemd")
	sd := func(args ...string) (string, error) {
		out, err := exec.Command("systemctl", append([]string{"--user"}, args...)...).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	t.Cleanup(func() {
		sd("stop", unit)
		exec.Command("podman", "pod", "rm", "-f", app).Run()
		os.RemoveAll(filepath.Join(dir, app+".kube.d"))
		for _, ext := range []string{".kube", ".yaml"} {
			os.Remove(filepath.Join(dir, app+ext))
		}
		sd("daemon-reload")
	})

	// the node: the user's folder in git, with the app's drop-in, and the app's release with its first YAML
	releases, checkout := t.TempDir(), t.TempDir()
	n := rootless{Real: node.Real{Limit: 2 * time.Minute}, releases: releases}
	put := func(path, data string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	put(filepath.Join(checkout, "nodes", "mutable", "n", "users", u.Username, "apps", app, app+".kube.d", "node.conf"), "[Service]\nEnvironment=MDTEST=1\n")
	cur := filepath.Join(releases, app, "v1")
	os.MkdirAll(cur, 0o755)
	os.Symlink("v1", filepath.Join(releases, app, "current"))
	put(filepath.Join(cur, app+".kube"), "[Kube]\nYaml="+app+".yaml\n")
	release := func(yaml string) { put(filepath.Join(cur, app+".yaml"), yaml) }

	rec, err := engine.LoadRecord(filepath.Join(t.TempDir(), "record.json"))
	if err != nil {
		t.Fatal(err)
	}
	log := &strings.Builder{}
	tick := func() engine.Result {
		log.Reset()
		l := Lane{Node: n, Window: units.Window{For: 2 * time.Second, Step: time.Second}, Account: u.Username, Warn: log}
		return engine.Run(context.Background(), engine.Source{Checkout: checkout, Node: "mutable/n"}, []engine.Lane{l}, rec, log)
	}
	onNode := func() string { b, _ := os.ReadFile(filepath.Join(dir, app+".yaml")); return string(b) }
	active := func() bool { _, err := sd("is-active", "--quiet", unit); return err == nil }

	return realWorld{u: u, app: app, unit: unit, dir: dir, release: release, tick: tick, onNode: onNode, active: active, log: log}
}

func TestRealPodGate(t *testing.T) {
	w := newRealWorld(t)
	u, app, unit, dir, release, tick, onNode, active, log := w.u, w.app, w.unit, w.dir, w.release, w.tick, w.onNode, w.active, w.log
	_ = dir
	// a probe that passes: the restart returns when the pod is healthy, and the tick holds
	release(podYaml(app, "v1 is serving", true, true))
	began := time.Now()
	if res := tick(); !res.OK() || !active() {
		t.Fatalf("a pod whose probe passes: ok %v, active %v; failed %+v; log:\n%s", res.OK(), active(), res.Failed, log.String())
	}
	t.Logf("a probe that passes: the tick held in %s", time.Since(began).Round(time.Second))
	good := onNode()

	// a probe that does not pass: the restart fails, the YAML is put back, and the deploy is a fail with the app's own line
	release(podYaml(app, "ERROR: v2 cannot bind port 8080", false, true))
	began = time.Now()
	res := tick()
	t.Logf("a probe that fails: the tick ended in %s: %+v", time.Since(began).Round(time.Second), res.Failed)
	f := res.Failed["containers@"+u.Username]
	if len(f) != 1 || f[0].Step != "healthy" || !strings.Contains(f[0].Reason, unit+" did not become ready: its readiness probe did not pass within 9s") ||
		!strings.Contains(f[0].Reason, "ERROR: v2 cannot bind port 8080") {
		t.Fatalf("failed %+v; log:\n%s", f, log.String())
	}
	if onNode() != good || !active() {
		t.Fatalf("not rolled back: the YAML is the old one %v, the unit is active %v", onNode() == good, active())
	}
	ev := res.Events(engine.TickFacts{Node: "n", Start: began, End: time.Now()})
	if last := ev[len(ev)-1]; last.Verdict != engine.Fail || !strings.HasPrefix(last.FailedCheck, "containers@"+u.Username+":") || !strings.Contains(last.Reason, "did not become ready") {
		t.Fatalf("the deploy's total: %+v", last)
	}
	for _, e := range ev {
		if e.Step == "release" && e.Verdict != engine.Fail {
			t.Fatalf("the app's line: %+v", e)
		}
	}

	// a pod with a probe and no annotation: READY comes at once, so a deploy that cannot serve reads pass. This is what
	// the gate is for, and the lane says so
	release(podYaml(app, "v3 has no gate", false, false))
	if res := tick(); !res.OK() || !active() || !strings.Contains(log.String(), app+": no readiness gate; a deploy that cannot serve reads pass") {
		t.Fatalf("a pod with no annotation: ok %v, active %v; log:\n%s", res.OK(), active(), log.String())
	}

	// and the probe passes again: the gated pod holds
	release(podYaml(app, "v4 is serving", true, true))
	if res := tick(); !res.OK() || !active() || strings.Contains(log.String(), "no readiness gate") {
		t.Fatalf("a pod whose probe passes again: ok %v, active %v; log:\n%s", res.OK(), active(), log.String())
	}
}

// A pod whose probe takes longer to pass than systemd's start timeout allows (90s) is given the time its probe needs,
// with a drop-in the lane writes: without it systemd would end the start at 90s and the reason would be a timeout. The
// pod here is scaled to a real run: a start period of 100s, and an app that is ready at 95s.
func TestRealASlowAppIsGivenTheTimeItsProbeNeeds(t *testing.T) {
	w := newRealWorld(t)
	slow := fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: %s
  annotations:
    io.containers.sdnotify: healthy
spec:
  restartPolicy: Always
  containers:
    - name: app
      image: %s
      command: ["sh", "-c", "sleep 95; touch /ready; echo slow app is ready >&2; sleep 600"]
      livenessProbe:
        exec: { command: ["test", "-f", "/ready"] }
        initialDelaySeconds: 100
        periodSeconds: 2
        timeoutSeconds: 40
`, w.app, realImage)
	w.release(slow)
	began := time.Now()
	res := w.tick()
	took := time.Since(began).Round(time.Second)
	drop, _ := os.ReadFile(filepath.Join(w.dir, w.app+".kube.d", readinessDropIn))
	// the probe takes 100s + 3 x (2s + 40s) = 226s to fail, and the start needs 30s more
	if !res.OK() || !w.active() || !strings.Contains(string(drop), "TimeoutStartSec=256") || took < 90*time.Second {
		t.Fatalf("ok %v, active %v, took %s, drop-in %q; failed %+v; log:\n%s", res.OK(), w.active(), took, drop, res.Failed, w.log.String())
	}
	t.Logf("a start of %s, past systemd's 90s, held: the lane gave it %q", took, strings.TrimSpace(string(drop)))
}
