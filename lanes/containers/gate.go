package containers

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/matta-kelly/monkeydo/engine"
	"github.com/matta-kelly/monkeydo/units"
)

// The readiness gate. An app is a .kube, and a deploy of it is judged by its unit: Quadlet makes a .kube's unit
// Type=notify, and the pod annotation io.containers.sdnotify: healthy makes `podman kube play` send READY only when
// the pod's containers pass the health check that podman builds from each livenessProbe (the field it reads: here it is a
// readiness probe, which podman has no field for). So `systemctl restart`
// returns only when the app serves, and fails when it never does. A pod with no probe or no annotation is READY as
// soon as it starts, so a deploy that cannot serve reads pass.
//
// Podman does not document the annotation (its man pages and docs.podman.io have no mention of it, in any version
// up to the newest): its source does, pkg/domain/infra/abi/play.go (sdNotifyAnnotation) and play_utils.go
// (getSdNotifyMode). TestRealPodGate pins the behavior, so a Podman that changes it fails there.

// sdnotifyAnnotation is the pod annotation that holds the unit's READY until the pod is healthy.
const sdnotifyAnnotation = "io.containers.sdnotify"

// Margin is what a start needs beyond the time a probe takes to fail: pulling the image, creating the pod, and
// starting the containers happen inside the unit's start.
const Margin = 30 * time.Second

// DefaultStart is systemd's own start timeout, which a .kube unit has when nothing sets one (Quadlet sets none).
const DefaultStart = 90 * time.Second

// settleLimit is what a restart's command gets beyond the unit's start timeout, so the unit's own verdict comes
// first and a limit of monkeydo's never hides it: a start that ends at its timeout is then stopped, which takes the
// containers' grace of 10 seconds and more.
const settleLimit = 45 * time.Second

// What systemd gives a gated pod that stops: it starts again after RestartAfter, and at most StartLimitBurst times in
// StartLimitInterval, after which the unit stays failed.
const (
	RestartAfter       = 5 * time.Second
	StartLimitInterval = 10 * time.Minute
	StartLimitBurst    = 5
)

// tickUnit is the file of dazoo's unit that runs the tick, in the checkout, and the limit the lane holds a probe to is
// its TimeoutStartSec: systemd ends a tick that runs longer, in the middle of a deploy. The lane reads it from the
// checkout, so the two cannot drift. defaultTick is the limit when the checkout has no such file (a test's), and is
// dazoo-sync.service's TimeoutStartSec today.
const (
	tickUnit    = "nodes/mutable/_sync/dazoo-sync.service"
	defaultTick = 300 * time.Second
)

// TickHeadroom is the part of the tick that a probe may not use: the start's own margin (30s: the image pull and the
// pod's creation are in the start), and 60s for the rest of the tick, which is the fetch of git (up to 15s), the
// lanes before and after this one, and each change's settle window (10s). A probe that fails in more than the limit
// less this ends the tick (systemd kills it), not the deploy.
const TickHeadroom = Margin + 60*time.Second

// tickLimit is how long the tick may run: TimeoutStartSec of dazoo-sync.service in the checkout. 0 is no limit.
func tickLimit(src engine.Source) time.Duration {
	data, err := os.ReadFile(filepath.Join(src.Checkout, tickUnit))
	if err != nil {
		return defaultTick
	}
	for _, s := range settings(map[string][]byte{"u": data}, "u") {
		if s.section == "Service" && s.key == "TimeoutStartSec" {
			if d, err := systemdTime(s.value); err == nil {
				return d
			}
		}
	}
	return 0
}

// readinessDropIn is the drop-in the lane writes for a gated .kube whose probe needs a longer start than systemd's
// default. Its name sorts first, so a drop-in of git's (which refuses to be shorter than the probe) comes after it.
const readinessDropIn = "00-monkeydo-readiness.conf"

// Probe is the time a livenessProbe takes to fail, as Podman turns it into a health check: its start period is
// initialDelaySeconds, its interval periodSeconds, its timeout timeoutSeconds and its retries failureThreshold,
// with Kubernetes's defaults (10s, 1s, 3) where a field is not set.
type Probe struct {
	Initial, Period, Timeout time.Duration
	Threshold                int
}

// Fail is how long a probe that never passes takes to fail the pod: the start period, then each of the retries takes
// an interval and a timeout.
func (p Probe) Fail() time.Duration {
	return p.Initial + time.Duration(p.Threshold)*(p.Period+p.Timeout)
}

// Claim is a persistentVolumeClaim a pod mounts, at one mountPath.
type Claim struct {
	Volume, Path string
	U            bool // the mountPath has Podman's :U option
}

// Gate is what a .kube's pod has for the readiness gate, and what its start needs.
type Gate struct {
	Annotated bool          // the pod has io.containers.sdnotify: healthy
	AnyProbe  bool          // some container has a livenessProbe
	Restart   string        // the pod's restartPolicy, "" when it has none
	Probed    bool          // every container has a livenessProbe
	Fail      time.Duration // the longest time any container's probe takes to fail
	UserNS    string        // the unit's UserNS
	Claims    []Claim
	Start     time.Duration // the unit's start timeout: git's, the lane's own, or systemd's default; 0 is none
}

// Gated is whether a deploy that cannot serve fails: the annotation holds READY, and every container has a probe.
func (g Gate) Gated() bool { return g.Annotated && g.Probed }

// Need is the start timeout a gated pod's probe needs: its time to fail, and the margin.
func (g Gate) Need() time.Duration { return g.Fail + Margin }

// Limit is how long a restart of the unit may run before monkeydo ends it: the unit's own start timeout, and a little
// more. A unit with no start timeout is given what its probe needs.
func (g Gate) Limit() time.Duration {
	start := g.Start
	if start == 0 {
		start = g.Need()
	}
	return start + settleLimit
}

// gateOf is the gate of one .kube in a render: its YAML (Yaml=) and its settings, the file's and its drop-ins'.
func gateOf(want map[string][]byte, file string) (Gate, error) {
	var g Gate
	set := settings(want, file)
	for _, s := range set {
		if s.key == "UserNS" && s.section == "Kube" {
			g.UserNS = s.value
		}
		if s.key == "TimeoutStartSec" && s.section == "Service" {
			d, err := systemdTime(s.value)
			if err != nil {
				return g, fmt.Errorf("%s: TimeoutStartSec=%s: %v", file, s.value, err)
			}
			g.Start = d
		}
	}
	if g.Start == 0 && !hasKey(set, "Service", "TimeoutStartSec") {
		g.Start = DefaultStart
	}
	probed, seen := true, false
	for _, s := range set {
		if s.key != "Yaml" || s.section != "Kube" {
			continue
		}
		data, ok := want[filepath.Base(s.value)]
		if !ok {
			continue
		}
		dec := yaml.NewDecoder(bytes.NewReader(data))
		for {
			var doc podDoc
			err := dec.Decode(&doc)
			if err == io.EOF {
				break
			}
			if err != nil {
				return g, fmt.Errorf("%s: the YAML %s is not readable: %v", file, s.value, err)
			}
			pod, ok := doc.pod()
			if !ok {
				continue
			}
			seen = true
			g.Restart = pod.Spec.RestartPolicy
			if pod.annotated() {
				g.Annotated = true
			}
			claims := map[string]string{}
			for _, v := range pod.Spec.Volumes {
				if v.PVC.ClaimName != "" {
					claims[v.Name] = v.PVC.ClaimName
				}
			}
			for _, c := range pod.Spec.Containers {
				if c.Liveness == nil {
					probed = false
				} else {
					g.AnyProbe = true
					if f := c.Liveness.probe().Fail(); f > g.Fail {
						g.Fail = f
					}
				}
			}
			for _, c := range append(append([]podContainer{}, pod.Spec.InitContainers...), pod.Spec.Containers...) {
				for _, m := range c.Mounts {
					if _, ok := claims[m.Name]; ok {
						g.Claims = append(g.Claims, Claim{Volume: claims[m.Name], Path: m.Path, U: hasU(m.Path)})
					}
				}
			}
		}
	}
	g.Probed = seen && probed
	return g, nil
}

// hasU is whether a volumeMount's mountPath has Podman's :U option (<path>:<option>,<option>).
func hasU(path string) bool {
	_, opts, ok := strings.Cut(path, ":")
	if !ok {
		return false
	}
	for _, o := range strings.Split(opts, ",") {
		if o == "U" {
			return true
		}
	}
	return false
}

// podDoc is the part of a Kubernetes document the gate reads: a Pod, or a workload whose template is one.
type podDoc struct {
	Kind     string  `yaml:"kind"`
	Metadata podMeta `yaml:"metadata"`
	Spec     podSpec `yaml:"spec"`
}

type podMeta struct {
	Annotations map[string]string `yaml:"annotations"`
}

type podSpec struct {
	RestartPolicy  string         `yaml:"restartPolicy"`
	Containers     []podContainer `yaml:"containers"`
	InitContainers []podContainer `yaml:"initContainers"`
	Volumes        []podVolume    `yaml:"volumes"`
	Template       *struct {
		Metadata podMeta `yaml:"metadata"`
		Spec     podSpec `yaml:"spec"`
	} `yaml:"template"`
}

type podContainer struct {
	Name     string     `yaml:"name"`
	Liveness *podProbe  `yaml:"livenessProbe"`
	Mounts   []podMount `yaml:"volumeMounts"`
}

type podMount struct {
	Name string `yaml:"name"`
	Path string `yaml:"mountPath"`
}

type podVolume struct {
	Name string `yaml:"name"`
	PVC  struct {
		ClaimName string `yaml:"claimName"`
	} `yaml:"persistentVolumeClaim"`
}

type podProbe struct {
	Initial   int `yaml:"initialDelaySeconds"`
	Period    int `yaml:"periodSeconds"`
	Timeout   int `yaml:"timeoutSeconds"`
	Threshold int `yaml:"failureThreshold"`
}

// probe is the probe as Podman's kube play reads it: a field under 1 is Kubernetes's default.
func (p *podProbe) probe() Probe {
	or := func(v, def int) time.Duration {
		if v < 1 {
			v = def
		}
		return time.Duration(v) * time.Second
	}
	th := p.Threshold
	if th < 1 {
		th = 3
	}
	return Probe{Initial: time.Duration(p.Initial) * time.Second, Period: or(p.Period, 10), Timeout: or(p.Timeout, 1), Threshold: th}
}

// pod is the Pod of a document, or the Pod a workload's template makes: Podman plays a Pod, a Deployment, a DaemonSet
// and a Job.
type pod struct {
	Metadata podMeta
	Spec     podSpec
}

func (d podDoc) pod() (pod, bool) {
	switch d.Kind {
	case "Pod":
		return pod{d.Metadata, d.Spec}, true
	case "Deployment", "DaemonSet", "Job", "StatefulSet", "ReplicaSet":
		if d.Spec.Template != nil {
			return pod{d.Spec.Template.Metadata, d.Spec.Template.Spec}, true
		}
	}
	return pod{}, false
}

// annotated is whether the pod holds its unit's READY until it is healthy: for the whole pod, or for a container.
func (p pod) annotated() bool {
	for k, v := range p.Metadata.Annotations {
		if (k == sdnotifyAnnotation || strings.HasPrefix(k, sdnotifyAnnotation+"/")) && v == "healthy" {
			return true
		}
	}
	return false
}

// setting is one line of a unit's file or of a drop-in.
type setting struct{ section, key, value string }

// settings are the lines of a .kube file and then of its drop-ins in name order, as Quadlet reads them: a later line
// of a key is the key's last word.
func settings(want map[string][]byte, file string) []setting {
	names := []string{file}
	var drops []string
	for name := range want {
		if strings.HasPrefix(name, file+".d/") {
			drops = append(drops, name)
		}
	}
	sort.Strings(drops)
	names = append(names, drops...)
	var out []setting
	for _, name := range names {
		section := ""
		for _, line := range strings.Split(string(want[name]), "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
				section = strings.Trim(line, "[]")
				continue
			}
			if k, v, ok := strings.Cut(line, "="); ok && !strings.HasPrefix(line, "#") && !strings.HasPrefix(line, ";") {
				out = append(out, setting{section, strings.TrimSpace(k), strings.TrimSpace(v)})
			}
		}
	}
	return out
}

func hasKey(set []setting, section, key string) bool {
	for _, s := range set {
		if s.section == section && s.key == key {
			return true
		}
	}
	return false
}

// systemdTime is a systemd time span: seconds, or numbers with units (5min, 1h 30s). infinity and 0 are none (0).
func systemdTime(v string) (time.Duration, error) {
	v = strings.TrimSpace(v)
	if v == "infinity" || v == "" {
		return 0, nil
	}
	units := map[string]time.Duration{"": time.Second, "s": time.Second, "sec": time.Second, "second": time.Second, "seconds": time.Second,
		"m": time.Minute, "min": time.Minute, "minute": time.Minute, "minutes": time.Minute, "h": time.Hour, "hr": time.Hour,
		"hour": time.Hour, "hours": time.Hour, "ms": time.Millisecond, "msec": time.Millisecond, "us": time.Microsecond, "usec": time.Microsecond}
	var total time.Duration
	for _, part := range strings.Fields(v) {
		i := 0
		for i < len(part) && (part[i] >= '0' && part[i] <= '9' || part[i] == '.') {
			i++
		}
		n, err := strconv.ParseFloat(part[:i], 64)
		if err != nil {
			return 0, fmt.Errorf("not a time span")
		}
		unit, ok := units[part[i:]]
		if !ok {
			return 0, fmt.Errorf("not a time span")
		}
		total += time.Duration(n * float64(unit))
	}
	return total, nil
}

// secs is a duration as the lane writes it: whole seconds.
func secs(d time.Duration) string { return fmt.Sprintf("%ds", int(d.Round(time.Second)/time.Second)) }

// timeouts gives each .kube the start and the restarts it needs, in a drop-in of the lane's own. The gate holds
// a start, and never acts on a running app: the pod's restartPolicy is Never (gaps refuses a pod where it is not), so the health
// check only marks the container, and systemd owns the restarts. So the drop-in sets, for each key git does not set:
//
//   - TimeoutStartSec: the time the probe takes to fail, and the margin. With restartPolicy Never nothing but this ends
//     a start whose probe never passes, so it is set for every gated pod, not only for a slow one, and it is what the
//     reason says ("within <TimeoutStartSec>");
//   - Restart=always, RestartSec=5, and a limit of 5 starts in 10 minutes (StartLimitBurst, StartLimitIntervalSec): a pod
//     that stops comes back, and one that cannot stay up ends failed, where the alert on a failed unit sees it. It is set
//     for a pod whose restartPolicy is Never, gated or not: Podman restarts nothing of it, so a crash would leave it down,
//     and for a gated pod of any policy, whose unit ends inactive when Podman takes the container down. A pod that is
//     neither (Always or OnFailure, with no gate) keeps Podman's own restart. If git sets Restart itself, the restarts are
//     git's whole, and the lane sets none of these.
//
// A TimeoutStartSec of git's is left as it is (gaps refuses one shorter than the probe needs). It adds the drop-in
// to want.
func timeouts(want map[string][]byte, owners map[string]engine.AppRef) error {
	for _, file := range kubes(want) {
		g, err := gateOf(want, file)
		if err != nil {
			return err
		}
		if !g.Gated() && g.Restart != "Never" {
			continue
		}
		set := settings(want, file)
		var unit, service []string
		if g.Gated() && !hasKey(set, "Service", "TimeoutStartSec") {
			service = append(service, fmt.Sprintf("TimeoutStartSec=%d", int(g.Need()/time.Second)))
		}
		if !hasKey(set, "Service", "Restart") {
			service = append(service, "Restart=always")
			if !hasKey(set, "Service", "RestartSec") {
				service = append(service, fmt.Sprintf("RestartSec=%d", int(RestartAfter/time.Second)))
			}
			if !hasKey(set, "Unit", "StartLimitIntervalSec") && !hasKey(set, "Service", "StartLimitIntervalSec") {
				unit = append(unit, fmt.Sprintf("StartLimitIntervalSec=%d", int(StartLimitInterval/time.Second)))
			}
			if !hasKey(set, "Unit", "StartLimitBurst") && !hasKey(set, "Service", "StartLimitBurst") {
				unit = append(unit, fmt.Sprintf("StartLimitBurst=%d", StartLimitBurst))
			}
		}
		if len(unit)+len(service) == 0 {
			continue
		}
		text := "# monkeydo: systemd restarts a pod that stops, since Podman does not (restartPolicy Never) or the unit would end inactive.\n"
		if g.Gated() {
			text += "# The readiness gate holds a start and never acts on a running app: the start takes as long as its probe needs to fail, and " +
				secs(Margin) + " more (initialDelaySeconds + failureThreshold x (periodSeconds + timeoutSeconds)).\n"
		}
		if len(unit) > 0 {
			text += "[Unit]\n" + strings.Join(unit, "\n") + "\n"
		}
		if len(service) > 0 {
			text += "[Service]\n" + strings.Join(service, "\n") + "\n"
		}
		name := file + ".d/" + readinessDropIn
		want[name] = []byte(text)
		if ref, ok := owners[file]; ok {
			owners[name] = ref
		}
	}
	return nil
}

// kubes are the .kube files of a render, in name order.
func kubes(want map[string][]byte) []string {
	var out []string
	for name := range want {
		if filepath.Ext(name) == ".kube" && !strings.Contains(name, "/") {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// appContainers are the .container files of a render that an app's release ships and that are not a job
// (units.Job), in name order. An app's run file is a .kube: the one allowed shape, as an admission policy allows one,
// with the job as its exception (a CronJob beside a Deployment), since a job has no service to probe. dazoo's own
// Quadlets are the node's, and no app's (owners has only what renderApps put in from a release).
func appContainers(want map[string][]byte, owners map[string]engine.AppRef) []string {
	var out []string
	for name, file := range want {
		if _, app := owners[name]; app && filepath.Ext(name) == ".container" && !strings.Contains(name, "/") && !units.Job(file) {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// label is what a refusal calls a run file: its app, or its file without the extension.
func label(owners map[string]engine.AppRef, file string) string {
	if ref, ok := owners[file]; ok {
		return ref.App
	}
	return strings.TrimSuffix(file, filepath.Ext(file))
}

// gaps are the lines for each app run file that is not a .kube, each .kube whose deploy the gate does not hold, and
// each volume a new uid range would lock: an app's .container is a shape whose gate the lane never reads, so its
// deploy reads pass when it cannot serve (a job alone may be one: it has no service to probe); a pod with no
// livenessProbe or no io.containers.sdnotify: healthy reads pass when it cannot serve; and under
// UserNS=auto, a volume that has data and no :U keeps the files of the uid range it had, which the next range cannot
// write (Podman gives only an empty volume to the new range); and a gated pod whose probe takes longer to fail than the
// tick may run (tick, the limit of dazoo-sync.service).
func gaps(want map[string][]byte, owners map[string]engine.AppRef, tick time.Duration) ([]string, error) {
	var out []string
	for _, file := range appContainers(want, owners) {
		out = append(out, fmt.Sprintf("%s: %s is a .container, and an app runs as a .kube, the one shape whose readiness gate monkeydo reads; "+
			"ship it as a .kube (only a job, Type=oneshot with no RemainAfterExit=yes and no [Install], may be a .container)", label(owners, file), file))
	}
	together := map[string]time.Duration{}
	count := map[string]int{}
	for _, file := range kubes(want) {
		g, err := gateOf(want, file)
		if err != nil {
			return nil, err
		}
		name := label(owners, file)
		if ref := owner(owners, file); ref != nil && g.Gated() {
			together[ref.App] += g.Fail
			if count[ref.App]++; count[ref.App] > 1 && tick > 0 && together[ref.App] > tick-TickHeadroom {
				out = append(out, fmt.Sprintf("%s: its first %d units start in one change, and their probes together take %s to fail, longer than the tick can wait, %s; a deploy that cannot serve ends the tick, not the probe",
					ref.App, count[ref.App], secs(together[ref.App]), secs(tick-TickHeadroom)))
			}
		}
		if !g.Gated() {
			out = append(out, name+": no readiness gate; a deploy that cannot serve reads pass")
		} else if g.Start != 0 && g.Start < g.Need() && hasKey(settings(want, file), "Service", "TimeoutStartSec") {
			out = append(out, fmt.Sprintf("%s: TimeoutStartSec is %s, shorter than its probe needs (%s: initialDelaySeconds + failureThreshold x (periodSeconds + timeoutSeconds) + %s); systemd can end the start before the probe fails, and the reason is a timeout",
				name, secs(g.Start), secs(g.Need()), secs(Margin)))
		}
		if g.AnyProbe && g.Restart != "Never" {
			was := "restartPolicy is " + g.Restart
			if g.Restart == "" {
				was = "it has no restartPolicy"
			}
			out = append(out, fmt.Sprintf("%s: %s, not Never: podman restarts a container whose probe fails, so a slow spell kills the app", name, was))
		}
		if g.Gated() && tick > 0 && g.Fail > tick-TickHeadroom {
			out = append(out, fmt.Sprintf("%s: its probe takes %s to fail (initialDelaySeconds + failureThreshold x (periodSeconds + timeoutSeconds)), longer than the tick can wait, %s (dazoo-sync.service TimeoutStartSec=%s, less %s); a deploy that cannot serve ends the tick, not the probe",
				name, secs(g.Fail), secs(tick-TickHeadroom), secs(tick), secs(TickHeadroom)))
		}
		if g.UserNS == "auto" {
			for _, c := range g.Claims {
				if !c.U {
					out = append(out, fmt.Sprintf("%s: volume %s at %s has no :U; a new uid range loses write access", name, c.Volume, c.Path))
				}
			}
		}
	}
	return out, nil
}
