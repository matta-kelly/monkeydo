package containers

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/matta-kelly/monkeydo/engine"
	"github.com/matta-kelly/monkeydo/node"
	"github.com/matta-kelly/monkeydo/units"
)

// The YAML shapes of the apps: board's (a probe and a volume, no gate and no :U), sysmantic-shop-tools' (a volume with :U),
// and hearsay-bay's (the whole gate, with a probe that waits minutes).
const (
	boardYaml = `apiVersion: v1
kind: Pod
metadata:
  name: board
spec:
  restartPolicy: Always
  containers:
    - name: board
      image: ghcr.io/example/board:3
      livenessProbe:
        exec: { command: ["wget", "-qO-", "http://127.0.0.1:3000/health"] }
        initialDelaySeconds: 10
        periodSeconds: 30
      volumeMounts:
        - { name: data, mountPath: /data }
  volumes:
    - name: data
      persistentVolumeClaim: { claimName: board-data }
`
	sysmanticYaml = `apiVersion: v1
kind: Pod
metadata:
  name: sst
  annotations:
    io.containers.sdnotify: healthy
spec:
  restartPolicy: Never
  containers:
    - name: sst
      image: ghcr.io/example/sst:1
      volumeMounts:
        - { name: state, mountPath: "/data:U" }
      livenessProbe:
        exec: { command: ["true"] }
        initialDelaySeconds: 15
        periodSeconds: 10
        failureThreshold: 3
  volumes:
    - name: state
      persistentVolumeClaim: { claimName: sst-state }
`
	bayYaml = `apiVersion: v1
kind: Pod
metadata:
  name: hearsay-bay
  annotations:
    io.containers.sdnotify: healthy
spec:
  restartPolicy: Never
  containers:
    - name: bay-api
      image: ghcr.io/example/bay:1
      livenessProbe:
        exec: { command: ["python3", "-c", "pass"] }
        initialDelaySeconds: 10
        periodSeconds: 30
        timeoutSeconds: 610
      volumeMounts:
        - { name: data, mountPath: "/var/lib/hearsay-bay:U" }
  volumes:
    - name: data
      persistentVolumeClaim: { claimName: hearsay-bay-data }
`
	kubeOf = "[Kube]\nYaml=app.yaml\n"
	autoNS = "[Kube]\nUserNS=auto\n"
)

func render(yaml string, extra map[string]string) map[string][]byte {
	want := map[string][]byte{"app.kube": []byte(kubeOf), "app.yaml": []byte(yaml)}
	for k, v := range extra {
		want[k] = []byte(v)
	}
	return want
}

func TestAProbeFailsAfterItsStartPeriodAndEachRetry(t *testing.T) {
	// hearsay-bay: 10s + 3 x (30s + 610s)
	if got := (Probe{Initial: 10 * time.Second, Period: 30 * time.Second, Timeout: 610 * time.Second, Threshold: 3}).Fail(); got != 1930*time.Second {
		t.Fatalf("hearsay-bay's probe fails after %s, not 1930s", got)
	}
	g, err := gateOf(render(bayYaml, nil), "app.kube")
	if err != nil || g.Fail != 1930*time.Second || !g.Gated() || g.Need() != 1960*time.Second {
		t.Fatalf("gate %+v, err %v", g, err)
	}
	// a probe with no field set is Kubernetes's: 10s interval, 1s timeout, 3 retries
	if got := (&podProbe{}).probe().Fail(); got != 33*time.Second {
		t.Fatalf("a probe of defaults fails after %s, not 33s", got)
	}
}

func TestTheGateNeedsTheAnnotationAndAProbeInEveryContainer(t *testing.T) {
	for name, tc := range map[string]struct {
		yaml  string
		gated bool
	}{
		"board has a probe and no annotation":    {boardYaml, false},
		"sysmantic has both":                     {sysmanticYaml, true},
		"an annotation and no probe":             {strings.Replace(bayYaml, "      livenessProbe:", "      probeless:", 1), false},
		"a second container with no probe":       {strings.Replace(bayYaml, "  volumes:", "    - name: side\n      image: x\n  volumes:", 1), false},
		"a container's own annotation":           {strings.Replace(boardYaml, "name: board\nspec", "name: board\n  annotations:\n    io.containers.sdnotify/board: healthy\nspec", 1), true},
		"an annotation that is not healthy":      {strings.Replace(bayYaml, ": healthy", ": container", 1), false},
		"a deployment's template holds the gate": {"kind: Deployment\nspec:\n  template:\n" + indent(strings.TrimPrefix(bayYaml, "apiVersion: v1\nkind: Pod\n"), "    "), true},
	} {
		g, err := gateOf(render(tc.yaml, nil), "app.kube")
		if err != nil || g.Gated() != tc.gated {
			t.Errorf("%s: gated %v (%+v), err %v", name, g.Gated(), g, err)
		}
	}
}

func indent(s, pad string) string {
	return pad + strings.ReplaceAll(strings.TrimSuffix(s, "\n"), "\n", "\n"+pad) + "\n"
}

func TestAStartTimeoutIsSetFromTheProbeWhenSystemdsDefaultIsShort(t *testing.T) {
	// hearsay-bay: its probe fails after 1930s, and the start needs 30s more
	want := render(bayYaml, nil)
	owners := map[string]engine.AppRef{"app.kube": {App: "hearsay-bay"}}
	if err := timeouts(want, owners); err != nil {
		t.Fatal(err)
	}
	drop := string(want["app.kube.d/"+readinessDropIn])
	if !strings.Contains(drop, "[Unit]\nStartLimitIntervalSec=600\nStartLimitBurst=5\n[Service]\nTimeoutStartSec=1960\nRestart=always\nRestartSec=5\n") {
		t.Fatalf("drop-in %q", drop)
	}
	if owners["app.kube.d/"+readinessDropIn].App != "hearsay-bay" {
		t.Fatal("the drop-in is not the app's")
	}
	g, _ := gateOf(want, "app.kube")
	if g.Start != 1960*time.Second || g.Limit() != 2005*time.Second {
		t.Fatalf("start %s, limit %s", g.Start, g.Limit())
	}

	// sysmantic: 15s + 3 x 11s + 30s: a pod that fails fast fails the start fast, so its start is its own, not systemd's 90s
	short := render(sysmanticYaml, nil)
	if err := timeouts(short, nil); err != nil || len(short) != 3 {
		t.Fatalf("a short probe wrote %v files, err %v", len(short), err)
	}
	if g, _ := gateOf(short, "app.kube"); g.Start != 78*time.Second || g.Limit() != 78*time.Second+settleLimit {
		t.Fatalf("start %s, limit %s", g.Start, g.Limit())
	}

	// an app that has no gate has no start to set
	plain := render(boardYaml, nil)
	if err := timeouts(plain, nil); err != nil || len(plain) != 2 {
		t.Fatalf("an ungated pod wrote %v, err %v", len(plain), err)
	}
}

func TestAStartTimeoutOfGitIsLeftAndSaidWhenItIsShorterThanTheProbe(t *testing.T) {
	owners := map[string]engine.AppRef{"app.kube": {App: "hearsay-bay"}}
	// hearsay-bay's own kube has TimeoutStartSec=900, and its probe needs 1960s
	short := render(bayYaml, map[string]string{"app.kube.d/node.conf": "[Service]\nTimeoutStartSec=15min\n"})
	if err := timeouts(short, owners); err != nil || len(short) != 4 {
		t.Fatalf("a start of git's is left: %d files, err %v", len(short), err)
	}
	if drop := string(short["app.kube.d/"+readinessDropIn]); strings.Contains(drop, "TimeoutStartSec") || !strings.Contains(drop, "Restart=always") {
		t.Fatalf("the drop-in sets the start of git's: %q", drop)
	}
	lines, _ := gaps(short, owners, 0)
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "hearsay-bay: TimeoutStartSec is 900s, shorter than its probe needs (1960s: initialDelaySeconds + failureThreshold x (periodSeconds + timeoutSeconds) + 30s)") {
		t.Fatalf("lines %q", lines)
	}
	if g, _ := gateOf(short, "app.kube"); g.Limit() != 900*time.Second+settleLimit {
		t.Fatalf("the restart is given the unit's own start and 15s: %s", g.Limit())
	}
	long := render(bayYaml, map[string]string{"app.kube.d/node.conf": "[Service]\nTimeoutStartSec=1h\n"})
	if err := timeouts(long, nil); err != nil || len(long) != 4 {
		t.Fatalf("a long start of git's: %d files, err %v", len(long), err)
	}
	if lines, _ := gaps(long, nil, 0); len(lines) != 0 {
		t.Fatalf("a long start says nothing: %q", lines)
	}
	none := render(bayYaml, map[string]string{"app.kube.d/node.conf": "[Service]\nTimeoutStartSec=infinity\n"})
	if lines, _ := gaps(none, nil, 0); len(lines) != 0 {
		t.Fatalf("no timeout says nothing: %q", lines)
	}
	if g, _ := gateOf(none, "app.kube"); g.Start != 0 || g.Limit() != 1960*time.Second+settleLimit {
		t.Fatalf("a unit with no timeout is given what its probe needs: %s", g.Limit())
	}
}

func TestSystemdTimeSpans(t *testing.T) {
	for in, want := range map[string]time.Duration{"90": 90 * time.Second, "5min": 5 * time.Minute, "1h 30s": time.Hour + 30*time.Second, "infinity": 0, "250ms": 250 * time.Millisecond} {
		if got, err := systemdTime(in); err != nil || got != want {
			t.Errorf("%q is %s, err %v; want %s", in, got, err, want)
		}
	}
	if _, err := systemdTime("soon"); err == nil {
		t.Error("soon is a time span")
	}
}

func TestEachUngatedKubeIsNamedAndEachVolumeWithoutUUnderUserNSAuto(t *testing.T) {
	// board: a probe with no annotation, and a volume with no :U under UserNS=auto
	board := render(boardYaml, map[string]string{"app.kube.d/node.conf": autoNS})
	lines, err := gaps(board, map[string]engine.AppRef{"app.kube": {App: "board"}}, 0)
	if err != nil || strings.Join(lines, "\n") != "board: no readiness gate; a deploy that cannot serve reads pass\n"+
		"board: restartPolicy is Always, not Never: podman restarts a container whose probe fails, so a slow spell kills the app\n"+
		"board: volume board-data at /data has no :U; a new uid range loses write access" {
		t.Fatalf("board: %q, err %v", lines, err)
	}
	// sysmantic: gated, and :U
	sst := render(sysmanticYaml, map[string]string{"app.kube.d/node.conf": autoNS})
	if lines, err := gaps(sst, nil, 0); err != nil || len(lines) != 0 {
		t.Fatalf("sysmantic: %q, err %v", lines, err)
	}
	// without UserNS=auto a volume's owner does not move
	if lines, _ := gaps(render(sysmanticYaml, nil), nil, 0); len(lines) != 0 {
		t.Fatalf("no UserNS: %q", lines)
	}
	rootless := render(strings.Replace(boardYaml, "io.x", "", 1), nil)
	if lines, _ := gaps(rootless, nil, 0); len(lines) != 2 || !strings.HasPrefix(lines[0], "app: no readiness gate") {
		t.Fatalf("a .kube of dazoo's is named by its file: %q", lines)
	}
	// a UserNS in the file itself counts, and a later drop-in wins
	if lines, _ := gaps(render(bayYaml, map[string]string{"app.kube.d/a.conf": autoNS, "app.kube.d/b.conf": "[Kube]\nUserNS=host\n"}), nil, 0); len(lines) != 0 {
		t.Fatalf("the last drop-in says host: %q", lines)
	}
}

// shopContainer is an app run file in the shape no app may ship: a .container that is no job.
const shopContainer = "[Container]\nImage=ghcr.io/example/shop:sha-1\n"

func TestAnAppsRunFileIsAKubeAndOnlyAJobMayBeAContainer(t *testing.T) {
	shop := map[string]engine.AppRef{"shop.container": {App: "shop"}, "shop.container.d/node.conf": {App: "shop"}}
	want := map[string][]byte{"shop.container": []byte(shopContainer), "shop.container.d/node.conf": []byte("[Container]\nUserNS=auto\n")}
	lines, err := gaps(want, shop, 0)
	if err != nil || strings.Join(lines, "\n") != "shop: shop.container is a .container, and an app runs as a .kube, the one shape whose readiness gate monkeydo reads; "+
		"ship it as a .kube (only a job, Type=oneshot with no RemainAfterExit=yes and no [Install], may be a .container)" {
		t.Fatalf("an app's .container: %q, err %v", lines, err)
	}
	// a job (units.Job) has no service to probe: its timer starts it, and it ends
	for name, file := range map[string]string{
		"a job":                         shopContainer + "[Service]\nType=oneshot\n",
		"a job with RemainAfterExit=no": shopContainer + "[Service]\nType=oneshot\nRemainAfterExit=no\n",
	} {
		if lines, _ := gaps(map[string][]byte{"shop.container": []byte(file)}, shop, 0); len(lines) != 0 {
			t.Errorf("%s: %q", name, lines)
		}
	}
	// a oneshot that stays active, or that boot starts, is a service, not a job
	for name, file := range map[string]string{
		"RemainAfterExit=yes": shopContainer + "[Service]\nType=oneshot\nRemainAfterExit=yes\n",
		"an [Install]":        shopContainer + "[Service]\nType=oneshot\n[Install]\nWantedBy=default.target\n",
	} {
		if lines, _ := gaps(map[string][]byte{"shop.container": []byte(file)}, shop, 0); len(lines) != 1 {
			t.Errorf("%s: %q", name, lines)
		}
	}
	// dazoo's own .container is no app: the rule is for what a release ships
	if lines, _ := gaps(map[string][]byte{"web.container": []byte(web)}, nil, 0); len(lines) != 0 {
		t.Fatalf("dazoo's .container: %q", lines)
	}
}

func TestATickRefusesAnAppThatShipsAContainer(t *testing.T) {
	w := newWorld(t)
	w.git("web.container", web)
	w.git("releases", pin)
	w.git("apps/shop/shop.container.d/node.conf", "[Container]\nUserNS=auto\n")
	w.release("shop", "shop.container", shopContainer)

	res := w.tick()

	f := res.Failed["containers"]
	if res.OK() || len(f) != 1 || f[0].Step != "plan" || !strings.HasPrefix(f[0].Reason, Refused+": shop: shop.container is a .container") {
		t.Fatalf("ok %v, failed %+v", res.OK(), f)
	}
	for _, file := range []string{"shop.container", "web.container"} {
		if _, ok := w.onBox(file); ok {
			t.Fatalf("a refused scope put %s on the node", file)
		}
	}
}

// gatedWorld is a node with the app shop, a .kube whose YAML is yaml, and a drop-in with UserNS=auto.
func gatedWorld(t *testing.T, yaml string) *world {
	w := newWorld(t)
	w.git("web.container", web)
	w.git("releases", pin)
	w.git("apps/shop/shop.kube.d/node.conf", autoNS)
	w.release("shop", "shop.kube", "[Kube]\nYaml=shop.yaml\n")
	w.release("shop", "shop.yaml", yaml)
	return w
}

func (w *world) tickWith(l Lane) engine.Result {
	w.log.Reset()
	l.Node, l.Window = w.sd.n, units.Window{For: 2, Step: 1}
	return engine.Run(context.Background(), engine.Source{Checkout: w.checkout, Node: "mutable/n"}, []engine.Lane{l}, w.rec, &w.log)
}

func TestAGapRefusesTheScopeAndChangesNothing(t *testing.T) {
	w := gatedWorld(t, boardYaml)
	res := w.tickWith(Lane{})
	f := res.Failed["containers"]
	if res.OK() || len(f) != 1 || f[0].Step != "plan" || f[0].Reason != Refused+": "+
		"shop: no readiness gate; a deploy that cannot serve reads pass; "+
		"shop: restartPolicy is Always, not Never: podman restarts a container whose probe fails, so a slow spell kills the app; "+
		"shop: volume board-data at /data has no :U; a new uid range loses write access" {
		t.Fatalf("ok %v, failed %+v", res.OK(), f)
	}
	// the whole scope waits: the app with the gap, and the unit beside it that has none to have
	for _, file := range []string{"shop.kube", "web.container"} {
		if _, ok := w.onBox(file); ok {
			t.Fatalf("a refused scope put %s on the node", file)
		}
	}
	if strings.Contains(w.log.String(), "warning") {
		t.Fatalf("a refusal is no warning: %s", w.log.String())
	}

	// the self-test's lane alone lets the gaps through, to play the pod
	w2 := gatedWorld(t, boardYaml)
	if res := w2.tickWith(Lane{gapsAllowed: true}); !res.OK() {
		t.Fatalf("the gaps let through: failed %+v", res.Failed)
	}
	if _, ok := w2.onBox("shop.kube"); !ok {
		t.Fatal("the gaps let through, and the unit is not on the node")
	}
}

func TestAGatedKubeGoesThrough(t *testing.T) {
	w := gatedWorld(t, sysmanticYaml)
	if res := w.tickWith(Lane{}); !res.OK() {
		t.Fatalf("a gated app: failed %+v (the log: %s)", res.Failed, w.log.String())
	}
	for _, file := range []string{"shop.kube", "web.container"} {
		if _, ok := w.onBox(file); !ok {
			t.Fatalf("a gated scope did not put %s on the node", file)
		}
	}
}

func TestAGatedKubeThatDoesNotBecomeReadySaysSoWithTheAppsLastLines(t *testing.T) {
	w := gatedWorld(t, sysmanticYaml)
	if res := w.tickWith(Lane{}); !res.OK() {
		t.Fatalf("first tick: %s", w.log.String())
	}
	w.sd.restartErr = map[string]bool{"shop.service": true}
	w.sd.result = "exit-code"
	w.sd.journal = "app: starting\nERROR: cannot bind port 8080\n2026-12-11 14:20:07.9 -0800 PST m=+7.7 pod stop 847e4c73a930 (image=, name=shop)\n" +
		"Error: waiting for sd-notify proxy: container stopped running before READY message was received: d49d98a09140\nshop.service: Failed with result 'exit-code'.\n"
	w.release("shop", "shop.yaml", strings.Replace(sysmanticYaml, "sst:1", "sst:2", 1))

	res := w.tickWith(Lane{})

	f := res.Failed["containers"]
	if len(f) != 1 || f[0].Step != "healthy" ||
		!strings.Contains(f[0].Reason, "shop.service did not become ready: its readiness probe did not pass within 48s: ERROR: cannot bind port 8080") {
		t.Fatalf("failed %+v", f)
	}
	// 15s + 3 x (10s + 1s) = 48s
	if strings.Contains(f[0].Reason, "sd-notify") || strings.Contains(f[0].Reason, "pod stop") {
		t.Fatalf("podman's bookkeeping is in the reason: %q", f[0].Reason)
	}
	// rolled back, so the node has the old YAML
	if data, _ := w.onBox("shop.yaml"); !strings.Contains(data, "sst:1") {
		t.Fatalf("not rolled back: %q", data)
	}
}

func TestAStartThatTimedOutNamesTheStartTimeoutAndAFailureThatIsNotTheProbeSaysWhat(t *testing.T) {
	w := gatedWorld(t, sysmanticYaml)
	w.tickWith(Lane{})
	w.sd.restartErr = map[string]bool{"shop.service": true}
	w.sd.result = "timeout"
	w.sd.journal = "Starting shop.service...\napp: waiting for the database\nshop.service: start operation timed out. Terminating.\n"
	w.release("shop", "shop.yaml", strings.Replace(sysmanticYaml, "sst:1", "sst:2", 1))
	res := w.tickWith(Lane{})
	if r := res.Failed["containers"][0].Reason; !strings.Contains(r, "did not become ready: its readiness probe did not pass within 78s: app: waiting for the database") {
		t.Fatalf("reason %q", r)
	}

	// an image that does not pull is no probe's failure
	w.sd.restartErr = map[string]bool{"shop.service": true}
	w.sd.result = "exit-code"
	w.sd.journal = "Error: initializing source docker://ghcr.io/example/sst:2: reading manifest 2: manifest unknown\n"
	w.release("shop", "shop.yaml", strings.Replace(sysmanticYaml, "sst:1", "sst:3", 1))
	res = w.tickWith(Lane{})
	if r := res.Failed["containers"][0].Reason; strings.Contains(r, "readiness probe") || !strings.Contains(r, "shop.service failed to start") || !strings.Contains(r, "manifest unknown") {
		t.Fatalf("reason %q", r)
	}
}

func TestAnUngatedKubeThatFailsToStartIsNoReadinessFailure(t *testing.T) {
	// a tick refuses an ungated pod; the self-test plays one, with the gaps let through
	w := gatedWorld(t, boardYaml)
	w.tickWith(Lane{gapsAllowed: true})
	w.sd.restartErr = map[string]bool{"shop.service": true}
	w.release("shop", "shop.yaml", strings.Replace(boardYaml, "board:3", "board:4", 1))
	res := w.tickWith(Lane{gapsAllowed: true})
	if r := res.Failed["containers"][0].Reason; strings.Contains(r, "readiness") {
		t.Fatalf("reason %q", r)
	}
}

func TestTheReasonIsWhatBrokeFromTheEndOfTheJournalWithinItsBudget(t *testing.T) {
	journal := strings.Split(strings.Join([]string{
		"Starting shop.service...",
		"2026-12-11 14:20:01.9 -0800 PST m=+1.7 container start 8b11d6e7e001 (image=localhost/podman-pause:5.4.2, name=847e4c73a930-infra)",
		"app: loading config",
		"",
		"app: migrating store",
		"Traceback (most recent call last):",
		`  File "/app/main.py", line 3, in <module>`,
		"sqlite3.OperationalError: unable to open database file",
		"app: giving up",
		"Error: waiting for sd-notify proxy: container stopped running before READY message was received: d49d98a09140",
		"Pods stopped:",
		"847e4c73a930436bc8d0062ac3c7812b30ea4665cf44fe11fcaa48a363cd72f1",
		"shop.service: Failed with result 'exit-code'.",
		"Failed to start shop.service.",
	}, "\n"), "\n")
	if got := pick(journal); got != "sqlite3.OperationalError: unable to open database file" {
		t.Fatalf("with a marked line: %q", got)
	}
	// no line marks a failure: the last meaningful lines
	if got := pick([]string{"Starting x", "app: a", "app: b", "app: c", "app: d", "app: e", "Started x"}); got != "app: b | app: c | app: d | app: e" {
		t.Fatalf("no marks: %q", got)
	}
	// the budget holds, and the end of a long line is kept
	long := strings.Repeat("x", 600) + " error: the end"
	if got := pick([]string{long}); len([]rune(got)) > pickBudget || !strings.HasSuffix(got, "error: the end") {
		t.Fatalf("long: %d %q", len([]rune(got)), got)
	}
	if got := pick(nil); got != "" {
		t.Fatalf("empty: %q", got)
	}
}

func TestAReasonFitsTheContractWhateverTheJournalSays(t *testing.T) {
	lines := make([]string, 50)
	for i := range lines {
		lines[i] = "error: " + strings.Repeat("a long line of the app ", 8)
	}
	err := notReadyFor(lines)
	f := engine.Failure{Thing: "/home/loke/.config/containers/systemd/hearsay-bay.kube", Step: "healthy", Reason: err.Error()}
	ev := engine.Result{Lanes: []string{"containers@loke"}, Failed: map[string][]engine.Failure{"containers@loke": {f}}}.Events(engine.TickFacts{Node: "n", Start: time.Now(), End: time.Now()})
	total := ev[len(ev)-1]
	if n := len([]rune(total.Reason)); n > 500 || !strings.Contains(total.Reason, "did not become ready") || !strings.Contains(total.Reason, "It was rolled back.") {
		t.Fatalf("%d: %q", n, total.Reason)
	}
}

// notReadyFor is notReady for a unit of the fake node whose journal is lines.
func notReadyFor(lines []string) error {
	n := &node.Fake{Root: "/nonexistent"}
	n.Do = func(line string, _ []byte) (string, error, bool) {
		switch {
		case strings.HasPrefix(line, "journalctl"):
			return strings.Join(lines, "\n"), nil, true
		case strings.Contains(line, "Result"):
			return "timeout", nil, true
		}
		return "", nil, false
	}
	g := Gate{Annotated: true, Probed: true, Fail: 1930 * time.Second, Start: 1960 * time.Second}
	return notReady(context.Background(), system{n: n}, "hearsay-bay.service", g, time.Now(), errors.New("Job for hearsay-bay.service failed"))
}

func TestSystemdsCgroupNoticesAreNotWhatBroke(t *testing.T) {
	journal := []string{"app: starting", "ERROR: cannot bind port 8080", "Failed to open /sys/fs/cgroup/user.slice/user-1002.slice/user@1002.service/user.slice/user-libpod_pod_949d.slice/libpod-1978.scope/container/memory.events: No such file or directory"}
	if got := pick(journal); got != "ERROR: cannot bind port 8080" {
		t.Fatalf("%q", got)
	}
}

func TestPodmansOwnErrorsAreNotWhatBroke(t *testing.T) {
	// the self-test on a node, 2026-12-30: Podman's error about its own bookkeeping took the place of the app's line
	const podman = `time="2026-12-30T04:38:01-08:00" level=error msg="Checking whether service of container 68397a232ee5182c8d7c5b5ccd6fe2b9c47a7aada4bccbdaf0f35e24c8ec2ca5 can be stopped: no container with ID 68397a232ee5182c8d7c5b5ccd6fe2b9c47a7aada4bccbdaf0f35e24c8ec2ca5 found in database: no such container"`
	if got := pick([]string{"ERROR: v2 cannot bind port 8080", podman}); got != "ERROR: v2 cannot bind port 8080" {
		t.Errorf("%q", got)
	}
	// an app may log in the same shape: its errors are what broke
	const app = `time="2026-12-30T04:38:01-08:00" level=error msg="cannot open the database"`
	if got := pick([]string{app, podman}); got != app {
		t.Errorf("the app's own error: %q", got)
	}
}
