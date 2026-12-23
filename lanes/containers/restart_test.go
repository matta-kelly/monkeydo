package containers

import (
	"strings"
	"testing"

	"github.com/matta-kelly/monkeydo/engine"
)

func TestAPodThatIsNotNeverIsSaidWhyItKillsTheApp(t *testing.T) {
	owners := map[string]engine.AppRef{"app.kube": {App: "hearsay-bay"}}
	const why = "podman restarts a container whose probe fails, so a slow spell kills the app"
	for policy, want := range map[string]string{
		"Always":    "hearsay-bay: restartPolicy is Always, not Never: " + why,
		"OnFailure": "hearsay-bay: restartPolicy is OnFailure, not Never: " + why,
		"":          "hearsay-bay: it has no restartPolicy, not Never: " + why,
		"Never":     "",
	} {
		y := strings.Replace(bayYaml, "  restartPolicy: Never\n", "", 1)
		if policy != "" {
			y = strings.Replace(bayYaml, "restartPolicy: Never", "restartPolicy: "+policy, 1)
		}
		lines, err := gaps(render(y, nil), owners, 0)
		got := strings.Join(lines, "\n")
		if err != nil || got != want {
			t.Errorf("restartPolicy %q: lines %q, err %v; want %q", policy, got, err, want)
		}
	}
	// a pod with a probe and no annotation is as exposed: the probe still makes podman restart the container
	if lines, _ := gaps(render(boardYaml, nil), owners, 0); len(lines) != 2 || !strings.Contains(lines[1], why) {
		t.Errorf("board: %q", lines)
	}
}

func TestSystemdOwnsTheRestartsOfAGatedPodUnlessGitDoes(t *testing.T) {
	want := render(sysmanticYaml, nil)
	if err := timeouts(want, nil); err != nil {
		t.Fatal(err)
	}
	drop := string(want["app.kube.d/"+readinessDropIn])
	for _, line := range []string{"TimeoutStartSec=78", "Restart=always", "RestartSec=5", "StartLimitIntervalSec=600", "StartLimitBurst=5"} {
		if !strings.Contains(drop, line) {
			t.Errorf("no %q in %q", line, drop)
		}
	}

	// git's Restart= is the whole of the restarts: the lane sets the start, and none of them
	own := render(sysmanticYaml, map[string]string{"app.kube.d/node.conf": "[Service]\nRestart=on-failure\n"})
	_ = timeouts(own, nil)
	drop = string(own["app.kube.d/"+readinessDropIn])
	if !strings.Contains(drop, "TimeoutStartSec=78") || strings.Contains(drop, "Restart") || strings.Contains(drop, "StartLimit") {
		t.Errorf("git set Restart: %q", drop)
	}
	// git sets the limits and the start: nothing is left for the lane to write, beyond RestartSec
	all := render(sysmanticYaml, map[string]string{"app.kube.d/node.conf": "[Unit]\nStartLimitBurst=3\nStartLimitIntervalSec=60\n[Service]\nTimeoutStartSec=2min\nRestart=always\nRestartSec=1\n"})
	_ = timeouts(all, nil)
	if _, ok := all["app.kube.d/"+readinessDropIn]; ok {
		t.Errorf("git sets all of it, and the lane wrote %q", all["app.kube.d/"+readinessDropIn])
	}
	// no gate, no drop-in
	none := render(boardYaml, nil)
	_ = timeouts(none, nil)
	if len(none) != 2 {
		t.Errorf("an ungated pod got a drop-in")
	}
}

func TestAPodThatIsNeverGetsTheRestartsOfSystemdWithOrWithoutAGate(t *testing.T) {
	// no gate (a probe and no annotation), and Never: Podman restarts nothing of it, so a crash would leave it down
	ungated := strings.Replace(boardYaml, "restartPolicy: Always", "restartPolicy: Never", 1)
	want := render(ungated, nil)
	if err := timeouts(want, nil); err != nil {
		t.Fatal(err)
	}
	drop := string(want["app.kube.d/"+readinessDropIn])
	for _, line := range []string{"Restart=always", "RestartSec=5", "StartLimitIntervalSec=600", "StartLimitBurst=5"} {
		if !strings.Contains(drop, line) {
			t.Errorf("no %q in %q", line, drop)
		}
	}
	if strings.Contains(drop, "TimeoutStartSec") {
		t.Errorf("an ungated pod has no probe's start to wait for: %q", drop)
	}
	// no probe at all is the same
	bare := render("apiVersion: v1\nkind: Pod\nmetadata:\n  name: x\nspec:\n  restartPolicy: Never\n  containers:\n    - name: x\n      image: y\n", nil)
	_ = timeouts(bare, nil)
	if !strings.Contains(string(bare["app.kube.d/"+readinessDropIn]), "Restart=always") {
		t.Errorf("a pod with no probe and Never has no restarts: %q", bare)
	}
	// git's Restart= is the whole of them, and the ungated pod gets nothing then
	own := render(ungated, map[string]string{"app.kube.d/node.conf": "[Service]\nRestart=on-failure\n"})
	_ = timeouts(own, nil)
	if _, ok := own["app.kube.d/"+readinessDropIn]; ok {
		t.Errorf("git sets Restart, and the lane wrote %q", own["app.kube.d/"+readinessDropIn])
	}
	// a pod that keeps Podman's restart, with no gate, keeps it and gets nothing: Always, OnFailure and none
	for _, policy := range []string{"Always", "OnFailure", ""} {
		y := strings.Replace(boardYaml, "restartPolicy: Always", "restartPolicy: "+policy, 1)
		if policy == "" {
			y = strings.Replace(boardYaml, "  restartPolicy: Always\n", "", 1)
		}
		keeps := render(y, nil)
		_ = timeouts(keeps, nil)
		if len(keeps) != 2 {
			t.Errorf("restartPolicy %q, no gate: the lane wrote %q", policy, keeps["app.kube.d/"+readinessDropIn])
		}
	}
	// a gated pod of any policy keeps the restarts: with Always its unit ends inactive when Podman takes the container down
	always := render(strings.Replace(sysmanticYaml, "restartPolicy: Never", "restartPolicy: Always", 1), nil)
	_ = timeouts(always, nil)
	if !strings.Contains(string(always["app.kube.d/"+readinessDropIn]), "Restart=always") {
		t.Errorf("a gated pod with Always has no restarts")
	}
}
