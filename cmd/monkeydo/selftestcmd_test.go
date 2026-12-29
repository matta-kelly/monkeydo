package main

import (
	"io"
	"strings"
	"testing"
	"time"

	"github.com/matta-kelly/monkeydo/lanes/containers"
)

func TestTheSelfTestsMetricsAreOkAndLastSuccessWithThePodmanVersion(t *testing.T) {
	now := time.Unix(1_797_000_000, 0)
	pass := []containers.Case{{Name: "gate-passes", OK: true}, {Name: "gate-fails-rolls-back", OK: true}}
	got := selfTestMetrics("5.4.2", pass, now, 5)
	for _, want := range []string{
		"monkeydo_selftest_ok{podman=\"5.4.2\"} 1\n",
		"monkeydo_selftest_last_success_timestamp_seconds{podman=\"5.4.2\"} 1797000000\n",
		"monkeydo_selftest_case_ok{case=\"gate-passes\",podman=\"5.4.2\"} 1\n",
		"monkeydo_selftest_case_ok{case=\"gate-fails-rolls-back\",podman=\"5.4.2\"} 1\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}

	// a case that failed: ok is 0, the case says so, and the last success is the one before
	fail := []containers.Case{{Name: "gate-passes", OK: true}, {Name: "gate-fails-rolls-back", Detail: "not rolled back"}}
	got = selfTestMetrics("5.4.3", fail, now, 1_796_000_000)
	for _, want := range []string{
		"monkeydo_selftest_ok{podman=\"5.4.3\"} 0\n",
		"monkeydo_selftest_last_success_timestamp_seconds{podman=\"5.4.3\"} 1796000000\n",
		"monkeydo_selftest_case_ok{case=\"gate-fails-rolls-back\",podman=\"5.4.3\"} 0\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}

	// the file is read back for the last success, whatever the label
	if m := lastSuccess.FindStringSubmatch(got); m == nil || m[1] != "1796000000" {
		t.Errorf("the last success is not read back: %v", m)
	}
}

func TestTheSelfTestRefusesToRunAsAnyoneButRoot(t *testing.T) {
	// a user who is not root, whoever runs the test: crate's check runs it as root
	was := euid
	euid = func() int { return 1000 }
	t.Cleanup(func() { euid = was })
	var stderr strings.Builder
	if got := run([]string{"selftest", "--state", t.TempDir()}, io.Discard, &stderr); got != 2 || !strings.Contains(stderr.String(), "runs as root") {
		t.Fatalf("exit %d: %s", got, stderr.String())
	}
}
