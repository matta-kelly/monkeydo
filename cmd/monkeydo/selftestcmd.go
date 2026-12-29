package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/matta-kelly/monkeydo/lanes/containers"
	"github.com/matta-kelly/monkeydo/node"
)

// selfTestMetric is the file Alloy's textfile collector reads, and the names in it: <name>_ok, and
// <name>_last_success_timestamp_seconds, with the Podman version it ran against as a label.
const selfTestPrefix = "monkeydo_selftest"

// euid is the user the process runs as: os.Geteuid, which a test sets to run as anyone.
var euid = os.Geteuid

var lastSuccess = regexp.MustCompile(`(?m)^` + selfTestPrefix + `_last_success_timestamp_seconds(?:\{[^}]*\})? (\S+)$`)

// selfTestVerb runs the readiness gate's cases on this node's Podman (containers.SelfTest), in an account's rootless
// Podman, and writes what it found as metrics. A failed case is a finding, not a failed run: it exits 1 and the metric
// says which case; 2 is a run that could not begin or could not write.
func selfTestVerb(args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("monkeydo selftest", flag.ContinueOnError)
	fl.SetOutput(stderr)
	account := fl.String("account", "selftest", "the account whose rootless Podman runs the throwaway pods; nothing else of Quadlets may be in its folder")
	textfile := fl.String("textfile", "", "write the metrics to this file (atomically), for Alloy's textfile collector")
	state := fl.String("state", "/var/lib/monkeydo", "where monkeydo keeps its locks")
	if err := fl.Parse(args); err != nil {
		return 2
	}
	if euid() != 0 {
		fmt.Fprintln(stderr, "monkeydo: selftest runs as root: it reaches the account as the tick does")
		return 2
	}
	// one self-test at a time. It takes no lock of the tick's: it never touches the system's folder, so a tick runs beside it
	if err := os.MkdirAll(*state, 0o755); err != nil {
		fmt.Fprintf(stderr, "monkeydo: %v\n", err)
		return 2
	}
	lock, err := os.OpenFile(filepath.Join(*state, "selftest.lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		fmt.Fprintf(stderr, "monkeydo: %v\n", err)
		return 2
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		fmt.Fprintln(stderr, "monkeydo: another self-test is running")
		return 2
	}

	n := node.Real{Root: "/", Limit: 2 * time.Minute}
	ctx := context.Background()
	podman, err := n.Run(ctx, "podman", "version", "--format", "{{.Client.Version}}")
	if err != nil {
		fmt.Fprintf(stderr, "monkeydo: selftest: podman: %v\n", err)
		return 2
	}
	cases, err := containers.SelfTest(ctx, containers.SelfTestConfig{Node: n, Account: *account, Log: stdout})
	if err != nil {
		// could not begin: that is a finding about the node, recorded as a case of its own
		fmt.Fprintf(stdout, "selftest: %s: FAIL: %v\n", containers.CaseSetup, err)
		cases = []containers.Case{{Name: containers.CaseSetup, Detail: err.Error()}}
	}
	ok := true
	for _, c := range cases {
		ok = ok && c.OK
	}
	fmt.Fprintf(stdout, "selftest: podman %s: %d cases, ok %v\n", strings.TrimSpace(podman), len(cases), ok)
	if *textfile != "" {
		prev := 0.0
		if old, err := os.ReadFile(*textfile); err == nil {
			if m := lastSuccess.FindSubmatch(old); m != nil {
				prev, _ = strconv.ParseFloat(string(m[1]), 64)
			}
		}
		if err := writeAtomic(*textfile, selfTestMetrics(strings.TrimSpace(podman), cases, time.Now(), prev)); err != nil {
			fmt.Fprintf(stderr, "monkeydo: selftest: the metrics were not written: %v\n", err)
			return 2
		}
	}
	if !ok {
		return 1
	}
	return 0
}

// selfTestMetrics are the self-test's metrics in the Prometheus text format: whether every case passed, when the last
// self-test that did pass ended (kept from the file before when this one did not), and each case, all with the Podman
// version it ran against.
func selfTestMetrics(podman string, cases []containers.Case, now time.Time, prevSuccess float64) string {
	ok, last := 1, prevSuccess
	for _, c := range cases {
		if !c.OK {
			ok = 0
		}
	}
	if ok == 1 {
		last = float64(now.Unix())
	}
	label := fmt.Sprintf(`podman=%q`, podman)
	var b strings.Builder
	fmt.Fprintf(&b, "# HELP %s_ok 1 when every case of the last self-test of the readiness gate passed, 0 when one failed\n# TYPE %s_ok gauge\n%s_ok{%s} %d\n", selfTestPrefix, selfTestPrefix, selfTestPrefix, label, ok)
	fmt.Fprintf(&b, "# HELP %s_last_success_timestamp_seconds the Unix time the last self-test that passed ended\n# TYPE %s_last_success_timestamp_seconds gauge\n%s_last_success_timestamp_seconds{%s} %d\n", selfTestPrefix, selfTestPrefix, selfTestPrefix, label, int64(last))
	fmt.Fprintf(&b, "# HELP %s_case_ok 1 when a case of the last self-test passed, 0 when it failed\n# TYPE %s_case_ok gauge\n", selfTestPrefix, selfTestPrefix)
	for _, c := range cases {
		v := 0
		if c.OK {
			v = 1
		}
		fmt.Fprintf(&b, "%s_case_ok{case=%q,%s} %d\n", selfTestPrefix, c.Name, label, v)
	}
	return b.String()
}

// writeAtomic writes data to path through path.tmp and a rename, so a reader never sees half of it.
func writeAtomic(path, data string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(path+".tmp", []byte(data), 0o644); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}
