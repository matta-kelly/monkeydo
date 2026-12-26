// monkeydo keeps a node true to git: each tick it compares a dazoo checkout with the node, changes what differs, and
// puts back a change that fails its health check.
//
// Its verbs and flags are one list, help (live.go): monkeydo help prints it.
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/matta-kelly/monkeydo/engine"
	"github.com/matta-kelly/monkeydo/lanes/accounts"
	"github.com/matta-kelly/monkeydo/lanes/containers"
	"github.com/matta-kelly/monkeydo/lanes/files"
	"github.com/matta-kelly/monkeydo/lanes/packages"
	"github.com/matta-kelly/monkeydo/lanes/releases"
	"github.com/matta-kelly/monkeydo/lanes/secrets"
	unitlane "github.com/matta-kelly/monkeydo/lanes/units"
	"github.com/matta-kelly/monkeydo/node"
	"github.com/matta-kelly/monkeydo/units"
)

// version is set at build time: -ldflags "-X main.version=0.1.0".
var version = "dev"

// refuseUngated is the one setting that turns the lane's warnings into refusals: a .kube with no readiness gate (a
// livenessProbe and io.containers.sdnotify: healthy), and one with UserNS=auto that mounts a volume with no :U. Off,
// the lane says each one every tick and goes on. On, the scope changes nothing until git has every gate.
const refuseUngated = false

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, stdout, stderr io.Writer) int {
	began := time.Now()
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: monkeydo run|check|pins|status|ps|logs|restart|rm|selftest|version|help [flags] (monkeydo help)")
		return 2
	}
	switch args[0] {
	case "version":
		fmt.Fprintln(stdout, version)
		return 0
	case "help", "-h", "--help":
		fmt.Fprint(stdout, help)
		return 0
	case "status", "ps", "logs", "restart", "rm":
		return liveVerb(args, stdout, stderr, openNode)
	case "selftest":
		return selfTestVerb(args[1:], stdout, stderr)
	case "run", "check", "pins":
	default:
		fmt.Fprintf(stderr, "monkeydo: no command %q: run, check, pins, status, ps, logs, restart, rm, selftest, version or help\n", args[0])
		return 2
	}
	fl := flag.NewFlagSet("monkeydo "+args[0], flag.ContinueOnError)
	fl.SetOutput(stderr)
	checkout := fl.String("checkout", "", "the dazoo checkout")
	nodeDir := fl.String("node", "", "this node's folder under nodes/, e.g. mutable/monkeybusiness")
	root := fl.String("root", "/", "run: the folder that stands for /")
	state := fl.String("state", "/var/lib/monkeydo", "where monkeydo keeps its record")
	quadlet := fl.String("quadlet", "", "check: prove each render with this quadlet generator, as the node does")
	fetched := fl.String("releases", "", "check: an OCI image layout holding the releases monkeydo pins names, fetched before the check")
	textfile := fl.String("textfile", "", "run: where to write the units a node should have running, as metrics (default: monkeydo_units.prom in /var/lib/alloy/textfile under --root, when that folder is there; none: nowhere)")
	laneList := fl.String("lanes", "files", "the lanes to run: accounts, files, packages, releases, secrets, containers, units. They run in that order, whatever order they are listed in")
	if err := fl.Parse(args[1:]); err != nil {
		return 2
	}
	if *checkout == "" || *nodeDir == "" {
		fmt.Fprintln(stderr, "monkeydo: --checkout and --node are needed")
		return 2
	}
	src := engine.Source{Checkout: *checkout, Node: *nodeDir}

	if args[0] == "pins" {
		lines, err := pins(src)
		if err != nil {
			fmt.Fprintf(stderr, "monkeydo: pins %s: %v\n", *nodeDir, err)
			return 1
		}
		for _, l := range lines {
			fmt.Fprintln(stdout, l)
		}
		return 0
	}

	if args[0] == "check" {
		bad := false
		report := func(lane string, n int, err error) {
			if err != nil {
				fmt.Fprintf(stderr, "monkeydo: check %s: %s: %v\n", *nodeDir, lane, err)
				bad = true
				return
			}
			fmt.Fprintf(stdout, "monkeydo: check %s: %s: %d ok\n", *nodeDir, lane, n)
		}
		n, err := files.Check(src)
		report("files", n, err)
		pkgs, err := packages.Read(src)
		report("packages", len(pkgs), err)
		rels, err := releases.Read(src)
		report("releases", len(rels), err)
		accts, err := accounts.Read(src)
		report("accounts", len(accts), err)
		us, err := unitlane.Read(src)
		report("units", len(us), err)
		n, err = secrets.CheckFiles(src)
		report("secret files", n, err)
		n, err = secrets.CheckBao(src)
		report("openbao secrets", n, err)
		// each scope renders as its lane would install it on the node the commit makes (scratch.go): git's Quadlets,
		// and its apps' run files from their pinned releases and drop-ins
		made, done, serr := scratch(context.Background(), src, *fetched)
		defer done()
		if serr != nil {
			report("node", 0, fmt.Errorf("the node the commit makes: %v", serr))
		}
		for _, a := range append([]string{""}, containers.Accounts(src)...) {
			if serr != nil {
				break // no scope renders on a node the commit could not make
			}
			lane := containers.Lane{Node: made, Account: a, RefuseUngated: refuseUngated}
			// what the lane would install, apps included: its refusal is the scope's, and its units are the ones it
			// writes
			quads, err := lane.Install(context.Background(), src)
			if errors.Is(err, containers.ErrNothingToInstall) {
				err = fmt.Errorf("renders no unit file, which the lane refuses: applying it would remove every unit")
			}
			if err == nil && *quadlet != "" {
				// proved where the clause says, and never in place of the one before it
				if gen, aerr := filepath.Abs(*quadlet); aerr != nil {
					err = aerr
				} else {
					err = lane.Prove(context.Background(), gen, quads)
				}
			}
			// the scope's line counts the units it writes; the system's counts its own folder alone, as it always
			// did, its apps' units being the apps line's to count
			if a == "" {
				quads, _ = containers.Render(src, "")
			}
			if err == nil {
				// the same lines a tick says: a warning, or the refusal when the setting is on
				var lines []string
				if lines, err = lane.Gaps(context.Background(), src); err == nil {
					for _, line := range lines {
						fmt.Fprintf(stdout, "monkeydo: check %s: %s: warning: %s\n", *nodeDir, lane.Name(), line)
					}
					if refuseUngated && len(lines) > 0 {
						err = fmt.Errorf("refused, since a deploy that cannot serve reads pass: %d lines above", len(lines))
					}
				}
			}
			report(lane.Name(), containers.Units(quads), err)
		}
		n, err = containers.CheckApps(src)
		report("apps", n, err)
		if bad {
			return 1
		}
		return 0
	}

	// what the engine says, and what the lanes warn of, is shown and kept: a failed tick's output is the file its events
	// point to
	var output bytes.Buffer
	tickLog := io.MultiWriter(stdout, &output)
	n := node.Real{Root: *root}
	// the tick's time for restarts: what dazoo-sync.service gives it, less what the rest of the tick needs
	budget := containers.TickBudget(src, began)
	known := map[string]engine.Lane{"files": files.Lane{Node: n, Window: units.Default}, "packages": packages.Lane{Node: n}, "releases": releases.Lane{Node: n, Apps: containers.AppReleases(src)},
		"accounts": accounts.Lane{Node: n}, "units": unitlane.Lane{Node: n, Window: units.Default},
		"secrets": secrets.Lane{Node: n, Window: units.Default}, "containers": containers.Lane{Node: n, Window: units.Default, Warn: tickLog, RefuseUngated: refuseUngated, Budget: budget}}
	names := strings.Split(*laneList, ",")
	for i, name := range names {
		names[i] = strings.TrimSpace(name)
		if _, ok := known[names[i]]; !ok {
			fmt.Fprintf(stderr, "monkeydo: no lane %q: accounts, files, packages, releases, secrets, containers or units\n", names[i])
			return 2
		}
	}
	names = inOrder(names)

	// One tick at a time: a second run waits for none, it stops.
	if err := os.MkdirAll(*state, 0o755); err != nil {
		fmt.Fprintf(stderr, "monkeydo: %v\n", err)
		return 2
	}
	lock, err := os.OpenFile(filepath.Join(*state, "lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		fmt.Fprintf(stderr, "monkeydo: %v\n", err)
		return 2
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		fmt.Fprintln(stderr, "monkeydo: another tick is running")
		return 2
	}
	rec, err := engine.LoadRecord(filepath.Join(*state, "record.json"))
	if err != nil {
		fmt.Fprintf(stderr, "monkeydo: the record: %v\n", err)
		return 2
	}
	var lanes []engine.Lane
	for _, name := range names {
		lanes = append(lanes, known[name])
		if name == "containers" {
			// then each account's Quadlets, each its own lane: an account with a folder in git, and one whose folder
			// left git while the record holds what its lane made
			for _, a := range containers.Scopes(src, rec.Lanes()) {
				lanes = append(lanes, containers.Lane{Node: n, Window: units.Default, Account: a, Warn: tickLog, RefuseUngated: refuseUngated, Budget: budget})
			}
		}
	}
	// its deployed events, for Loki: each app's when its change ends, so a tick that is ended later has said it
	commit, commitErr := checkoutCommit(*checkout) // a checkout that is no git repo (a test's) has none
	said := openEvents(tickRun{root: *root, state: *state, node: nodeName(*nodeDir), commit: commit, commitErr: commitErr, start: time.Now(), output: &output}, stderr)
	defer said.close()
	res := engine.Run(context.Background(), src, lanes, rec, tickLog, said.app)
	end := time.Now()
	if err := rec.Save(); err != nil {
		fmt.Fprintf(stderr, "monkeydo: the record: %v\n", err)
		return 2
	}
	// the tick's status, beside the record: what a reader learns why a thing is not on the node from
	if err := engine.SaveTick(filepath.Join(*state, "tick.json"), res.Tick(end, version, shortRev(commit))); err != nil {
		fmt.Fprintf(stderr, "monkeydo: the tick's status: %v\n", err)
		return 2
	}
	// the units it keeps and what systemd says of them, for the alert on a unit that is not running
	writeExpected(context.Background(), n, src, rec, *root, *textfile, stderr)
	said.total(res, end)
	if !res.OK() {
		return 1
	}
	return 0
}

// laneOrder is the order the lanes run in, and each lane needs the ones before it:
//   - accounts first: a group or a user is what a file's owner (a tmpfiles folder) and a secret's account name
//   - files: the config a package, a release or a service reads, and the unit files that units starts
//   - packages: the programs that releases, secrets and containers run with
//   - releases: the programs and each app's Quadlets, which containers renders
//   - secrets: the values a container claims, so they exist when its unit starts
//   - containers: the Quadlets that a timer in units can fire
//   - units last: a timer needs a loaded unit, so the files and containers it fires are in place
var laneOrder = []string{"accounts", "files", "packages", "releases", "secrets", "containers", "units"}

// inOrder is the named lanes, each once, in laneOrder: the order a node's list is written in never matters.
func inOrder(names []string) []string {
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	var out []string
	for _, n := range laneOrder {
		if want[n] {
			out = append(out, n)
		}
	}
	return out
}
