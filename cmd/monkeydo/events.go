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
	start, end        time.Time
	output            *bytes.Buffer // what the engine said during the tick, and nothing else
}

// publish writes the tick's change_event lines to the journal (engine.Result.Events, one line each, for Loki), and,
// for a tick that failed, keeps its output in the file the lines' log_ref names. It never fails the tick: what it
// cannot write it says on stderr. A root that is not "/" has no journal, and says nothing.
func publish(res engine.Result, t tickRun, stderr io.Writer) {
	j, err := node.OpenJournal(t.root)
	if err != nil {
		if t.root == "/" {
			fmt.Fprintf(stderr, "monkeydo: no journal, so the tick's deployed events are not written: %v\n", err)
		}
		return
	}
	defer j.Close()
	if t.commitErr != nil {
		fmt.Fprintf(stderr, "monkeydo: the checkout's commit cannot be read, so the tick's deployed events are not written: %v\n", t.commitErr)
		return
	}
	facts := engine.TickFacts{Node: t.node, Commit: t.commit, Start: t.start, End: t.end}
	if !res.OK() {
		abs, err := filepath.Abs(filepath.Join(t.state, "logs", facts.Run()+".log"))
		if err == nil {
			err = keepLog(abs, t.output.Bytes(), t.end)
		}
		if err != nil {
			fmt.Fprintf(stderr, "monkeydo: the failed tick's output is not kept: %v\n", err)
		} else {
			facts.LogRef = t.node + ":" + abs
		}
	}
	for _, e := range res.Events(facts) {
		line, err := json.Marshal(e)
		if err == nil {
			prio := 6
			if e.Verdict != engine.Pass {
				prio = 3
			}
			err = j.Write(eventIdentifier, prio, string(line))
		}
		if err != nil {
			fmt.Fprintf(stderr, "monkeydo: a deployed event is not written: %v\n", err)
		}
	}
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
