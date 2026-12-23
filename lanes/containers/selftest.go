package containers

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/matta-kelly/monkeydo/engine"
	"github.com/matta-kelly/monkeydo/node"
	"github.com/matta-kelly/monkeydo/units"
)

// The self-test runs the readiness gate against the machine's own Podman, in throwaway pods. The gate rests on a
// behavior of Podman that it does not document (see gate.go), and crate's check has no Podman to try it on, so each node
// runs these cases on its own Podman, nightly (`monkeydo selftest`), and a Podman upgrade that breaks the gate shows
// there. The same cases run in the repository's own test (TestRealPodGate, `just check-podman`).
//
// The pods are an account's own, rootless, through the lane as a tick runs it for an account: the account is a user of
// the node with nothing else of Quadlets, so the self-test never touches the system's folder, which the tick's lane keeps
// whole, nor any app. Its units and pods are named mdst<pid>, which no app is, and all of it is removed at the end.

// SelfTestImage is the image of the throwaway pods: small, and from the registry every node already pulls from.
const SelfTestImage = "docker.io/library/alpine:3.22"

// SelfTestConfig is what a self-test runs on.
type SelfTestConfig struct {
	Node    node.Node // the machine. A real node runs the lane's commands as the account (runuser, systemctl --user -M)
	Account string    // the account whose rootless Podman and systemd run the pods; nothing else of Quadlets may be in its folder
	Image   string    // default SelfTestImage
	Log     io.Writer // where each case says how it went; nil says nothing
}

// Case is one thing the self-test tried.
type Case struct {
	Name   string
	OK     bool
	Detail string // what was wrong, when it was
	Took   time.Duration
}

// Cases of the self-test, by name.
const (
	CaseGatePasses       = "gate-passes"
	CaseGateFails        = "gate-fails-rolls-back"
	CaseUngatedWarns     = "ungated-reads-pass-with-warning"
	CaseGateRecovers     = "gate-recovers"
	CaseProbeFails       = "probe-fails-after-ready-keeps-the-app"
	CaseCrashRestarts    = "crash-after-ready-comes-back-by-systemd"
	CaseAlwaysKills      = "restart-always-kills-the-app"
	CaseUngatedNever     = "ungated-never-pod-comes-back-by-systemd"
	CaseSlowStartDropIn  = "slow-start-gets-timeout-drop-in"
	CaseCleanup          = "cleanup"
	CaseSetup            = "setup"
	selfTestWindow       = 2 * time.Second
	selfTestStartDropIn  = 256 // the start a probe of 100s + 3 x (2s + 40s) needs, and 30s more
	selfTestSlowAppReady = 95
)

// scratch is a node whose release folder is a scratch folder, so the self-test never writes /usr/local/lib.
type scratch struct {
	node.Node
	releases string
}

func (s scratch) Path(p string) string {
	if rel, ok := strings.CutPrefix(p, releaseDir+"/"); ok {
		return filepath.Join(s.releases, rel)
	}
	return s.Node.Path(p)
}

// selfTestPod is a Pod the self-test plays: an app that says its line and stays, with a probe that passes or does not.
func selfTestPod(name, image, say string, probe, gated bool) string {
	annotation, cmd := "", `["false"]`
	if gated {
		annotation = "  annotations:\n    io.containers.sdnotify: healthy\n"
	}
	if probe {
		cmd = `["true"]`
	}
	return fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: %s
%sspec:
  restartPolicy: Never
  containers:
    - name: app
      image: %s
      command: ["sh", "-c", "echo %s >&2; sleep 600"]
      livenessProbe:
        exec: { command: %s }
        periodSeconds: 2
`, name, annotation, image, say, cmd)
}

// selfTestWorkPod is a Pod that serves from its start, whose probe the self-test then breaks from outside: /bad makes
// the check fail, and /hang makes it run past its timeout, which Podman says as its own error (exit 125) and not as the
// check's. policy is the pod's restartPolicy.
func selfTestWorkPod(name, image, policy string) string {
	return fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: %s
  annotations:
    io.containers.sdnotify: healthy
spec:
  restartPolicy: %s
  containers:
    - name: app
      image: %s
      command: ["sh", "-c", "touch /ok; echo app is up >&2; sleep 600"]
      livenessProbe:
        exec: { command: ["sh", "-c", "test -f /ok && { [ ! -f /hang ] || sleep 8; } && test ! -f /bad"] }
        periodSeconds: 2
        timeoutSeconds: 2
        failureThreshold: 3
`, name, policy, image)
}

// selfTestPlainPod is a Pod with no probe and no annotation, so no gate, that stays up: restartPolicy Never leaves its
// restarts to systemd.
func selfTestPlainPod(name, image string) string {
	return fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: %s
spec:
  restartPolicy: Never
  containers:
    - name: app
      image: %s
      command: ["sh", "-c", "echo app is up >&2; sleep 600"]
`, name, image)
}

// selfTestSlowPod is a Pod whose app is ready at 95s, past systemd's start timeout of 90s, with a start period of 100s.
func selfTestSlowPod(name, image string) string {
	return fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: %s
  annotations:
    io.containers.sdnotify: healthy
spec:
  restartPolicy: Never
  containers:
    - name: app
      image: %s
      command: ["sh", "-c", "sleep %d; touch /ready; echo slow app is ready >&2; sleep 600"]
      livenessProbe:
        exec: { command: ["test", "-f", "/ready"] }
        initialDelaySeconds: 100
        periodSeconds: 2
        timeoutSeconds: 40
`, name, image, selfTestSlowAppReady)
}

// selfTest is the state of a run: the account, the scratch folders, and how to deploy an app to it.
type selfTest struct {
	ctx      context.Context
	n        scratch
	acct     node.Account
	image    string
	log      io.Writer
	dir      string // the account's Quadlet folder
	checkout string
	releases string
	rec      *engine.Record
	said     strings.Builder
}

// SelfTest runs the cases of the gate on c's Podman and returns each one's verdict. An error is a self-test that could
// not begin (the account, a folder that is not the test's, the image), which the caller records as the case "setup".
func SelfTest(ctx context.Context, c SelfTestConfig) ([]Case, error) {
	if c.Image == "" {
		c.Image = SelfTestImage
	}
	acct, err := node.LookupAccount(ctx, c.Node, c.Account)
	if err != nil {
		return nil, fmt.Errorf("the account %s: %v", c.Account, err)
	}
	tmp, err := os.MkdirTemp("", "monkeydo-selftest-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	t := &selfTest{ctx: ctx, n: scratch{Node: c.Node, releases: filepath.Join(tmp, "releases")}, acct: acct, image: c.Image, log: c.Log,
		dir: filepath.Join(acct.Home, ".config", "containers", "systemd"), checkout: filepath.Join(tmp, "checkout"), releases: filepath.Join(tmp, "releases")}
	if t.log == nil {
		t.log = io.Discard
	}
	for _, d := range []string{t.checkout, t.releases} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, err
		}
	}
	if left, err := acct.As(ctx, t.n, node.Cmd{Name: "ls", Args: []string{"-A", t.dir}}); err == nil && strings.TrimSpace(left) != "" {
		return nil, fmt.Errorf("%s holds a Quadlet that is not the test's, which the lane would remove: %s", t.dir, strings.Join(strings.Fields(left), " "))
	}
	if out, err := acct.As(node.WithLimit(ctx, 5*time.Minute), t.n, node.Cmd{Name: "podman", Args: []string{"pull", "--quiet", c.Image}}); err != nil {
		return nil, fmt.Errorf("the image %s does not pull for %s: %v %s", c.Image, c.Account, err, out)
	}

	var cases []Case
	run := func(name string, f func() error) {
		began := time.Now()
		err := f()
		k := Case{Name: name, OK: err == nil, Took: time.Since(began).Round(time.Second)}
		if err != nil {
			k.Detail = err.Error()
		}
		cases = append(cases, k)
		verdict := "ok"
		if err != nil {
			verdict = "FAIL: " + k.Detail
		}
		fmt.Fprintf(t.log, "selftest: %s: %s (%s)\n", name, verdict, k.Took)
	}

	app := fmt.Sprintf("mdst%d", os.Getpid())
	unit := app + ".service"
	t.deploy(app, "")
	defer t.remove(app)
	var good string
	run(CaseGatePasses, func() error {
		t.release(app, selfTestPod(app, t.image, "v1 is serving", true, true))
		res := t.tick(app)
		if !res.OK() || !t.active(unit) {
			return fmt.Errorf("a pod whose probe passes did not hold: ok %v, active %v, failed %v", res.OK(), t.active(unit), res.Failed)
		}
		good = t.onNode(app + ".yaml")
		return nil
	})
	run(CaseGateFails, func() error {
		t.release(app, selfTestPod(app, t.image, "ERROR: v2 cannot bind port 8080", false, true))
		began := time.Now()
		res := t.tick(app)
		f := res.Failed["containers@"+t.acct.Name]
		switch {
		case len(f) != 1 || f[0].Step != "healthy":
			return fmt.Errorf("a pod whose probe fails was not a healthy-step failure: %+v (the log: %s)", f, strings.TrimSpace(t.said.String()))
		case !strings.Contains(f[0].Reason, unit+" did not become ready: its readiness probe did not pass within") || !strings.Contains(f[0].Reason, "ERROR: v2 cannot bind port 8080"):
			return fmt.Errorf("the reason does not say the probe and the app's line: %q", f[0].Reason)
		case good == "" || t.onNode(app+".yaml") != good || !t.active(unit):
			return fmt.Errorf("not rolled back: the YAML is the old one %v, the unit is active %v", t.onNode(app+".yaml") == good, t.active(unit))
		}
		ev := res.Events(engine.TickFacts{Node: "selftest", Start: began, End: time.Now()})
		if last := ev[len(ev)-1]; last.Verdict != engine.Fail || !strings.HasPrefix(last.FailedCheck, "containers@"+t.acct.Name+":") {
			return fmt.Errorf("the deploy is not a fail: %+v", last)
		}
		return nil
	})
	run(CaseUngatedWarns, func() error {
		t.release(app, selfTestPod(app, t.image, "v3 has no gate", false, false))
		res := t.tick(app)
		if !res.OK() || !t.active(unit) || !strings.Contains(t.said.String(), app+": no readiness gate; a deploy that cannot serve reads pass") {
			return fmt.Errorf("a pod with no annotation: ok %v, active %v, the warning said %v", res.OK(), t.active(unit), strings.Contains(t.said.String(), "no readiness gate"))
		}
		return nil
	})
	run(CaseGateRecovers, func() error {
		t.release(app, selfTestPod(app, t.image, "v4 is serving", true, true))
		res := t.tick(app)
		if !res.OK() || !t.active(unit) || strings.Contains(t.said.String(), "no readiness gate") {
			return fmt.Errorf("a pod whose probe passes again did not hold: ok %v, active %v, failed %v", res.OK(), t.active(unit), res.Failed)
		}
		return nil
	})
	t.remove(app)

	// the gate holds a start and never acts on a running app: the probe may fail as often as it likes, and the app stays
	probe := app + "probe"
	t.deploy(probe, "")
	run(CaseProbeFails, func() error {
		t.release(probe, selfTestWorkPod(probe, t.image, "Never"))
		if res := t.tick(probe); !res.OK() || !t.active(probe+".service") {
			return fmt.Errorf("the pod did not start: %v (the log: %s)", res.Failed, strings.TrimSpace(t.said.String()))
		}
		ctr := probe + "-app"
		// the check fails, far more often than its failureThreshold of 3
		t.podman("exec", ctr, "touch", "/bad")
		time.Sleep(30 * time.Second)
		if err := t.stillRuns(probe, ctr, 6); err != nil {
			return fmt.Errorf("after a probe that fails: %v", err)
		}
		// the check cannot run: it passes its timeout, which Podman says with its own exit status (125), not the check's
		t.podman("exec", ctr, "rm", "-f", "/bad")
		t.podman("exec", ctr, "touch", "/hang")
		// a check that runs past its timeout (2s) is counted when it ends, 8 seconds in, and one runs at a time
		time.Sleep(45 * time.Second)
		if err := t.stillRuns(probe, ctr, 3); err != nil {
			return fmt.Errorf("after a probe that cannot run: %v", err)
		}
		if log, _ := t.podman("inspect", ctr, "--format", "{{json .State.Health.Log}}"); !strings.Contains(log, `"ExitCode":-1`) {
			return fmt.Errorf("the check did not pass its timeout (the health log has no exit -1): %s", log)
		}
		return nil
	})
	t.remove(probe)

	// a pod that stops comes back through systemd, and stays inside the start limit
	crash := app + "crash"
	t.deploy(crash, "")
	run(CaseCrashRestarts, func() error {
		t.release(crash, selfTestWorkPod(crash, t.image, "Never"))
		if res := t.tick(crash); !res.OK() || !t.active(crash+".service") {
			return fmt.Errorf("the pod did not start: %v", res.Failed)
		}
		ctr := crash + "-app"
		t.podman("kill", ctr)
		if !t.waitFor(2*time.Minute, func() bool {
			health, _ := t.podman("inspect", ctr, "--format", "{{.State.Health.Status}}")
			return t.active(crash+".service") && strings.TrimSpace(health) == "healthy" && t.show(crash+".service", "NRestarts") != "0"
		}) {
			return fmt.Errorf("the pod did not come back: unit active %v, restarts %s, result %s", t.active(crash+".service"), t.show(crash+".service", "NRestarts"), t.show(crash+".service", "Result"))
		}
		return nil
	})
	t.remove(crash)

	// a pod with no gate and restartPolicy Never: Podman restarts nothing of it, so the lane gives its unit the restarts
	plain := app + "plain"
	t.deploy(plain, "")
	run(CaseUngatedNever, func() error {
		t.release(plain, selfTestPlainPod(plain, t.image))
		if res := t.tick(plain); !res.OK() || !t.active(plain+".service") {
			return fmt.Errorf("the pod did not start: %v", res.Failed)
		}
		ctr := plain + "-app"
		t.podman("kill", ctr)
		if !t.waitFor(2*time.Minute, func() bool {
			state, _ := t.podman("inspect", ctr, "--format", "{{.State.Status}}")
			return t.active(plain+".service") && strings.TrimSpace(state) == "running" && t.show(plain+".service", "NRestarts") != "0"
		}) {
			return fmt.Errorf("the pod did not come back: unit active %v, restarts %s, result %s", t.active(plain+".service"), t.show(plain+".service", "NRestarts"), t.show(plain+".service", "Result"))
		}
		return nil
	})
	t.remove(plain)

	// what the gate replaces: with restartPolicy Always, Podman restarts the container whose probe fails, and the pod
	// goes down with it. git says Restart=no, so the lane sets no restarts of its own and the unit is as an app's was
	always := app + "always"
	t.deploy(always, "[Service]\nRestart=no\n")
	run(CaseAlwaysKills, func() error {
		t.release(always, selfTestWorkPod(always, t.image, "Always"))
		res := t.tick(always)
		if !res.OK() || !t.active(always+".service") {
			return fmt.Errorf("the pod did not start: %v", res.Failed)
		}
		if !strings.Contains(t.said.String(), "podman restarts a container whose probe fails, so a slow spell kills the app") {
			return fmt.Errorf("the lane did not say why restartPolicy Always is a risk: %q", t.said.String())
		}
		t.podman("exec", always+"-app", "touch", "/bad")
		if !t.waitFor(2*time.Minute, func() bool { return !t.active(always + ".service") }) {
			return fmt.Errorf("restartPolicy Always no longer takes the app down when its probe fails: the unit is still active")
		}
		return nil
	})
	t.remove(always)

	slow := app + "slow"
	t.deploy(slow, "")
	defer t.remove(slow)
	run(CaseSlowStartDropIn, func() error {
		t.release(slow, selfTestSlowPod(slow, t.image))
		began := time.Now()
		res := t.tick(slow)
		took := time.Since(began)
		drop := t.onNode(slow + ".kube.d/" + readinessDropIn)
		// the probe takes 100s + 3 x (2s + 40s) to fail, and the start needs 30s more
		if !res.OK() || !t.active(slow+".service") || !strings.Contains(drop, fmt.Sprintf("TimeoutStartSec=%d", selfTestStartDropIn)) || took < 90*time.Second {
			return fmt.Errorf("a start past systemd's 90s did not hold: ok %v, active %v, took %s, drop-in %q, failed %v", res.OK(), t.active(slow+".service"), took.Round(time.Second), drop, res.Failed)
		}
		return nil
	})
	t.remove(slow)
	// the lane takes its units and files away whole, as for an account whose folder left git: nothing of the test stays
	run(CaseCleanup, func() error {
		left, err := t.acct.As(t.ctx, t.n, node.Cmd{Name: "ls", Args: []string{"-A", t.dir}})
		if err != nil || strings.TrimSpace(left) != "" {
			return fmt.Errorf("the account's Quadlet folder is not empty after the removal: %q %v", strings.Join(strings.Fields(left), " "), err)
		}
		if pods, _ := t.acct.As(t.ctx, t.n, node.Cmd{Name: "podman", Args: []string{"pod", "ls", "--format", "{{.Name}}"}}); strings.Contains(pods, "mdst") {
			return fmt.Errorf("a pod of the test is left: %s", strings.Join(strings.Fields(pods), " "))
		}
		return nil
	})
	return cases, nil
}

// deploy puts an app in git and its release on the node: its drop-in, and a release of its .kube that plays app.yaml.
func (t *selfTest) deploy(app, dropIn string) {
	put := func(path, data string) {
		_ = os.MkdirAll(filepath.Dir(path), 0o755)
		_ = os.WriteFile(path, []byte(data), 0o644)
	}
	if dropIn == "" {
		dropIn = "[Service]\nEnvironment=MDST=1\n"
	}
	put(filepath.Join(t.checkout, "nodes", "mutable", "n", "users", t.acct.Name, "apps", app, app+".kube.d", "node.conf"), dropIn)
	cur := filepath.Join(t.releases, app, "v1")
	_ = os.MkdirAll(cur, 0o755)
	_ = os.Remove(filepath.Join(t.releases, app, "current"))
	_ = os.Symlink("v1", filepath.Join(t.releases, app, "current"))
	put(filepath.Join(cur, app+".kube"), "[Kube]\nYaml="+app+".yaml\n")
}

func (t *selfTest) release(app, yaml string) {
	_ = os.WriteFile(filepath.Join(t.releases, app, "v1", app+".yaml"), []byte(yaml), 0o644)
}

// tick is one run of the account's lane over the checkout, as a tick does it: what the lane says of the app is in said.
func (t *selfTest) tick(app string) engine.Result {
	if t.rec == nil {
		t.rec, _ = engine.LoadRecord(filepath.Join(filepath.Dir(t.checkout), "record.json"))
	}
	t.said.Reset()
	l := Lane{Node: t.n, Window: units.Window{For: selfTestWindow, Step: time.Second}, Account: t.acct.Name, Warn: &t.said}
	return engine.Run(t.ctx, engine.Source{Checkout: t.checkout, Node: "mutable/n"}, []engine.Lane{l}, t.rec, &t.said)
}

func (t *selfTest) onNode(file string) string {
	out, err := t.acct.As(t.ctx, t.n, node.Cmd{Name: "cat", Args: []string{filepath.Join(t.dir, file)}, Raw: true})
	if err != nil {
		return ""
	}
	return out
}

func (t *selfTest) active(unit string) bool {
	_, err := units.Account(t.n, t.acct.Name)(t.ctx, "is-active", "--quiet", unit)
	return err == nil
}

// remove takes an app out of git and runs the lane over it, which stops its unit and removes each file of it as it does
// for an account that leaves git, then removes its pod. It is run again at the end, and is no harm when nothing is there.
func (t *selfTest) remove(app string) {
	// the name of the app is the pod's: a pod that outlives its unit is removed with it
	_ = os.RemoveAll(filepath.Join(t.checkout, "nodes"))
	if t.rec == nil {
		t.rec, _ = engine.LoadRecord(filepath.Join(filepath.Dir(t.checkout), "record.json"))
	}
	// the lane over an account whose folder is not in git removes what it wrote
	l := Lane{Node: t.n, Window: units.Window{For: selfTestWindow, Step: time.Second}, Account: t.acct.Name}
	engine.Run(t.ctx, engine.Source{Checkout: t.checkout, Node: "mutable/n"}, []engine.Lane{l}, t.rec, io.Discard)
	_, _ = t.acct.As(t.ctx, t.n, node.Cmd{Name: "podman", Args: []string{"pod", "rm", "-f", app}})
}

// podman runs podman as the account.
func (t *selfTest) podman(args ...string) (string, error) {
	return t.acct.As(t.ctx, t.n, node.Cmd{Name: "podman", Args: args})
}

// show is a property of a unit of the account's systemd.
func (t *selfTest) show(unit, prop string) string {
	out, _ := units.Account(t.n, t.acct.Name)(t.ctx, "show", "-p", prop, "--value", unit)
	return strings.TrimSpace(out)
}

// waitFor is whether cond holds within d, looked at every 3 seconds.
func (t *selfTest) waitFor(d time.Duration, cond func() bool) bool {
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(3 * time.Second) {
		if cond() {
			return true
		}
	}
	return cond()
}

// stillRuns is whether a pod's app runs on, its unit is active and has not restarted, and the container says it is
// unhealthy with a streak of at least failing failed checks: the check marks the container, and acts on nothing.
func (t *selfTest) stillRuns(app, container string, failing int) error {
	out, err := t.podman("inspect", container, "--format", "{{.State.Health.Status}} {{.State.Status}} {{.State.Health.FailingStreak}}")
	f := strings.Fields(out)
	if err != nil || len(f) != 3 {
		return fmt.Errorf("the container is not there: %v %s", err, out)
	}
	streak := 0
	_, _ = fmt.Sscan(f[2], &streak)
	switch {
	case f[1] != "running":
		return fmt.Errorf("the app is %s", f[1])
	case !t.active(app+".service") || t.show(app+".service", "NRestarts") != "0":
		return fmt.Errorf("the unit is active %v and restarted %s times", t.active(app+".service"), t.show(app+".service", "NRestarts"))
	case f[0] != "unhealthy" || streak < failing:
		return fmt.Errorf("the container is %s with %d failed checks, not unhealthy with %d", f[0], streak, failing)
	}
	return nil
}
