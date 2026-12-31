// Package units brings a systemd unit live and judges it: restart it, then watch it settle. A unit is healthy when it
// is active at the end of the window, never failed during it, and did not restart during it: a unit that comes up and
// crashes again is no healthier for being up at the moment of a look (Kubernetes's minReadySeconds and restart count).
package units

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/matta-kelly/monkeydo/node"
)

// Window is how long a unit is watched after a restart, and Step how often.
type Window struct {
	For  time.Duration
	Step time.Duration
}

// Default is the window the bash loop used: ten looks, a second apart.
var Default = Window{For: 10 * time.Second, Step: time.Second}

// Ctl runs systemctl in one scope: the system's, or an account's (systemctl --user -M <account>@).
type Ctl func(ctx context.Context, verb Verb, args ...string) (string, error)

// Verb is a verb of systemctl. One that waits for a unit (start, restart, stop) is this package's own: Start, Restart and
// Stop take it, with the time the unit may need (limit.go), so no other code can wait for a unit without it.
type Verb struct{ words string }

func (v Verb) args(more []string) []string { return append(strings.Fields(v.words), more...) }

// The verbs that wait for no unit.
var (
	Show         = Verb{"show"}
	IsActive     = Verb{"is-active"}
	IsFailed     = Verb{"is-failed"}
	ListUnits    = Verb{"list-units"}
	ResetFailed  = Verb{"reset-failed"}
	DaemonReload = Verb{"daemon-reload"}
	Reload       = Verb{"reload"}
	Enable       = Verb{"enable"}
	Disable      = Verb{"disable"}
	StartNoWait  = Verb{"start --no-block"}

	start   = Verb{"start"}
	restart = Verb{"restart"}
	stop    = Verb{"stop"}
)

// System is the system's systemctl on a node.
func System(n node.Node) Ctl {
	return func(ctx context.Context, verb Verb, args ...string) (string, error) {
		return n.Run(ctx, "systemctl", verb.args(args)...)
	}
}

// Account is an account's own systemd on a node, reached from root without a login.
func Account(n node.Node, account string) Ctl {
	return func(ctx context.Context, verb Verb, args ...string) (string, error) {
		return n.Run(ctx, "systemctl", append([]string{"--user", "-M", account + "@"}, verb.args(args)...)...)
	}
}

// Restart restarts unit (clearing the start counter first), waits as long as its start may take, and returns its restart
// count right after, the base Settle compares with.
func Restart(ctx context.Context, ctl Ctl, unit string) (string, error) {
	// a restart on purpose is no start the rate limit is for: a unit that systemd restarted by itself (Restart=always) in
	// the last minutes would refuse it as "start request repeated too quickly", and a rollback would fail for it
	_, _ = ctl(ctx, ResetFailed, unit)
	if _, err := ctl(starting(ctx, ctl, unit), restart, unit); err != nil {
		return "", err
	}
	return restarts(ctx, ctl, unit)
}

// Start starts unit, and waits as long as its start may take. One that runs is left as it is.
func Start(ctx context.Context, ctl Ctl, unit string) error {
	_, err := ctl(starting(ctx, ctl, unit), start, unit)
	return err
}

// Stop stops unit, and waits as long as its stop may take. An error is a unit that may still run: one that systemd does not
// have, or that ended failed, does not.
func Stop(ctx context.Context, ctl Ctl, unit string) error {
	_, err := ctl(stopping(ctx, ctl, unit), stop, unit)
	if err == nil {
		return nil
	}
	state, serr := ctl(ctx, Show, "-p", "ActiveState", "--value", unit)
	if state = strings.TrimSpace(state); serr == nil && (state == "inactive" || state == "failed") {
		return nil
	}
	return err
}

// Settle watches unit for the window: healthy if it never fails, ends active, and its restart count stays at base. A
// build (<name>-build.service) is a oneshot: done is healthy, so it is only watched for failing.
func Settle(ctx context.Context, ctl Ctl, unit, base string, w Window) error {
	for waited := time.Duration(0); waited < w.For; waited += w.Step {
		if w.Step > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(w.Step):
			}
		}
		if _, err := ctl(ctx, IsFailed, "--quiet", unit); err == nil {
			return fmt.Errorf("%s failed", unit)
		}
	}
	if strings.HasSuffix(unit, "-build.service") {
		return nil
	}
	if _, err := ctl(ctx, IsActive, "--quiet", unit); err != nil {
		return fmt.Errorf("%s is not active", unit)
	}
	now, err := restarts(ctx, ctl, unit)
	if err != nil {
		return err
	}
	if now != base {
		return fmt.Errorf("%s restarted by itself while it settled (restarts %s, then %s)", unit, base, now)
	}
	return nil
}

func restarts(ctx context.Context, ctl Ctl, unit string) (string, error) {
	out, err := ctl(ctx, Show, "-p", "NRestarts", "--value", unit)
	return strings.TrimSpace(out), err
}

// Job is whether a unit file is a job: a oneshot (Type=oneshot) that does not stay active (no RemainAfterExit=yes) and
// has no [Install], so a timer starts it, not boot. Kubernetes splits the same way, a Deployment from a CronJob: a
// change to a job takes effect at its next run, so nothing restarts it, and it never reads as active, so it is never
// judged as running.
func Job(file []byte) bool {
	section, oneshot := "", false
	for _, line := range strings.Split(string(file), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			section = line
			if section == "[Install]" {
				return false
			}
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || section != "[Service]" {
			continue
		}
		switch strings.TrimSpace(k) {
		case "Type":
			oneshot = strings.TrimSpace(v) == "oneshot"
		case "RemainAfterExit":
			switch strings.ToLower(strings.TrimSpace(v)) {
			case "yes", "true", "on", "1":
				return false
			}
		}
	}
	return oneshot
}
