package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/matta-kelly/monkeydo/live"
	"github.com/matta-kelly/monkeydo/node"
	"github.com/matta-kelly/monkeydo/units"
)

// help is the one list of monkeydo's verbs and their flags.
const help = `monkeydo keeps a node true to git, and shows what runs on it now.

The tick:
  monkeydo run --checkout DIR --node mutable/<name> [--lanes files,...] [--root /] [--state /var/lib/monkeydo] [--textfile PATH|none]
  monkeydo check --checkout DIR --node mutable/<name> [--quadlet GENERATOR] [--releases OCI-LAYOUT]
  monkeydo pins --checkout DIR --node mutable/<name>
  monkeydo version

What runs now, read from the node's own checkout and state (as root; no verb takes a path):
  monkeydo status [<scope>] [--json]
      the node: the tick's unit, the last tick, and each scope's units counted. With a scope: the last tick's
      failures for it, and each unit, declared by git and installed by the tick, with its state
  monkeydo ps <scope> [--json]
      the scope's containers and pods, each with the unit that made it
  monkeydo logs <scope> <unit> [--lines N] [--since T] [--json]
  monkeydo logs <scope> --container <name> [--lines N] [--since T] [--json]
      the end of a unit's journal, or of a container's own output. --lines: 100, at most 2000. --since: an RFC 3339
      time, or a duration back from now (1h, 30m)

What runs now, acted on: reversible, and each refused while a tick runs (not_finished):
  monkeydo restart <scope> <unit> [--json]
      restart a unit the last tick installed, and judge it as a tick does: active after its window, never failed,
      no restart of its own. Not a job, a template, or the tick's own unit
  monkeydo rm <scope> <name>... [--json]
      remove each container or pod a unit of the scope made that does not run: its unit makes it again at its next
      start. Never a running one, one no unit made, a volume, an image, a secret or a network

The self-test of the readiness gate, as root (nightly, by a timer):
  monkeydo selftest [--account selftest] [--textfile PATH] [--state /var/lib/monkeydo]
      runs the gate's cases (a pod whose probe passes holds, one that fails is rolled back and a fail, an ungated pod is
      refused, a slow start gets its start timeout) on this node's Podman, in throwaway pods of the account's
      rootless Podman, which it removes. It prints each case, and with --textfile writes monkeydo_selftest_ok,
      monkeydo_selftest_last_success_timestamp_seconds and monkeydo_selftest_case_ok, each with the Podman version as a
      label. Exit status 1 is a failed case; it takes no lock of the tick's

  monkeydo help

A scope is root (the system's systemd and root's podman) or an account with Quadlets in git. With --json, each verb
prints one JSON object; an error is {"outcome": ..., "reason": ...}, and its reason says the next step.

Exit status: 0, done; 1, a lane refused or a change failed (run), or not_found, refused, not_finished or failed (a
verb); 2, usage.
`

// liveVerb runs a verb of what runs now: status, ps, logs, restart or rm. open is the node, which a test gives.
func liveVerb(args []string, stdout, stderr io.Writer, open func() (live.Live, error)) int {
	verb := args[0]
	fl := flag.NewFlagSet("monkeydo "+verb, flag.ContinueOnError)
	fl.SetOutput(stderr)
	asJSON := fl.Bool("json", false, "print one JSON object")
	lines := fl.Int("lines", 100, "logs: the last N lines, at most 2000")
	since := fl.String("since", "", "logs: an RFC 3339 time, or a duration back from now (1h, 30m)")
	container := fl.String("container", "", "logs: a container's own output, not a unit's journal")
	// flags and the scope, unit and the rest in any order
	var pos []string
	rest := args[1:]
	for {
		if err := fl.Parse(rest); err != nil {
			return 2
		}
		if fl.NArg() == 0 {
			break
		}
		pos = append(pos, fl.Arg(0))
		rest = fl.Args()[1:]
	}
	usage := func(msg string) int {
		fmt.Fprintf(stderr, "monkeydo %s: %s (monkeydo help)\n", verb, msg)
		return 2
	}
	if *lines < 1 || *lines > live.MaxLines {
		return usage(fmt.Sprintf("--lines %d: from 1 to %d", *lines, live.MaxLines))
	}
	from, err := live.Since(*since, time.Now())
	if err != nil {
		return usage(err.Error())
	}
	if verb != "logs" && (*since != "" || *container != "" || *lines != 100) {
		return usage("--lines, --since and --container are logs' flags")
	}
	ctx := context.Background()
	var do func(l live.Live) (any, error)
	switch {
	case verb == "status" && len(pos) == 0:
		do = func(l live.Live) (any, error) { return l.Status(ctx, version) }
	case verb == "status" && len(pos) == 1:
		do = func(l live.Live) (any, error) { return l.ScopeStatus(ctx, pos[0]) }
	case verb == "ps" && len(pos) == 1:
		do = func(l live.Live) (any, error) { return l.PS(ctx, pos[0]) }
	case verb == "logs" && len(pos) == 2 && *container == "":
		do = func(l live.Live) (any, error) { return l.UnitLogs(ctx, pos[0], pos[1], *lines, from) }
	case verb == "logs" && len(pos) == 1 && *container != "":
		do = func(l live.Live) (any, error) { return l.ContainerLogs(ctx, pos[0], *container, *lines, from) }
	case verb == "restart" && len(pos) == 2:
		do = func(l live.Live) (any, error) { return l.Restart(ctx, pos[0], pos[1], units.Default) }
	case verb == "rm" && len(pos) >= 2:
		do = func(l live.Live) (any, error) { return l.Remove(ctx, pos[0], pos[1:]) }
	default:
		return usage("wrong arguments")
	}
	l, err := open()
	if err != nil {
		return answer(stdout, stderr, *asJSON, nil, &live.Error{Outcome: "failed", Reason: err.Error()})
	}
	out, err := do(l)
	if r, ok := out.(live.Removed); ok && err == nil && !r.OK() {
		answer(stdout, stderr, *asJSON, out, nil)
		return 1 // a thing rm was given is not removed: each result says why
	}
	return answer(stdout, stderr, *asJSON, out, err)
}

// answer prints a verb's answer, or its error with the outcome, and is its exit status. An answer that could not be
// written is a failure, whatever the verb did: the caller has none.
func answer(stdout, stderr io.Writer, asJSON bool, out any, err error) int {
	code, werr := write(stdout, stderr, asJSON, out, err)
	if werr != nil {
		fmt.Fprintf(stderr, "monkeydo: failed: the answer could not be written: %v\n", werr)
		return 1
	}
	return code
}

// write writes the answer, and is the exit status it stands for.
func write(stdout, stderr io.Writer, asJSON bool, out any, err error) (int, error) {
	if err != nil {
		var e *live.Error
		if !errors.As(err, &e) {
			e = &live.Error{Outcome: "failed", Reason: err.Error()}
		}
		if asJSON {
			return 1, json.NewEncoder(stdout).Encode(e)
		}
		_, err := fmt.Fprintf(stderr, "monkeydo: %s: %s\n", e.Outcome, e.Reason)
		return 1, err
	}
	if asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return 0, enc.Encode(out)
	}
	_, werr := fmt.Fprint(stdout, live.Text(out))
	return 0, werr
}

// openNode is the machine this runs on.
func openNode() (live.Live, error) { return live.Open(node.Real{Root: "/"}) }
