package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/matta-kelly/monkeydo/engine"
	"github.com/matta-kelly/monkeydo/node"
)

// eventIdentifier is the journal identifier of the tick's events. Alloy gives a line with it the Loki label
// source="monkeydo".
const eventIdentifier = "monkeydo"

// logRetention is how long the output of a failed tick is kept: as long as Loki keeps the line that points to it
// (retention_period in dazoo's nodes/immutable/zookeeper/loki/loki.yaml).
const logRetention = 30 * 24 * time.Hour

// tickRun is one tick as it ran: when, where, on what commit, and its output.
type tickRun struct {
	root, state, node string // --root, --state, and the node's name: the last part of --node
	commit            string // the checkout's full commit
	commitErr         error  // why it could not be read
	start             time.Time
	output            *bytes.Buffer // what the engine said during the tick, and nothing else
}

// events writes the tick's change_event lines to the journal, for Loki, each when it is true: an app's when its change
// ends, and the tick's total at its end. For a failure it keeps the tick's output so far in the file the line's log_ref
// names. It never fails the tick: what it cannot write it says on stderr. A root that is not "/" has no journal, and says
// nothing.
type events struct {
	t      tickRun
	facts  engine.TickFacts
	j      *node.Journal // nil: nothing is written
	stderr io.Writer
}

func openEvents(t tickRun, stderr io.Writer) *events {
	e := &events{t: t, stderr: stderr, facts: engine.TickFacts{Node: t.node, Commit: t.commit, Start: t.start}}
	j, err := node.OpenJournal(t.root)
	if err != nil {
		if t.root == "/" {
			fmt.Fprintf(stderr, "monkeydo: no journal, so the tick's deployed events are not written: %v\n", err)
		}
		return e
	}
	if t.commitErr != nil {
		defer j.Close()
		fmt.Fprintf(stderr, "monkeydo: the checkout's commit cannot be read, so the tick's deployed events are not written: %v\n", t.commitErr)
		return e
	}
	e.j = j
	return e
}

func (e *events) close() {
	if e.j != nil {
		defer e.j.Close()
	}
}

// app writes the line of a change that ended, when it deployed an app or failed to change one.
func (e *events) app(a engine.Applied) {
	if e.j == nil {
		return
	}
	if a.App != "" && a.Failure != nil {
		e.keep()
	}
	if line, ok := e.facts.App(a); ok {
		e.write(line)
	}
}

// total writes the tick's own line.
func (e *events) total(res engine.Result, end time.Time) {
	if e.j == nil {
		return
	}
	e.facts.End = end
	if !res.OK() {
		e.keep()
	}
	e.write(res.Total(e.facts))
}

// keep keeps the tick's output so far where log_ref says it is.
func (e *events) keep() {
	path, err := filepath.Abs(filepath.Join(e.t.state, "logs", e.facts.Run()+".log"))
	if err == nil {
		err = keepLog(path, e.t.output.Bytes(), time.Now())
	}
	if err != nil {
		e.say("the failed tick's output is not kept", err)
		return
	}
	e.facts.LogRef = e.t.node + ":" + path
}

func (e *events) write(ev engine.Event) {
	line, err := json.Marshal(ev)
	if err == nil {
		prio := 6
		if ev.Verdict != engine.Pass {
			prio = 3
		}
		err = e.j.Write(eventIdentifier, prio, string(line))
	}
	if err != nil {
		e.say("a deployed event is not written", err)
	}
}

func (e *events) say(what string, err error) {
	stderr := e.stderr
	fmt.Fprintf(stderr, "monkeydo: %s: %v\n", what, err)
}

// keepLog writes a failed tick's output at path (mode 0600, as the tick's status is) and removes the outputs of ticks
// older than the retention.
func keepLog(path string, output []byte, now time.Time) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(path, output, 0o600); err != nil {
		return err
	}
	old, _ := filepath.Glob(filepath.Join(dir, "*.log"))
	for _, f := range old {
		if info, err := os.Stat(f); err == nil && now.Sub(info.ModTime()) > logRetention {
			_ = os.Remove(f)
		}
	}
	return nil
}

// nodeName is the node's name: its folder's last part, mutable/monkeybusiness -> monkeybusiness.
func nodeName(nodeDir string) string { return filepath.Base(nodeDir) }

// checkoutCommit is the checkout's full commit, read once for the tick: its status keeps the short form (shortRev), and
// its events the full one.
func checkoutCommit(dir string) (string, error) {
	out, err := exec.Command("git", "-C", dir, "rev-parse", "HEAD").Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// shortRev is a commit in the short form the tick's status shows: its first seven characters.
func shortRev(commit string) string {
	if len(commit) > 7 {
		return commit[:7]
	}
	return commit
}
