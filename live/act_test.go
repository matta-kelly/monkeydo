package live

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/matta-kelly/monkeydo/engine"
	"github.com/matta-kelly/monkeydo/units"
)

var quick = units.Window{For: 2 * time.Nanosecond, Step: time.Nanosecond}

// acting is the world with systemd that restarts and settles, a job beside web.container, and loke's podman holding an
// old container and a running one of app.service, a sandbox no unit made, and one of root's unit.
func acting(t *testing.T) *world {
	w := newWorld(t)
	w.file(Checkout+"/nodes/mutable/n/sweep.container", "[Container]\nImage=z\n[Service]\nType=oneshot\n")
	rec, _ := engine.LoadRecord(w.n.Path(State + "/record.json"))
	rec.Set("containers", []string{"/etc/containers/systemd/web.container", "/etc/containers/systemd/sweep.container"})
	rec.Set("containers@loke", []string{"/home/loke/.config/containers/systemd/app.container"})
	_ = rec.Save()
	inner := w.n.Do
	w.n.Do = func(line string, stdin []byte) (string, error, bool) {
		f := strings.Fields(line)
		switch {
		case f[0] == "systemctl" && contains(f, "is-failed"):
			if w.state[f[len(f)-1]] == "failed" {
				return "", nil, true
			}
			return "", errors.New("exit status 1"), true
		case f[0] == "systemctl" && contains(f, "is-active"):
			if w.state[f[len(f)-1]] == "active" {
				return "", nil, true
			}
			return "", errors.New("exit status 3"), true
		case f[0] == "systemctl" && contains(f, "restart"):
			return "", nil, true
		case f[0] == "runuser" && contains(f, "podman") && contains(f, "ps") && !contains(f, "pod"):
			return `[{"Names":["app-old"],"Id":"1","PodName":"","State":"exited","Labels":{"PODMAN_SYSTEMD_UNIT":"app.service"}},` +
				`{"Names":["app-run"],"Id":"2","State":"running","Labels":{"PODMAN_SYSTEMD_UNIT":"app.service"}},` +
				`{"Names":["sandbox-7"],"Id":"3","State":"exited","Labels":{}},` +
				`{"Names":["stray"],"Id":"4","State":"exited","Labels":{"PODMAN_SYSTEMD_UNIT":"web.service"}}]`, nil, true
		case f[0] == "runuser" && contains(f, "pod") && contains(f, "ps"):
			return `[]`, nil, true
		case f[0] == "runuser" && contains(f, "rm"):
			return "", nil, true
		}
		return inner(line, stdin)
	}
	return w
}

func outcome(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Outcome + ": " + e.Reason
	}
	if err != nil {
		return "error: " + err.Error()
	}
	return ""
}

func TestARestartOfAnInstalledUnitIsJudgedAsATickJudgesIt(t *testing.T) {
	w := acting(t)
	a, err := w.live.Restart(context.Background(), "root", "web.service", quick)
	if err != nil || a.Outcome != "updated" || a.Active != "active" || !strings.Contains(a.Reason, "no restart of its own") {
		t.Fatalf("acted %+v, %v", a, err)
	}
	if !contains(w.n.Calls(), "systemctl restart web.service") {
		t.Fatalf("calls %q", w.n.Calls())
	}
}

func TestARestartIsRefusedForWhatItCannotJudgeOrDidNotInstall(t *testing.T) {
	w := acting(t)
	w.file(Checkout+"/nodes/mutable/n/users/loke/later.container", "[Container]\nImage=y\n")
	for _, c := range []struct{ scope, unit, want string }{
		{"loke", "later.service", "not_found: the last tick did not install later.service: read `monkeydo status loke`"},
		{"root", "dazoo-sync.service", "refused: dazoo-sync.service is the tick itself"},
		{"root", "sweep.service", "refused: sweep.service is a job"},
		{"root", "ssh.service", "not_found: root has no unit"},
		{"nobody", "web.service", "not_found: no scope"},
	} {
		if _, err := w.live.Restart(context.Background(), c.scope, c.unit, quick); !strings.HasPrefix(outcome(err), c.want) {
			t.Fatalf("%s %s: %q; want %q", c.scope, c.unit, outcome(err), c.want)
		}
	}
	for _, call := range w.n.Calls() {
		if strings.Contains(call, "restart") {
			t.Fatalf("a refused restart ran: %s", call)
		}
	}
}

func TestARestartWhileATickRunsIsNotFinished(t *testing.T) {
	w := acting(t)
	f, err := os.OpenFile(filepath.Join(w.n.Path(State), "lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if _, err := w.live.Restart(context.Background(), "root", "web.service", quick); !strings.HasPrefix(outcome(err), "not_finished: a tick is running") {
		t.Fatalf("%q", outcome(err))
	}
}

func TestAUnitThatFailsAfterItsRestartIsFailedAndPointsAtItsLog(t *testing.T) {
	w := acting(t)
	w.state["web.service"] = "failed"
	if _, err := w.live.Restart(context.Background(), "root", "web.service", quick); !strings.HasPrefix(outcome(err), "failed: web.service failed: read `monkeydo logs root web.service`") {
		t.Fatalf("%q", outcome(err))
	}
}

func TestRmRemovesOnlyAStoppedContainerAUnitOfTheScopeMade(t *testing.T) {
	w := acting(t)
	r, err := w.live.Remove(context.Background(), "loke", []string{"app-old", "app-run", "sandbox-7", "stray", "ghost"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"app-old":   "updated: removed: it was exited; app.service makes it again",
		"app-run":   "refused: it runs",
		"sandbox-7": "refused: no unit of loke made it",
		"stray":     "refused: no unit of loke made it",
		"ghost":     "not_found: loke has no container or pod",
	}
	for _, a := range r.Results {
		if got := a.Outcome + ": " + a.Reason; !strings.HasPrefix(got, want[a.Name]) {
			t.Fatalf("%s: %q; want %q", a.Name, got, want[a.Name])
		}
	}
	if r.OK() {
		t.Fatal("rm with refusals is not OK")
	}
	var rms []string
	for _, c := range w.n.Calls() {
		if strings.Contains(c, " podman rm") || strings.Contains(c, " podman pod rm") {
			rms = append(rms, c)
		}
	}
	if len(rms) != 1 || !strings.HasSuffix(rms[0], "podman rm app-old") || strings.Contains(rms[0], "--force") {
		t.Fatalf("removals %q; want one, app-old, with no force", rms)
	}
}
