// Package containers is the lane for a node's Quadlets: the .container, .network, .volume, .image, .pod, .kube and
// .build files git has for one scope, rendered with the node's DOMAIN. The system's come from nodes/<node>/ (users/
// and users/ aside) into /etc/containers/systemd; an account's from nodes/<node>/users/<account>/ (apps/ aside) into
// the account's ~/.config/containers/systemd, run by its own systemd. Either folder also has its apps' run files and
// the node's drop-ins for them (apps.go). The lane owns the folder whole: a file there that git lacks is stopped and
// removed. An account whose folder leaves git keeps its lane while the record holds anything of it (Scopes): each of
// its units is stopped and each file removed, as for a file that leaves a folder git still has. Its data stays: the
// lane never removes a volume, a secret, an image or a network from Podman.
//
// Before anything changes, the render is proved: no placeholder left, something rendered, and Podman's generator
// accepts it (Validate, with the generator the node has). A check outside the lane proves it with the generator it
// is given instead (Prove), since that generator is the check's own binary, not a file on the node. Then each file
// that moved is written, systemd reloads, and its unit restarts and must settle; one that does not is put back
// alone. Builds go first, then the containers that use a build that changed, then the rest.
//
// A job (units.Job: a oneshot with no [Install]) is a container its timer starts, as a CronJob is to a Deployment: a
// change writes its file and reloads, and its next run takes the change. The lane never starts or restarts one.
//
// In an account's home, every read and write is the account's own (runuser): the account controls its home, so a link
// there would turn a root write into a write anywhere.
package containers

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/matta-kelly/monkeydo/engine"
	"github.com/matta-kelly/monkeydo/lanes/releases"
	unitlane "github.com/matta-kelly/monkeydo/lanes/units"
	"github.com/matta-kelly/monkeydo/node"
	"github.com/matta-kelly/monkeydo/units"
)

// kinds are the Quadlet files, and the suffix each one's unit name takes.
var kinds = map[string]string{
	".container": "", ".network": "-network", ".volume": "-volume", ".image": "-image", ".pod": "-pod", ".kube": "", ".build": "-build",
}

// restarted are the kinds whose unit a change restarts: the others take effect when a unit that uses them starts.
var restarted = map[string]bool{".container": true, ".network": true, ".volume": true, ".build": true, ".kube": true}

// data is whether a file is a .kube's Kubernetes YAML (Yaml=, ConfigMap=): a file of its unit, never a unit of its
// own. Only an app's release has one.
func data(file string) bool { return filepath.Ext(file) == ".yaml" }

var placeholder = regexp.MustCompile(`^[^#]*\$\{[A-Za-z_]`)

// Lane is the containers lane for one scope on one node: the system's, or Account's.
type Lane struct {
	Node    node.Node
	Window  units.Window
	Account string   // "" is the system
	Target  string   // the system's folder; default /etc/containers/systemd
	Quadlet []string // the generator, first found on the node; default Podman's two places
	// Budget is the tick's time for restarts, shared by the containers lanes of the node; nil is no limit
	Budget *Budget
	// gapsAllowed lets a .kube whose deploy the gate does not hold (gaps) through. It is the self-test's alone, which
	// plays such a pod to prove what the gate replaces. Every other lane refuses the scope (Plan)
	gapsAllowed bool
}

// Name is "containers" for the system, "containers@<account>" for an account.
func (l Lane) Name() string {
	if l.Account != "" {
		return "containers@" + l.Account
	}
	return "containers"
}

func (l Lane) defaults() Lane {
	if l.Target == "" {
		l.Target = "/etc/containers/systemd"
	}
	if len(l.Quadlet) == 0 {
		l.Quadlet = []string{"/usr/libexec/podman/quadlet", "/usr/lib/systemd/system-generators/podman-system-generator"}
	}
	return l
}

// Accounts are the accounts with Quadlets of their own in git: the folders under nodes/<node>/users/.
func Accounts(src engine.Source) []string {
	entries, _ := os.ReadDir(filepath.Join(src.Checkout, "nodes", src.Node, "users"))
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out
}

// Scopes are the accounts a tick runs a lane for: each with a folder in git, and each the record holds a containers lane
// for (recorded, the record's lane names), so an account whose folder left git has its units stopped and its files
// removed.
func Scopes(src engine.Source, recorded []string) []string {
	seen := map[string]bool{}
	for _, a := range Accounts(src) {
		seen[a] = true
	}
	for _, lane := range recorded {
		if a, ok := strings.CutPrefix(lane, "containers@"); ok && a != "" {
			seen[a] = true
		}
	}
	out := make([]string, 0, len(seen))
	for a := range seen {
		out = append(out, a)
	}
	sort.Strings(out)
	return out
}

// inGit is whether git has the account's folder. Only a folder that is not there is false: any other error is raised.
func inGit(src engine.Source, account string) (bool, error) {
	info, err := os.Stat(filepath.Join(src.Checkout, "nodes", src.Node, "users", account))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return info.IsDir(), nil
}

// Render is a scope's Quadlets as git has them, by file name, with $DOMAIN and ${DOMAIN} filled in from the node's
// vars.env. account "" renders the system's. It refuses a placeholder left over outside a comment: a value only the
// build has, which the node cannot fill.
func Render(src engine.Source, account string) (map[string][]byte, error) {
	nodeDir := filepath.Join(src.Checkout, "nodes", src.Node)
	dir := nodeDir
	if account != "" {
		dir = filepath.Join(nodeDir, "users", account)
	}
	domain := ""
	if vars, err := os.ReadFile(filepath.Join(nodeDir, "vars.env")); err == nil {
		for _, line := range strings.Split(string(vars), "\n") {
			if v, ok := strings.CutPrefix(strings.TrimSpace(line), "DOMAIN="); ok {
				domain = v
			}
		}
	}
	out := map[string][]byte{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if account == "" && p == filepath.Join(nodeDir, "users") {
				return fs.SkipDir
			}
			// an app's folder is its drop-ins, which only renderApps reads
			if p == filepath.Join(dir, "apps") {
				return fs.SkipDir
			}
			return nil
		}
		if _, ok := kinds[filepath.Ext(p)]; !ok {
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		s := strings.ReplaceAll(string(data), "${DOMAIN}", domain)
		s = strings.ReplaceAll(s, "$DOMAIN", domain)
		for i, line := range strings.Split(s, "\n") {
			if placeholder.MatchString(line) {
				return fmt.Errorf("%s line %d has a placeholder the node cannot fill: %s", filepath.Base(p), i+1, strings.TrimSpace(line))
			}
		}
		if _, dup := out[filepath.Base(p)]; dup {
			return fmt.Errorf("two files named %s", filepath.Base(p))
		}
		out[filepath.Base(p)] = []byte(s)
		return nil
	})
	return out, err
}

// base is the Quadlet file a path is for: the file itself, or the file a drop-in (<file>.d/<name>.conf) is for.
func base(file string) string {
	if dir, _, ok := strings.Cut(file, "/"); ok {
		return strings.TrimSuffix(dir, ".d")
	}
	return file
}

// dropIn is whether a path is a drop-in, not a Quadlet file.
func dropIn(file string) bool { return strings.Contains(file, "/") }

// Unit is the systemd unit a Quadlet file makes, or the unit of the file a drop-in is for.
func Unit(file string) string {
	file = base(file)
	ext := filepath.Ext(file)
	return strings.TrimSuffix(file, ext) + kinds[ext] + ".service"
}

// rank orders the files a tick writes: builds and a .kube's YAML, then networks, volumes, drop-ins and the rest, then
// containers and .kube files, so a unit starts with its drop-ins and its YAML in place.
func rank(file string) int {
	if dropIn(file) {
		return 1
	}
	if data(file) {
		return 0
	}
	switch filepath.Ext(file) {
	case ".build":
		return 0
	case ".container", ".kube":
		return 2
	}
	return 1
}

// ErrNothingToInstall is a scope the lane would empty: it refuses it, since applying it would remove every unit.
var ErrNothingToInstall = errors.New("renders no unit file: applying it would remove every unit")

// Units is how many units a render makes: a drop-in is part of its unit's file, never a unit of its own.
func Units(want map[string][]byte) int {
	units := map[string]bool{}
	for name := range want {
		if !data(name) {
			units[Unit(name)] = true
		}
	}
	return len(units)
}

// Install is what the lane would install for its scope, by file name: git's Quadlets with $DOMAIN filled in, and each
// app's run files and drop-ins beside them. It refuses a scope that would install nothing, since applying it would
// remove every unit. nil is an account not on the node yet, which no tick applies.
func (l Lane) Install(ctx context.Context, src engine.Source) (map[string][]byte, error) {
	want, _, _, err := l.install(ctx, src)
	return want, err
}

// install is Install, with the scope it rendered for (nil for an account not on the node yet) and the app release each
// of its apps' files and drop-ins belongs to.
func (l Lane) install(ctx context.Context, src engine.Source) (map[string][]byte, scope, map[string]engine.AppRef, error) {
	l = l.defaults()
	sc, err := l.scope(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	if sc == nil {
		return nil, nil, nil, nil
	}
	want, err := Render(src, l.Account)
	if err != nil {
		return nil, sc, nil, err
	}
	there := func(file string) bool { _, ok, err := sc.read(ctx, file); return ok || err != nil }
	owners, err := renderApps(l.Node, src, l.Account, there, want)
	if err != nil {
		return nil, sc, nil, err
	}
	// a gated pod's probe sets how long its start may take: the lane adds what systemd's default lacks
	if err := timeouts(want, owners); err != nil {
		return nil, sc, nil, err
	}
	if len(want) == 0 {
		return nil, sc, nil, fmt.Errorf("%s: %w", l.Name(), ErrNothingToInstall)
	}
	return want, sc, owners, nil
}

// Refused begins the error of a scope with a gap: what a tick says in its reason, and `monkeydo check` after its lines.
const Refused = "refused, since a deploy that cannot serve reads pass"

// Gaps are the lines of what the render lacks of the readiness gate and of :U, and of each app run file that is not a
// .kube (see gaps). Any one refuses the scope.
func (l Lane) Gaps(ctx context.Context, src engine.Source) ([]string, error) {
	want, _, owners, err := l.install(ctx, src)
	if err != nil || want == nil {
		return nil, err
	}
	return gaps(want, owners, tickLimit(src))
}

// Plan proves the render, then names each file to remove, then each to write, builds first and containers last, then
// each unchanged container that uses a build that changed, and each container never started since boot. A job is
// written, never started. For an account whose folder left git, it names each file in the account's folder to remove.
func (l Lane) Plan(ctx context.Context, src engine.Source, owned []string) ([]engine.Change, []string, error) {
	l = l.defaults()
	if l.Account != "" {
		there, err := inGit(src, l.Account)
		if err != nil {
			return nil, nil, err
		}
		if !there {
			return l.retire(ctx, src, owned)
		}
	}
	want, sc, owners, err := l.install(ctx, src)
	if err != nil {
		return nil, nil, err
	}
	if want == nil {
		return nil, owned, nil // the account is not on the node yet: a later tick applies it
	}
	if err := l.Validate(ctx, want); err != nil {
		return nil, nil, err
	}
	lines, err := gaps(want, owners, tickLimit(src))
	if err != nil {
		return nil, nil, err
	}
	// a gap refuses the whole scope, which changes nothing until git has every gate: a deploy the gate does not hold
	// reads pass when its app cannot serve
	if len(lines) > 0 && !l.gapsAllowed {
		return nil, nil, fmt.Errorf("%s: %s", Refused, strings.Join(lines, "; "))
	}

	have, err := sc.list(ctx)
	if err != nil {
		return nil, nil, err
	}
	held := l.held(src)

	names := make([]string, 0, len(want))
	for name := range want {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		if rank(names[i]) != rank(names[j]) {
			return rank(names[i]) < rank(names[j])
		}
		return names[i] < names[j]
	})
	// deploys is whether an app is at another version than its files here: the tick deploys it. An app with a unit that git
	// declares stopped runs no version: its files are written, and it is deployed when the stop ends
	waits := map[string]bool{}
	for _, name := range names {
		if ref := owner(owners, name); ref != nil && held(name) {
			waits[ref.App] = true
		}
	}
	deploys := func(ref *engine.AppRef) bool {
		return !waits[ref.App] && releases.Running(l.Node, ref.App) != ref.Version
	}

	// a file that leaves an app with its new version is a part of that change, to go and to come back with the rest of the
	// app: any other file git lacks is removed first
	leaves := map[string][]engine.Change{}
	var gone []string
	unitFirst(have)
	for _, name := range have {
		if _, ok := want[name]; ok {
			continue
		}
		app := ""
		for _, ref := range owners {
			if deploys(&ref) && runningHas(l.Node, ref.App, base(name)) {
				app = ref.App
			}
		}
		if app == "" {
			gone = append(gone, name)
			continue
		}
		leaves[app] = append(leaves[app], &change{sc: sc, file: name, held: held(name)})
	}
	changes := l.removals(sc, gone, want, held)

	var paths []string
	moved := map[string]bool{}
	before := map[string]prior{} // what each moved file was, to put back
	var same []string
	for _, name := range names {
		paths = append(paths, sc.path(name))
		data, ok, err := sc.read(ctx, name)
		if err != nil {
			return nil, nil, err
		}
		if ref := owner(owners, name); ref != nil && !dropIn(name) && deploys(ref) && ok && bytes.Equal(data, want[name]) {
			// the new version's file is there and the app is not at that version: a tick was ended before it judged it. What
			// it was is the version that runs, so that is what an undo puts back
			f, had, err := node.Read(l.Node, filepath.Join(releaseDir, ref.App, "current", name))
			if err != nil {
				return nil, nil, err
			}
			data, ok = f.Data, had
		}
		if ok && bytes.Equal(data, want[name]) {
			same = append(same, name)
			continue
		}
		moved[name] = true
		before[name] = prior{data: data, had: ok}
	}
	// a unit is restarted once, after all its files are written, and an app is one change, whatever its units
	// (unitchange.go); a build a unit uses is its own unit's, and is put back with it if the unit does not settle
	var groups []engine.Change
	files := &sync.Mutex{}
	handled := map[string]bool{}
	grouped := map[string]bool{}
	byApp := map[string]*unitChange{}
	add := func(g *unitChange, name string) {
		g.write[name], g.back[name] = want[name], before[name]
		handled[name] = true
	}
	for _, main := range names {
		if dropIn(main) || data(main) || !restarted[filepath.Ext(main)] || units.Job(want[main]) || held(main) {
			continue
		}
		g := &unitChange{sc: sc, w: l.Window, file: main, app: owner(owners, main), budget: l.Budget, files: files, write: map[string][]byte{}, back: map[string]prior{}}
		restart := false
		if g.app != nil {
			if have := byApp[g.app.App]; have != nil {
				g = have
			}
		}
		if moved[main] {
			add(g, main)
			restart = true
		}
		for _, name := range names {
			if moved[name] && dropIn(name) && base(name) == main {
				add(g, name)
				restart = true
			}
		}
		for _, u := range uses(want[main], moved) {
			if data(u) {
				add(g, u)
			} else {
				g.back[u] = before[u]
			}
			restart = true
		}
		if !restart {
			continue
		}
		grouped[main] = true
		g.runs = append(g.runs, run{file: main, gate: gateFor(want, main)})
		if len(g.runs) > 1 {
			continue
		}
		groups = append(groups, g)
		if g.app != nil {
			byApp[g.app.App] = g
		}
	}
	// an app's new version is one change with every file of it that moved, a job's too, and moves current last. One that
	// moves no unit's file (an app of jobs alone, or a release that changed nothing a unit reads) has none to judge
	for _, name := range names {
		ref := owner(owners, name)
		if ref == nil || !deploys(ref) {
			continue
		}
		g := byApp[ref.App]
		if g == nil {
			g = &unitChange{sc: sc, w: l.Window, file: name, app: ref, budget: l.Budget, files: files, write: map[string][]byte{}, back: map[string]prior{}}
			byApp[ref.App] = g
			groups = append(groups, g)
		}
		g.leaves = leaves[ref.App]
		g.deploy = func() error { return releases.MakeCurrent(l.Node, ref.App, ref.Version) }
		if moved[name] && !handled[name] {
			add(g, name)
		}
	}
	// what moves for no unit that restarts is written, and nothing is restarted for it
	for _, name := range names {
		if moved[name] && !handled[name] {
			changes = append(changes, &change{sc: sc, file: name, keep: true, data: want[name], app: owner(owners, name)})
		}
	}
	changes = append(changes, groups...)
	for _, name := range same {
		if ext := filepath.Ext(name); dropIn(name) || (ext != ".container" && ext != ".kube") || units.Job(want[name]) || held(name) || grouped[name] {
			continue
		}
		if l.neverStarted(ctx, sc, Unit(name)) {
			changes = append(changes, &start{sc: sc, file: name, app: owner(owners, name)})
		}
	}
	return changes, paths, nil
}

// held is whether git declares the unit of a file stopped (units/stops.go): it is written, and never restarted or started,
// since the stop is the units lane's.
func (l Lane) held(src engine.Source) func(file string) bool {
	stopped := unitlane.StoppedSet(src)
	scope := unitlane.Root
	if l.Account != "" {
		scope = l.Account
	}
	return func(file string) bool { _, ok := stopped[scope+"/"+Unit(file)]; return ok }
}

// unitFirst sorts files so that a unit's own file leaves before its drop-ins and its YAML, each in name order.
func unitFirst(files []string) {
	sort.Slice(files, func(i, j int) bool {
		a, b := dropIn(files[i]) || data(files[i]), dropIn(files[j]) || data(files[j])
		if a != b {
			return b
		}
		return files[i] < files[j]
	})
}

// removals are the changes that remove each file the scope has and want lacks, each unit's own file first.
func (l Lane) removals(sc scope, have []string, want map[string][]byte, held func(string) bool) []engine.Change {
	var gone []string
	for _, name := range have {
		if _, ok := want[name]; !ok {
			gone = append(gone, name)
		}
	}
	unitFirst(gone)
	stays := map[string]string{}
	var changes []engine.Change
	for _, name := range gone {
		changes = append(changes, &change{sc: sc, file: name, held: held(name), stays: stays})
	}
	return changes
}

// retire is the plan for an account whose folder left git: git wants nothing in its folder, so each file there is
// stopped and removed as any file git lacks is. The ErrNothingToInstall guard is for a folder git still has; a folder that
// is gone is the declaration that the account runs no Quadlet. An account not on the node keeps what it owned.
func (l Lane) retire(ctx context.Context, src engine.Source, owned []string) ([]engine.Change, []string, error) {
	sc, err := l.scope(ctx)
	if err != nil {
		return nil, nil, err
	}
	if sc == nil {
		return nil, owned, nil
	}
	have, err := sc.list(ctx)
	if err != nil {
		return nil, nil, err
	}
	return l.removals(sc, have, nil, l.held(src)), nil, nil
}

// uses are the files that moved this tick and that a unit's file names: a container's Image= a build, or a .kube's
// Yaml= or ConfigMap= its YAML.
func uses(file []byte, moved map[string]bool) []string {
	var out []string
	for _, line := range strings.Split(string(file), "\n") {
		key, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok || !moved[v] {
			continue
		}
		if (key == "Image" && strings.HasSuffix(v, ".build")) || ((key == "Yaml" || key == "ConfigMap") && data(v)) {
			out = append(out, v)
		}
	}
	return out
}

// plays are the YAML files a .kube names.
func plays(file []byte) []string {
	var out []string
	for _, line := range strings.Split(string(file), "\n") {
		if key, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok && (key == "Yaml" || key == "ConfigMap") && data(v) {
			out = append(out, v)
		}
	}
	return out
}

// prior is a file as it was on the node before the tick wrote it.
type prior struct {
	data []byte
	had  bool
}

// Validate proves a render with Podman's generator, as the lane does before it changes anything. CI runs it with the
// generator of the node's Podman version.
func (l Lane) Validate(ctx context.Context, want map[string][]byte) error {
	return validate(ctx, l.Node, l.Quadlet, l.Account != "", want)
}

// Prove proves a render with the generator the check is given, never one the lane finds on the node: like Podman's own
// --dryrun, it runs at a path of the machine the check runs on, not under --root, and reads the node only through --root.
func (l Lane) Prove(ctx context.Context, gen string, want map[string][]byte) error {
	return runGenerator(ctx, node.Real{}, gen, l.Account != "", want)
}

// validate runs the first of the lane's generators there is on the node over want, as the account's render if user, and
// is an error when none is there to prove it.
func validate(ctx context.Context, n node.Node, quadlet []string, user bool, want map[string][]byte) error {
	gen := ""
	for _, q := range quadlet {
		if info, err := os.Stat(n.Path(q)); err == nil && !info.IsDir() {
			gen = n.Path(q)
			break
		}
	}
	if gen == "" {
		return fmt.Errorf("no quadlet generator on the node, so the render cannot be proved")
	}
	return runGenerator(ctx, n, gen, user, want)
}

// runGenerator runs gen, a path on n, over want, as the account's render if user: it drops a file it cannot read with
// no error of its own, so its --dryrun is the only proof a file makes a unit.
func runGenerator(ctx context.Context, n node.Node, gen string, user bool, want map[string][]byte) error {
	stage, err := os.MkdirTemp("", "monkeydo-quadlets-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	for name, data := range want {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(stage, name)), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(stage, name), data, 0o644); err != nil {
			return err
		}
	}
	args := []string{"--dryrun"}
	if user {
		args = []string{"-user", "--dryrun"}
	}
	out, err := n.RunCmd(ctx, node.Cmd{Name: gen, Args: args, Env: []string{"QUADLET_UNIT_DIRS=" + stage}, StderrOnly: true})
	if err != nil {
		return fmt.Errorf("quadlet refused the render: %s", reasons(out))
	}
	return nil
}

func (l Lane) neverStarted(ctx context.Context, sc scope, u string) bool {
	load, _ := sc.ctl()(ctx, units.Show, "-p", "LoadState", "--value", u)
	active, _ := sc.ctl()(ctx, units.IsActive, u)
	entered, _ := sc.ctl()(ctx, units.Show, "-p", "ActiveEnterTimestampMonotonic", "--value", u)
	return strings.TrimSpace(load) == "loaded" && strings.TrimSpace(active) == "inactive" && strings.TrimSpace(entered) == "0"
}

// owner is the app release a file or drop-in belongs to (owners is renderApps's), nil for dazoo's own Quadlets: an
// app's run files from its release, and git's drop-ins for them.
func owner(owners map[string]engine.AppRef, file string) *engine.AppRef {
	if ref, ok := owners[file]; ok {
		return &ref
	}
	return nil
}

// appRef is owner's answer as an engine.AppChange gives it.
func appRef(a *engine.AppRef) (engine.AppRef, bool) {
	if a == nil {
		return engine.AppRef{}, false
	}
	return *a, true
}

// change removes one file and stops its unit, or writes one that no unit restarts for. A file a unit restarts for is a
// unitChange's (unitchange.go).
type change struct {
	sc   scope
	file string
	keep bool
	data []byte
	app  *engine.AppRef
	held bool // its unit is declared stopped: it is never started here
	// stays is shared by the removals of a tick: each file of a unit that did not stop, and that unit. It keeps all its files
	stays map[string]string
}

func (c *change) Thing() string              { return c.sc.path(c.file) }
func (c *change) App() (engine.AppRef, bool) { return appRef(c.app) }
func (c *change) Owned() bool                { return c.keep }

func (c *change) reload(ctx context.Context) error {
	_, err := c.sc.ctl()(ctx, units.DaemonReload)
	return err
}

func (c *change) Fix(ctx context.Context) (engine.Undo, error) {
	before, had, err := c.sc.read(ctx, c.file)
	if err != nil {
		return nil, err
	}
	u := Unit(c.file)
	undo := func(ctx context.Context) error {
		if had {
			if err := c.sc.write(ctx, c.file, before); err != nil {
				return err
			}
			if err := c.reload(ctx); err != nil {
				return err
			}
			// a removal stopped the unit: it runs again, unless its timer starts it or git declares it stopped
			if !c.keep && restarted[filepath.Ext(c.file)] && !dropIn(c.file) && !units.Job(before) && !c.held {
				return units.Start(ctx, c.sc.ctl(), u)
			}
			return nil
		}
		var stopped error
		if !dropIn(c.file) && !data(c.file) {
			stopped = units.Stop(ctx, c.sc.ctl(), u)
		}
		// a drop-in's write makes its folder again: a removal takes the folder last, so the undo finds it gone
		if err := c.sc.remove(ctx, c.file); err != nil {
			return errors.Join(stopped, err)
		}
		return errors.Join(stopped, c.reload(ctx))
	}
	if !c.keep && (dropIn(c.file) || data(c.file)) {
		// a drop-in or a .kube's YAML that goes leaves its unit to its file: the file goes too, or changes, in the
		// same tick
		if unit := cmp.Or(c.stays[c.file], c.stays[base(c.file)]); unit != "" {
			return nil, fmt.Errorf("%s still runs and may need it", unit)
		}
		if err := c.sc.remove(ctx, c.file); err != nil {
			return undo, err
		}
		return undo, c.reload(ctx)
	}
	if !c.keep {
		// a unit whose file goes keeps running after a reload, so it is stopped first. One that does not stop keeps its
		// file, so the next tick finds it and tries again: a file that went would leave it running with nobody to know
		if err := units.Stop(ctx, c.sc.ctl(), u); err != nil {
			if c.stays != nil {
				c.stays[c.file] = u
				for _, file := range plays(before) {
					c.stays[file] = u
				}
			}
			return undo, err
		}
		if err := c.sc.remove(ctx, c.file); err != nil {
			return undo, err
		}
		if err := c.reload(ctx); err != nil {
			return undo, err
		}
		// a unit that did not stop cleanly is kept as failed with no file; that record is of a unit git no longer has
		_, _ = c.sc.ctl()(ctx, units.ResetFailed, u)
		return undo, nil
	}
	if err := c.sc.write(ctx, c.file, c.data); err != nil {
		return undo, err
	}
	return undo, c.reload(ctx)
}

// Healthy has nothing to watch: no unit was restarted.
func (c *change) Healthy(context.Context) error { return nil }

// gateFor is the gate of the .kube a path is, or is a drop-in of: zero for any other file. Its YAML was read when the
// render was proved, so an error here is a render that no longer reads, which has no gate.
func gateFor(want map[string][]byte, file string) Gate {
	file = base(file)
	if filepath.Ext(file) != ".kube" {
		return Gate{}
	}
	g, _ := gateOf(want, file)
	return g
}

// start starts a container's unit that is loaded and has never been active since boot: one whose start an earlier tick
// could not make, such as before its secret existed. The file is git's already.
type start struct {
	sc   scope
	file string
	app  *engine.AppRef
}

func (s *start) Thing() string              { return s.sc.path(s.file) }
func (s *start) App() (engine.AppRef, bool) { return appRef(s.app) }
func (s *start) Owned() bool                { return true }
func (s *start) Fix(ctx context.Context) (engine.Undo, error) {
	_, err := s.sc.ctl()(ctx, units.StartNoWait, Unit(s.file))
	return func(context.Context) error { return nil }, err
}
func (s *start) Healthy(context.Context) error { return nil }

// reasons are the generator's own error lines: not the units it printed, the files it loaded, or its warnings.
func reasons(out string) string {
	var lines []string
	for _, line := range strings.Split(out, "\n") {
		_, msg, ok := strings.Cut(line, "]: ")
		if !strings.HasPrefix(line, "quadlet-generator[") || !ok {
			continue
		}
		if strings.HasPrefix(msg, "Loading source unit file") || strings.HasPrefix(msg, "Warning:") {
			continue
		}
		lines = append(lines, msg)
	}
	if len(lines) == 0 {
		return strings.TrimSpace(out)
	}
	return strings.Join(lines, "; ")
}
