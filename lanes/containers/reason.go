package containers

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/matta-kelly/monkeydo/node"
	"github.com/matta-kelly/monkeydo/units"
)

// A reason says what broke from the end of the unit's journal: the app's own last lines, as crate's reason picker
// does for a check: the lines that mark a failure, else the last meaningful lines, never the bookkeeping of systemd
// and Podman around them.

const (
	// tailLines is how many lines of the unit's journal the picker reads.
	tailLines = 200
	// pickLines is the most lines a reason holds, and pickBudget the most characters of them. The event's whole reason
	// has the contract's 500 characters: its own words (the check, the step, the recovery) and this.
	pickLines  = 4
	pickBudget = 220
)

var (
	// bookkeeping: what systemd and Podman say about the unit, and the lines of its stack traces, not what broke. An app
	// may log its errors in the shape Podman does (time= level=error msg=): Podman's name a container or a pod by its ID
	bookkeeping = regexp.MustCompile(`^(\d{4}-\d\d-\d\d \d\d:\d\d:\d\d[.\d]* [-+]\d{4} \S+ m=\+[\d.]+ (container|pod|image|volume|network|system) \S+ |` +
		`(Starting|Started|Stopping|Stopped|Stop|Failed to start|Failed with result|Main process exited|Killing process|Job for) |` +
		`\S+\.service: |(Pods|Containers|Secrets|Volumes) (stopped|removed):|[0-9a-f]{12,64}$|` +
		`time="[^"]+" level=(warning|info) |time="[^"]+" level=error msg=.*\b(container|pod)( with ID)? [0-9a-f]{64}\b|.*/sys/fs/cgroup/|Error: waiting for sd-notify proxy|\s+at\s|\s*File "|Traceback|goroutine \d+|\s*$)`)
	// a line that says something failed
	failing = regexp.MustCompile(`(?i)\b(error|fatal|panic|exception|failed|failure|cannot|can't|could not|refused|denied|unable|no such|not found|traceback|killed|oom)\b`)
)

// pick is what broke, from the lines of a unit's journal: the last lines that mark a failure, else its last meaningful
// lines, in order, joined by " | ", at most pickLines lines and pickBudget characters, the end of them kept.
func pick(lines []string) string {
	var kept, marked []string
	for _, line := range lines {
		line = strings.Join(strings.Fields(line), " ")
		if line == "" || bookkeeping.MatchString(line) {
			continue
		}
		kept = append(kept, line)
		if failing.MatchString(line) {
			marked = append(marked, line)
		}
	}
	from := kept
	if len(marked) > 0 {
		from = marked
	}
	var picked []string
	size := 0
	for i := len(from) - 1; i >= 0 && len(picked) < pickLines; i-- {
		line := from[i]
		if n := utf8.RuneCountInString(line); size+n+3 > pickBudget {
			if len(picked) > 0 {
				break
			}
			line = "..." + string([]rune(line)[n-(pickBudget-3):])
		}
		size += utf8.RuneCountInString(line) + 3
		picked = append(picked, line)
	}
	for i, j := 0, len(picked)-1; i < j; i, j = i+1, j-1 {
		picked[i], picked[j] = picked[j], picked[i]
	}
	return strings.Join(picked, " | ")
}

// notReady is the error of a unit that was restarted and did not come up. For a gated pod whose start was held for its
// probe, that is the probe: the start failed or timed out while READY was held. It says so, then the app's last lines
// from the unit's journal since the restart. Any other failure of a start (an image that does not pull, a file that is
// not there) is said as a failed start with the same lines, since the probe did not fail it.
func notReady(ctx context.Context, sc scope, unit string, g Gate, since time.Time, cause error) error {
	// the unit's own result: timeout, or exit-code when Podman ended it, which it does when a container dies
	result, _ := sc.ctl()(ctx, "show", "-p", "Result", "--value", unit)
	lines, _ := sc.journal(ctx, unit, since)
	why := pick(lines)
	held := false
	for _, l := range lines {
		if strings.Contains(l, "READY message") {
			held = true
		}
	}
	var head string
	switch result = strings.TrimSpace(result); {
	case result == "timeout" && g.Gated():
		head = fmt.Sprintf("%s did not become ready: its readiness probe did not pass within %s", unit, secs(g.Start))
	case held && g.Gated():
		head = fmt.Sprintf("%s did not become ready: its readiness probe did not pass within %s", unit, secs(g.Fail))
	default:
		head = fmt.Sprintf("%s failed to start (%s)", unit, strings.TrimSpace(firstLine(cause.Error())))
	}
	if why == "" {
		return fmt.Errorf("%s", head)
	}
	return fmt.Errorf("%s: %s", head, why)
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

// settle restarts a changed unit and watches it settle. A gated .kube's restart returns only when its pod is healthy,
// and may run as long as its probe needs to fail: it is given that long, and its failure says why.
func settle(ctx context.Context, sc scope, u string, w units.Window, g Gate) error {
	ctl := sc.ctl()
	since := time.Now().Add(-time.Second)
	rctx := ctx
	if g.Gated() {
		rctx = node.WithLimit(ctx, g.Limit())
	}
	base, err := units.Restart(rctx, ctl, u)
	if err != nil {
		if g.Gated() {
			return notReady(ctx, sc, u, g, since, err)
		}
		return err
	}
	return units.Settle(ctx, ctl, u, base, w)
}
