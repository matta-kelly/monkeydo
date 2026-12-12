package containers

import (
	"context"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/matta-kelly/monkeydo/node"
)

// This test runs real pods: the self-test (selftest.go) that each node runs nightly on its own Podman, here on the
// machine the test runs on. It pins the behavior the readiness gate rests on, which Podman does not document (its man
// pages have no io.containers.sdnotify; the source has: pkg/domain/infra/abi/play.go): a pod with the annotation and
// a probe holds its unit's READY until the probe passes, so a restart of a pod that cannot serve fails. A Podman that
// changes it fails here.
//
// It needs rootless Podman and the user's own systemd, which the check's container does not have, so it runs on a
// machine that has them, by `just check-podman` (MONKEYDO_REAL_PODMAN=1): with the variable set, a missing one fails the
// test. Without it the test is skipped. It writes the user's ~/.config/containers/systemd, which the lane owns whole, so
// it refuses to run when any other Quadlet is there.

// rootless is the machine the test runs on, as a lane reaches an account: the lane's runuser and `systemctl --user -M`
// are the root's way into an account, and here the account is the caller, so they run as it is.
type rootless struct{ node.Real }

func (r rootless) RunCmd(ctx context.Context, c node.Cmd) (string, error) {
	switch {
	case c.Name == "runuser":
		// runuser -u <account> -- [env XDG_RUNTIME_DIR=...] <command>
		c.Name, c.Args = c.Args[3], c.Args[4:]
		if c.Name == "env" {
			c.Name, c.Args = c.Args[1], c.Args[2:]
		}
	case c.Name == "systemctl" && len(c.Args) > 2 && c.Args[0] == "--user" && c.Args[1] == "-M":
		c.Args = append([]string{"--user"}, c.Args[3:]...)
	}
	return r.Real.RunCmd(ctx, c)
}

func (r rootless) Run(ctx context.Context, name string, args ...string) (string, error) {
	return r.RunCmd(ctx, node.Cmd{Name: name, Args: args})
}

func TestRealPodGate(t *testing.T) {
	if os.Getenv("MONKEYDO_REAL_PODMAN") == "" {
		t.Skip("real pods: they run with MONKEYDO_REAL_PODMAN=1 (just check-podman), on a machine with rootless Podman and the user's systemd")
	}
	if _, err := exec.LookPath("podman"); err != nil {
		t.Fatal("no podman: rootless Podman and the user's systemd are needed")
	}
	if out, err := exec.Command("systemctl", "--user", "show", "-p", "Version", "--value").CombinedOutput(); err != nil {
		t.Fatalf("no user systemd: %v: %s", err, out)
	}
	if _, err := os.Stat(gen); err != nil {
		t.Fatal("no quadlet generator")
	}
	u, err := user.Current()
	if err != nil || u.Uid == "0" {
		t.Fatalf("the test runs as a rootless account, not %v", u)
	}
	dir := filepath.Join(u.HomeDir, ".config", "containers", "systemd")
	if left, _ := os.ReadDir(dir); len(left) > 0 {
		t.Fatalf("%s holds a Quadlet that is not the test's, which the lane would remove", dir)
	}
	var log strings.Builder
	cases, err := SelfTest(context.Background(), SelfTestConfig{Node: rootless{node.Real{Limit: 2 * time.Minute}}, Account: u.Username, Log: &log})
	t.Logf("\n%s", log.String())
	if err != nil {
		t.Fatal(err)
	}
	if len(cases) != 10 {
		t.Fatalf("%d cases, not 10", len(cases))
	}
	for _, c := range cases {
		if !c.OK {
			t.Errorf("%s: %s", c.Name, c.Detail)
		}
	}
}
