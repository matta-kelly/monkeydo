// Package live is what runs on a node now, scope by scope: the units git declares for each scope, the units the last
// tick installed, their state in systemd, the containers podman runs for them, and their logs. Its verbs read the node
// and change nothing, except restart and rm, which act on one unit or container that monkeydo knows.
//
// Every verb runs as root, through sudo, for a caller who is not. So no verb takes a path: the checkout, the node and
// the state are the node's own, and every scope, unit and container a caller names must be one monkeydo knows.
package live

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/matta-kelly/monkeydo/engine"
	"github.com/matta-kelly/monkeydo/lanes/containers"
	unitlane "github.com/matta-kelly/monkeydo/lanes/units"
	"github.com/matta-kelly/monkeydo/node"
	"github.com/matta-kelly/monkeydo/units"
)

// The node's own places, which no caller can change.
const (
	Checkout = "/var/lib/dazoo/repo" // the checkout dazoo-sync pulls and monkeydo runs
	SyncEnv  = "/etc/dazoo/sync.env" // DAZOO_NODE: this node's folder under nodes/
	State    = "/var/lib/monkeydo"   // the record and the last tick's status
	Root     = "root"                // the scope of the system's systemd and root's podman
	syncUnit = "dazoo-sync.service"  // the tick's own unit, a unit of root
)

// Live is one node, as the verbs read it.
type Live struct {
	N     node.Node
	Src   engine.Source
	State string
}

// Open is the node n is, from its own checkout and sync.env.
func Open(n node.Node) (Live, error) {
	f, ok, err := node.Read(n, SyncEnv)
	if err != nil || !ok {
		return Live{}, fmt.Errorf("%s: this node's name is not readable (%v): is this a mutable node?", SyncEnv, err)
	}
	var dir string
	for _, line := range strings.Split(string(f.Data), "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "DAZOO_NODE="); ok {
			dir = strings.Trim(v, `"'`)
		}
	}
	if dir == "" || strings.Contains("/"+dir+"/", "/../") {
		return Live{}, fmt.Errorf("%s names no DAZOO_NODE", SyncEnv)
	}
	return Live{N: n, Src: engine.Source{Checkout: n.Path(Checkout), Node: dir}, State: State}, nil
}

// Error is a verb's refusal: its outcome (not_found, refused, not_finished, failed) and a reason that says the next
// step.
type Error struct {
	Outcome string `json:"outcome"`
	Reason  string `json:"reason"`
}

func (e *Error) Error() string { return e.Reason }

func notFound(format string, a ...any) error {
	return &Error{Outcome: "not_found", Reason: fmt.Sprintf(format, a...)}
}

func (l Live) record() (*engine.Record, error) {
	return engine.LoadRecord(filepath.Join(l.N.Path(l.State), "record.json"))
}

// Scopes are root and each account a tick runs a containers lane for.
func (l Live) Scopes() ([]string, error) {
	rec, err := l.record()
	if err != nil {
		return nil, err
	}
	return append([]string{Root}, containers.Scopes(l.Src, rec.Lanes())...), nil
}

// scope is a scope a caller named, checked: root, or an account monkeydo keeps.
func (l Live) scope(name string) (string, error) {
	all, err := l.Scopes()
	if err != nil {
		return "", err
	}
	for _, s := range all {
		if s == name {
			return s, nil
		}
	}
	return "", notFound("no scope %q: the scopes are %s", name, strings.Join(all, ", "))
}

// account is the scope's account, or nil for root's.
func (l Live) account(ctx context.Context, scope string) (*node.Account, error) {
	if scope == Root {
		return nil, nil
	}
	a, err := node.LookupAccount(ctx, l.N, scope)
	if errors.Is(err, node.ErrNoAccount) {
		return nil, notFound("the account %s is not on the node yet: the next tick's accounts lane makes it", scope)
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
}

func (l Live) ctl(scope string) units.Ctl {
	if scope == Root {
		return units.System(l.N)
	}
	return units.Account(l.N, scope)
}

// Unit is one unit of a scope: where it comes from, whether git declares it and the last tick installed it, and its
// state in systemd.
type Unit struct {
	Unit      string `json:"unit"`
	From      string `json:"from,omitempty"` // the Quadlet file that makes it, if one does
	Declared  bool   `json:"declared"`
	Installed bool   `json:"installed"`
	Load      string `json:"load"`
	Active    string `json:"active"`
	Sub       string `json:"sub"`
	Result    string `json:"result"`
	Restarts  int    `json:"restarts"`
	Since     string `json:"since,omitempty"`
	file      []byte // the Quadlet file git declares it by, to tell a job
}

// units are the scope's units: what git declares for it, what the last tick installed, each with its state.
func (l Live) units(ctx context.Context, scope string) ([]Unit, error) {
	rec, err := l.record()
	if err != nil {
		return nil, err
	}
	byName := map[string]*Unit{}
	add := func(name, from string, declared, installed bool, file []byte) {
		u, ok := byName[name]
		if !ok {
			u = &Unit{Unit: name}
			byName[name] = u
		}
		if from != "" {
			u.From = from
		}
		u.Declared = u.Declared || declared
		u.Installed = u.Installed || installed
		if file != nil {
			u.file = file
		}
	}
	account := ""
	if scope != Root {
		account = scope
	}
	lane := containers.Lane{Node: l.N, Account: account}
	declared, err := lane.Install(ctx, l.Src)
	if err != nil && !errors.Is(err, containers.ErrNothingToInstall) {
		return nil, fmt.Errorf("what git declares for %s: %v", scope, err)
	}
	for file, data := range declared {
		if quadlet(file) {
			add(containers.Unit(file), file, true, false, data)
		}
	}
	for _, path := range rec.Owned(lane.Name()) {
		if file := filepath.Base(path); quadlet(file) && !strings.HasSuffix(filepath.Dir(path), ".d") {
			add(containers.Unit(file), file, false, true, nil)
		}
	}
	listed := map[string]bool{}
	if scope == Root {
		names, err := unitlane.Read(l.Src)
		if err != nil {
			return nil, err
		}
		for _, u := range names {
			listed[u] = true
			add(u, "", true, false, nil)
		}
		for _, u := range rec.Owned("units") {
			add(u, "", false, true, nil)
		}
		add(syncUnit, "", true, true, nil) // the bootstrap's, outside monkeydo's lanes
	}
	names := make([]string, 0, len(byName))
	for n := range byName {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]Unit, 0, len(names))
	for _, n := range names {
		u := byName[n]
		if err := l.show(ctx, scope, u); err != nil {
			return nil, err
		}
		// a unit the units lane lists comes from a package or the files lane: it is installed when systemd has it, and
		// the lane records only the units it started itself
		if listed[n] && u.Load == "loaded" {
			u.Installed = true
		}
		out = append(out, *u)
	}
	return out, nil
}

// quadlet is whether a file of a scope is a Quadlet file that makes a unit, not a .kube's YAML or a drop-in.
func quadlet(file string) bool {
	if strings.Contains(file, "/") {
		return false
	}
	switch filepath.Ext(file) {
	case ".container", ".network", ".volume", ".image", ".pod", ".kube", ".build":
		return true
	}
	return false
}

// show fills a unit's state from its systemd.
func (l Live) show(ctx context.Context, scope string, u *Unit) error {
	out, err := l.ctl(scope)(ctx, units.Show, "-p", "LoadState,ActiveState,SubState,Result,NRestarts,StateChangeTimestamp", u.Unit)
	if err != nil {
		return fmt.Errorf("systemctl show %s: %v", u.Unit, err)
	}
	for _, line := range strings.Split(out, "\n") {
		k, v, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch k {
		case "LoadState":
			u.Load = v
		case "ActiveState":
			u.Active = v
		case "SubState":
			u.Sub = v
		case "Result":
			u.Result = v
		case "NRestarts":
			_, _ = fmt.Sscan(v, &u.Restarts)
		case "StateChangeTimestamp":
			u.Since = v
		}
	}
	return nil
}

// tick is the last tick's status, or nil when there is none yet.
func (l Live) tick() (*engine.Tick, error) {
	f, ok, err := node.Read(l.N, filepath.Join(l.State, "tick.json"))
	if err != nil || !ok {
		return nil, err
	}
	var t engine.Tick
	if err := json.Unmarshal(f.Data, &t); err != nil {
		return nil, fmt.Errorf("the last tick's status: %v", err)
	}
	return &t, nil
}

// lanes are the scope's lanes in a tick: an account's containers lane, or every lane but an account's for root.
func lanes(scope string, t *engine.Tick) []engine.TickLane {
	if t == nil {
		return nil
	}
	var out []engine.TickLane
	for _, lane := range t.Lanes {
		account, isAccount := strings.CutPrefix(lane.Lane, "containers@")
		if scope == Root && !isAccount || scope != Root && isAccount && account == scope {
			out = append(out, lane)
		}
	}
	return out
}

// NodeStatus is the node at a look: its tick, and each scope's units counted.
type NodeStatus struct {
	Node     string        `json:"node"`
	Monkeydo string        `json:"monkeydo"`
	Sync     Unit          `json:"sync"`
	Tick     *TickSummary  `json:"tick"`
	Scopes   []ScopeCounts `json:"scopes"`
}

// TickSummary is the last tick, in short: when, what it ran, and the lanes that failed.
type TickSummary struct {
	At          string   `json:"at"`
	Version     string   `json:"version"`
	Rev         string   `json:"rev,omitempty"`
	OK          bool     `json:"ok"`
	FailedLanes []string `json:"failed_lanes"`
	// Releases are what the node held after that tick, each with the source commit it was built from
	Releases []engine.ReleaseStatus `json:"releases"`
}

// ScopeCounts are a scope's units, counted.
type ScopeCounts struct {
	Scope        string `json:"scope"`
	Units        int    `json:"units"`
	Active       int    `json:"active"`
	Failed       int    `json:"failed"`
	NotInstalled int    `json:"not_installed"`
}

// Status is the node, version the running monkeydo's.
func (l Live) Status(ctx context.Context, version string) (NodeStatus, error) {
	s := NodeStatus{Node: l.Src.Node, Monkeydo: version, Sync: Unit{Unit: syncUnit, Declared: true, Installed: true}, Scopes: []ScopeCounts{}}
	if err := l.show(ctx, Root, &s.Sync); err != nil {
		return s, err
	}
	t, err := l.tick()
	if err != nil {
		return s, err
	}
	if t != nil {
		s.Tick = &TickSummary{At: t.At.Format("2006-01-02T15:04:05Z07:00"), Version: t.Version, Rev: t.Rev, OK: t.OK, FailedLanes: []string{}, Releases: t.Releases}
		if s.Tick.Releases == nil {
			s.Tick.Releases = []engine.ReleaseStatus{}
		}
		for _, lane := range t.Lanes {
			if !lane.OK {
				s.Tick.FailedLanes = append(s.Tick.FailedLanes, lane.Lane)
			}
		}
	}
	scopes, err := l.Scopes()
	if err != nil {
		return s, err
	}
	for _, scope := range scopes {
		us, err := l.units(ctx, scope)
		if err != nil {
			return s, err
		}
		c := ScopeCounts{Scope: scope, Units: len(us)}
		for _, u := range us {
			switch {
			case u.Declared && !u.Installed:
				c.NotInstalled++
			case u.Active == "active":
				c.Active++
			case u.Active == "failed":
				c.Failed++
			}
		}
		s.Scopes = append(s.Scopes, c)
	}
	return s, nil
}

// ScopeStatus is one scope at a look: the last tick's lanes for it, and each unit.
type ScopeStatus struct {
	Scope string            `json:"scope"`
	Tick  []engine.TickLane `json:"tick"`
	Units []Unit            `json:"units"`
}

// ScopeStatus is one scope.
func (l Live) ScopeStatus(ctx context.Context, name string) (ScopeStatus, error) {
	scope, err := l.scope(name)
	if err != nil {
		return ScopeStatus{}, err
	}
	t, err := l.tick()
	if err != nil {
		return ScopeStatus{}, err
	}
	us, err := l.units(ctx, scope)
	if err != nil {
		return ScopeStatus{}, err
	}
	tl := lanes(scope, t)
	if tl == nil {
		tl = []engine.TickLane{}
	}
	return ScopeStatus{Scope: scope, Tick: tl, Units: us}, nil
}

// Container is one container of a scope's podman.
type Container struct {
	Name     string `json:"name"`
	ID       string `json:"id"`
	Pod      string `json:"pod,omitempty"`
	State    string `json:"state"`
	ExitCode int    `json:"exit_code"`
	Image    string `json:"image"`
	Created  string `json:"created"`
	Unit     string `json:"unit"` // the unit that made it (Quadlet's PODMAN_SYSTEMD_UNIT), or "" for one no unit made
}

// Pod is one pod of a scope's podman.
type Pod struct {
	Name  string `json:"name"`
	State string `json:"state"`
	Unit  string `json:"unit"`
}

// Containers are a scope's containers and pods.
type Containers struct {
	Scope      string      `json:"scope"`
	Containers []Container `json:"containers"`
	Pods       []Pod       `json:"pods"`
}

// podman runs podman in the scope: root's, or as the account.
func (l Live) podman(ctx context.Context, acct *node.Account, args ...string) (string, error) {
	c := node.Cmd{Name: "podman", Args: args, Raw: true}
	if acct == nil {
		return l.N.RunCmd(ctx, c)
	}
	return acct.As(ctx, l.N, c)
}

// PS is the scope's containers and pods.
func (l Live) PS(ctx context.Context, name string) (Containers, error) {
	scope, err := l.scope(name)
	if err != nil {
		return Containers{}, err
	}
	acct, err := l.account(ctx, scope)
	if err != nil {
		return Containers{}, err
	}
	out := Containers{Scope: scope, Containers: []Container{}, Pods: []Pod{}}
	// --pod fills each container's PodName, which names its pod's unit
	raw, err := l.podman(ctx, acct, "ps", "--all", "--pod", "--format", "json")
	if err != nil {
		return out, fmt.Errorf("podman ps: %v", err)
	}
	var cs []struct {
		Names     []string          `json:"Names"`
		ID        string            `json:"Id"`
		PodName   string            `json:"PodName"`
		State     string            `json:"State"`
		ExitCode  int               `json:"ExitCode"`
		Image     string            `json:"Image"`
		CreatedAt string            `json:"CreatedAt"`
		Labels    map[string]string `json:"Labels"`
	}
	if strings.TrimSpace(raw) != "" {
		if err := json.Unmarshal([]byte(raw), &cs); err != nil {
			return out, fmt.Errorf("podman ps: %v", err)
		}
	}
	podUnit := map[string]string{}
	for _, c := range cs {
		name := ""
		if len(c.Names) > 0 {
			name = c.Names[0]
		}
		id := c.ID
		if len(id) > 12 {
			id = id[:12]
		}
		unit := c.Labels["PODMAN_SYSTEMD_UNIT"]
		if c.PodName != "" && unit != "" {
			podUnit[c.PodName] = unit
		}
		out.Containers = append(out.Containers, Container{Name: name, ID: id, Pod: c.PodName, State: c.State, ExitCode: c.ExitCode, Image: c.Image, Created: c.CreatedAt, Unit: unit})
	}
	raw, err = l.podman(ctx, acct, "pod", "ps", "--format", "json")
	if err != nil {
		return out, fmt.Errorf("podman pod ps: %v", err)
	}
	var ps []struct {
		Name   string `json:"Name"`
		Status string `json:"Status"`
	}
	if strings.TrimSpace(raw) != "" {
		if err := json.Unmarshal([]byte(raw), &ps); err != nil {
			return out, fmt.Errorf("podman pod ps: %v", err)
		}
	}
	for _, p := range ps {
		out.Pods = append(out.Pods, Pod{Name: p.Name, State: p.Status, Unit: podUnit[p.Name]})
	}
	sort.Slice(out.Containers, func(i, j int) bool { return out.Containers[i].Name < out.Containers[j].Name })
	sort.Slice(out.Pods, func(i, j int) bool { return out.Pods[i].Name < out.Pods[j].Name })
	return out, nil
}

// Line is one line of a log.
type Line struct {
	Time     string `json:"time,omitempty"`
	Priority *int   `json:"priority,omitempty"`
	Source   string `json:"source,omitempty"`
	Message  string `json:"message"`
}

// Log is the end of a unit's or a container's log.
type Log struct {
	Scope     string `json:"scope"`
	Unit      string `json:"unit,omitempty"`
	Container string `json:"container,omitempty"`
	Truncated bool   `json:"truncated"`
	Lines     []Line `json:"lines"`
}

// MaxLines is the most lines a log gives.
const MaxLines = 2000

// UnitLogs is the end of a unit's journal, from since when it is not zero: the unit's own lines, and systemd's about it.
func (l Live) UnitLogs(ctx context.Context, name, unit string, lines int, since time.Time) (Log, error) {
	scope, err := l.scope(name)
	if err != nil {
		return Log{}, err
	}
	us, err := l.units(ctx, scope)
	if err != nil {
		return Log{}, err
	}
	known := false
	var names []string
	for _, u := range us {
		names = append(names, u.Unit)
		known = known || u.Unit == unit
	}
	if !known {
		return Log{}, notFound("%s has no unit %q: its units are %s", scope, unit, strings.Join(names, ", "))
	}
	args := []string{"--no-pager", "--output", "json", "--lines", fmt.Sprint(lines + 1)}
	if !since.IsZero() {
		args = append(args, "--since", since.Local().Format("2006-01-02 15:04:05"))
	}
	if scope == Root {
		args = append(args, "--unit", unit)
	} else {
		acct, err := l.account(ctx, scope)
		if err != nil {
			return Log{}, err
		}
		// an account's unit, as a reader of another user's journal finds it: its own lines, or systemd's about it
		args = append(args, "_UID="+acct.UID, "_SYSTEMD_USER_UNIT="+unit, "+", "_UID="+acct.UID, "USER_UNIT="+unit)
	}
	raw, err := l.N.RunCmd(ctx, node.Cmd{Name: "journalctl", Args: args, Raw: true})
	if err != nil {
		return Log{}, fmt.Errorf("journalctl: %v", err)
	}
	out := Log{Scope: scope, Unit: unit, Lines: []Line{}}
	sc := bufio.NewScanner(strings.NewReader(raw))
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var e map[string]json.RawMessage
		if json.Unmarshal(sc.Bytes(), &e) != nil {
			continue
		}
		out.Lines = append(out.Lines, journalLine(e))
	}
	if len(out.Lines) > lines {
		out.Truncated = true
		out.Lines = out.Lines[len(out.Lines)-lines:]
	}
	return out, nil
}

// journalLine is one journal entry as a line: its time, priority, source and message. A message journald keeps as bytes
// is read as text.
func journalLine(e map[string]json.RawMessage) Line {
	str := func(k string) string {
		var s string
		if json.Unmarshal(e[k], &s) == nil {
			return s
		}
		var b []byte
		if json.Unmarshal(e[k], &b) == nil {
			return string(b)
		}
		var ints []int
		if json.Unmarshal(e[k], &ints) == nil {
			buf := make([]byte, len(ints))
			for i, v := range ints {
				buf[i] = byte(v)
			}
			return string(buf)
		}
		return ""
	}
	l := Line{Source: str("SYSLOG_IDENTIFIER"), Message: strings.TrimRight(str("MESSAGE"), "\n")}
	var us int64
	if _, err := fmt.Sscan(str("__REALTIME_TIMESTAMP"), &us); err == nil && us > 0 {
		l.Time = time.UnixMicro(us).Format(time.RFC3339)
	}
	var p int
	if _, err := fmt.Sscan(str("PRIORITY"), &p); err == nil {
		l.Priority = &p
	}
	return l
}

// ContainerLogs is the end of a container's own output, from since when it is not zero: podman's, whatever its log
// driver.
func (l Live) ContainerLogs(ctx context.Context, name, container string, lines int, since time.Time) (Log, error) {
	cs, err := l.PS(ctx, name)
	if err != nil {
		return Log{}, err
	}
	known := false
	var names []string
	for _, c := range cs.Containers {
		names = append(names, c.Name)
		known = known || c.Name == container
	}
	if !known {
		return Log{}, notFound("%s has no container %q: its containers are %s", cs.Scope, container, strings.Join(names, ", "))
	}
	acct, err := l.account(ctx, cs.Scope)
	if err != nil {
		return Log{}, err
	}
	args := []string{"logs", "--timestamps", "--tail", fmt.Sprint(lines + 1)}
	if !since.IsZero() {
		args = append(args, "--since", since.UTC().Format(time.RFC3339))
	}
	raw, err := l.podman(ctx, acct, append(args, container)...)
	if err != nil {
		return Log{}, fmt.Errorf("podman logs: %v", err)
	}
	out := Log{Scope: cs.Scope, Container: container, Lines: []Line{}}
	for _, line := range strings.Split(strings.TrimRight(raw, "\n"), "\n") {
		if line == "" {
			continue
		}
		t, msg, ok := strings.Cut(line, " ")
		if !ok {
			t, msg = "", line
		}
		out.Lines = append(out.Lines, Line{Time: t, Message: msg})
	}
	if len(out.Lines) > lines {
		out.Truncated = true
		out.Lines = out.Lines[len(out.Lines)-lines:]
	}
	return out, nil
}

// Text writes a verb's answer as text, for a person: one line per thing.
func Text(v any) string {
	var b bytes.Buffer
	switch x := v.(type) {
	case NodeStatus:
		fmt.Fprintf(&b, "node %s, monkeydo %s; %s is %s (%s)\n", x.Node, x.Monkeydo, x.Sync.Unit, x.Sync.Active, x.Sync.Result)
		if x.Tick != nil {
			fmt.Fprintf(&b, "last tick %s at %s, ok %v, failed lanes: %s\n", x.Tick.Rev, x.Tick.At, x.Tick.OK, strings.Join(x.Tick.FailedLanes, ", "))
			for _, r := range x.Tick.Releases {
				fmt.Fprintf(&b, "release %s %s\t%s\trevision %s\tsource %s\tchanged %v\n", r.App, r.Build, r.Digest, dash(r.Revision), dash(r.Source), r.Changed)
			}
		}
		for _, s := range x.Scopes {
			fmt.Fprintf(&b, "%s\t%d units\t%d active\t%d failed\t%d not installed\n", s.Scope, s.Units, s.Active, s.Failed, s.NotInstalled)
		}
	case ScopeStatus:
		for _, lane := range x.Tick {
			for _, f := range lane.Failed {
				fmt.Fprintf(&b, "last tick: %s: %s failed at %s: %s\n", lane.Lane, f.Thing, f.Step, f.Reason)
			}
		}
		for _, u := range x.Units {
			fmt.Fprintf(&b, "%s\t%s/%s\t%s\tdeclared %v installed %v\trestarts %d\n", u.Unit, u.Active, u.Sub, u.Result, u.Declared, u.Installed, u.Restarts)
		}
	case Containers:
		for _, c := range x.Containers {
			fmt.Fprintf(&b, "%s\t%s\texit %d\tunit %s\t%s\n", c.Name, c.State, c.ExitCode, c.Unit, c.Image)
		}
		for _, p := range x.Pods {
			fmt.Fprintf(&b, "pod %s\t%s\tunit %s\n", p.Name, p.State, p.Unit)
		}
	case Log:
		for _, l := range x.Lines {
			fmt.Fprintf(&b, "%s %s\n", l.Time, l.Message)
		}
	case Acted:
		fmt.Fprintf(&b, "%s %s: %s: %s\n", x.Scope, x.Unit, x.Outcome, x.Reason)
	case Removed:
		for _, a := range x.Results {
			fmt.Fprintf(&b, "%s %s: %s: %s\n", x.Scope, a.Name, a.Outcome, a.Reason)
		}
	}
	return b.String()
}

// Since is a --since a caller gives: an RFC 3339 time, or a duration (1h, 30m) back from now. Anything else is refused,
// so the tools under it never read a form of their own.
func Since(v string, now time.Time) (time.Time, error) {
	if v == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return t, nil
	}
	if d, err := time.ParseDuration(strings.TrimPrefix(v, "-")); err == nil && d > 0 {
		return now.Add(-d), nil
	}
	return time.Time{}, fmt.Errorf("--since %q: an RFC 3339 time (2026-12-08T14:00:00-08:00) or a duration back from now (1h, 30m)", v)
}

// dash is v, or "-" when it is empty, so a column of text stays a column.
func dash(v string) string {
	if v == "" {
		return "-"
	}
	return v
}
