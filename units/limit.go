package units

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/matta-kelly/monkeydo/node"
)

// How long a unit may take is systemd's to say, not the caller's: it holds the unit's own time limits, whichever lane,
// put-back or verb acts on it. So Restart, Start and Stop ask systemd, and they are the only way to wait for a unit: no
// other package has their verbs (Verb).

// Grace is what a command gets beyond the unit's own time limit, so the unit's own verdict comes first and a limit of
// monkeydo's never hides it: a start that ends at its timeout is then stopped, which takes the containers' grace of 10
// seconds and more.
const Grace = 45 * time.Second

// Endless is what a unit whose own limit is none (infinity) gets: more than the longest probe that a tick of 300 seconds
// lets an app have.
const Endless = 5 * time.Minute

// starting is ctx with the time a start of unit may take. An app's unit is READY only when its pod is healthy, which takes
// as long as its probe needs, and systemd has that time: an app is a .kube, which Quadlet names in SourcePath. Any other
// unit gets the node's own limit.
func starting(ctx context.Context, ctl Ctl, unit string) context.Context {
	out, _ := ctl(ctx, Show, "-p", "SourcePath", "-p", "TimeoutStartUSec", unit)
	app, limit := false, ""
	for _, line := range strings.Split(out, "\n") {
		k, v, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch k {
		case "SourcePath":
			app = strings.HasSuffix(v, ".kube")
		case "TimeoutStartUSec":
			limit = v
		}
	}
	if !app {
		return ctx
	}
	return allow(ctx, limit)
}

// stopping is ctx with the time a stop of unit may take, before systemd kills what is left of it.
func stopping(ctx context.Context, ctl Ctl, unit string) context.Context {
	limit, _ := ctl(ctx, Show, "-p", "TimeoutStopUSec", "--value", unit)
	return allow(ctx, strings.TrimSpace(limit))
}

// allow is ctx with a unit's own time limit, as systemd says it, and the grace. One systemd did not say leaves the node's.
func allow(ctx context.Context, limit string) context.Context {
	d, err := Span(limit)
	switch {
	case limit == "" || err != nil:
		return ctx
	case d == 0:
		d = Endless
	}
	return node.WithLimit(ctx, d+Grace)
}

// Span is a systemd time span: seconds, or numbers with units (5min, 1h 30s). infinity and 0 are none (0).
func Span(v string) (time.Duration, error) {
	v = strings.TrimSpace(v)
	if v == "infinity" || v == "" {
		return 0, nil
	}
	units := map[string]time.Duration{"": time.Second, "s": time.Second, "sec": time.Second, "second": time.Second, "seconds": time.Second,
		"m": time.Minute, "min": time.Minute, "minute": time.Minute, "minutes": time.Minute, "h": time.Hour, "hr": time.Hour,
		"hour": time.Hour, "hours": time.Hour, "ms": time.Millisecond, "msec": time.Millisecond, "us": time.Microsecond, "usec": time.Microsecond}
	var total time.Duration
	for _, part := range strings.Fields(v) {
		i := 0
		for i < len(part) && (part[i] >= '0' && part[i] <= '9' || part[i] == '.') {
			i++
		}
		n, err := strconv.ParseFloat(part[:i], 64)
		if err != nil {
			return 0, fmt.Errorf("not a time span")
		}
		unit, ok := units[part[i:]]
		if !ok {
			return 0, fmt.Errorf("not a time span")
		}
		total += time.Duration(n * float64(unit))
	}
	return total, nil
}
