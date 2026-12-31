package units

import (
	"context"
	"testing"
	"time"

	"github.com/matta-kelly/monkeydo/node"
)

func TestAnAppGetsItsOwnTimeToStartAndAnyOtherUnitTheNodes(t *testing.T) {
	const kube, container = "/etc/containers/systemd/x.kube", "/etc/containers/systemd/x.container"
	for _, tc := range []struct {
		source, limit string
		takes         time.Duration
		ok            bool
	}{
		{kube, "2min 10s", 120 * time.Second, true},
		{kube, "2min 10s", 130*time.Second + Grace + time.Second, false}, // the unit's own verdict comes first, then ours
		{kube, "infinity", 4 * time.Minute, true},
		{container, "15min", 59 * time.Second, true},
		{container, "15min", 61 * time.Second, false},
		{"", "", 61 * time.Second, false}, // systemd did not say
	} {
		for name, act := range map[string]func(Ctl) error{
			"restart": func(ctl Ctl) error { _, err := Restart(context.Background(), ctl, "x.service"); return err },
			"start":   func(ctl Ctl) error { return Start(context.Background(), ctl, "x.service") },
		} {
			n := &node.Fake{Answers: map[string]string{
				"systemctl show -p SourcePath -p TimeoutStartUSec x.service": "TimeoutStartUSec=" + tc.limit + "\nSourcePath=" + tc.source,
			}, Takes: map[string]time.Duration{"systemctl " + name + " x.service": tc.takes}}
			if err := act(System(n)); (err == nil) != tc.ok {
				t.Errorf("%s of %q with TimeoutStartUSec=%s that takes %s: %v", name, tc.source, tc.limit, tc.takes, err)
			}
		}
	}
}

func TestAStopGetsTheTimeSystemdGivesIt(t *testing.T) {
	for takes, ok := range map[time.Duration]bool{100 * time.Second: true, 90*time.Second + Grace + time.Second: false} {
		n := &node.Fake{Answers: map[string]string{"systemctl show -p TimeoutStopUSec --value x.service": "1min 30s"},
			Takes: map[string]time.Duration{"systemctl stop x.service": takes}}
		if err := Stop(context.Background(), System(n), "x.service"); (err == nil) != ok {
			t.Errorf("a stop that takes %s: %v", takes, err)
		}
	}
}
