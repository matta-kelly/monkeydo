package live

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/matta-kelly/monkeydo/engine"
	"github.com/matta-kelly/monkeydo/node"
)

// world is a node with dazoo's checkout, a record and a last tick: root runs web.container and the timer a.timer, and
// the account loke has app.container in git, which the last tick did not install.
type world struct {
	t     *testing.T
	n     *node.Fake
	live  Live
	state map[string]string // unit -> "active", "failed" or "inactive"
}

func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{t: t, n: &node.Fake{Root: t.TempDir(), Answers: map[string]string{}, Fails: map[string]string{}}, state: map[string]string{
		"web.service": "active", "a.timer": "active", "oomd.service": "active", "dazoo-sync.service": "failed", "app.service": "inactive",
	}}
	w.file(SyncEnv, "DAZOO_REPO=ssh://x/dazoo.git\nDAZOO_NODE=mutable/n\n")
	w.file(Checkout+"/nodes/mutable/n/web.container", "[Container]\nImage=x\n")
	// oomd.service runs from its package, so the units lane started it never and does not record it
	w.file(Checkout+"/nodes/mutable/n/units", "a.timer\noomd.service\n")
	w.file(Checkout+"/nodes/mutable/n/users/loke/app.container", "[Container]\nImage=y\n")
	rec, err := engine.LoadRecord(w.n.Path(State + "/record.json"))
	if err != nil {
		t.Fatal(err)
	}
	rec.Set("containers", []string{"/etc/containers/systemd/web.container"})
	rec.Set("units", []string{"a.timer"})
	rec.Set("containers@loke", nil)
	if err := rec.Save(); err != nil {
		t.Fatal(err)
	}
	tick := engine.Result{Lanes: []string{"files", "containers", "containers@loke", "units"}, Failed: map[string][]engine.Failure{
		"containers@loke": {{Thing: "/home/loke/.config/containers/systemd/app.container", Step: "healthy", Reason: "app.service failed"}},
	}, Releases: []engine.ReleaseStatus{{App: "landl-db", Build: "sha-81cb33b", Digest: "sha256:aa", Revision: "81cb33b0c2", Source: "https://github.com/matta-kelly/landl-db", Changed: true}},
	}.Tick(time.Date(2026, 12, 8, 14, 6, 16, 0, time.UTC), "0.11.0", "5224a70")
	if err := engine.SaveTick(w.n.Path(State+"/tick.json"), tick); err != nil {
		t.Fatal(err)
	}
	w.n.Do = w.answer
	w.live, err = Open(w.n)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func (w *world) file(path, content string) {
	p := w.n.Path(path)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		w.t.Fatal(err)
	}
}

// answer is the node's systemd, passwd, podman and journal.
func (w *world) answer(line string, _ []byte) (string, error, bool) {
	f := strings.Fields(line)
	switch {
	case f[0] == "getent" && f[1] == "passwd":
		if f[2] != "loke" {
			return "", &node.Exit{Code: 2}, true
		}
		return "loke:x:1003:1003::/home/loke:/usr/sbin/nologin", nil, true
	case f[0] == "systemctl" && contains(f, "show"):
		unit := f[len(f)-1]
		state := w.state[unit]
		load := "loaded"
		if state == "" {
			state, load = "inactive", "not-found"
		}
		result := "success"
		if state == "failed" {
			result = "exit-code"
		}
		return "LoadState=" + load + "\nActiveState=" + state + "\nSubState=x\nResult=" + result + "\nNRestarts=2\nStateChangeTimestamp=Tue 2026-12-08 14:06:16 PST", nil, true
	case f[0] == "runuser" && contains(f, "podman") && contains(f, "ps") && !contains(f, "pod"):
		return `[{"Names":["loke-loke"],"Id":"3aba5cab8f340dbb7e4f","PodName":"loke","State":"running","ExitCode":0,"Image":"ghcr.io/matta-kelly/loke:217","CreatedAt":"2026-12-08","Labels":{"PODMAN_SYSTEMD_UNIT":"loke.service"}},` +
			`{"Names":["sandbox-7"],"Id":"77","State":"exited","ExitCode":1,"Image":"alpine","CreatedAt":"2026-12-04","Labels":{}}]`, nil, true
	case f[0] == "runuser" && contains(f, "pod") && contains(f, "ps"):
		return `[{"Name":"loke","Status":"Running"}]`, nil, true
	case f[0] == "runuser" && contains(f, "logs"):
		return "2026-12-08T14:13:52Z one\n2026-12-08T14:13:53Z two\n2026-12-08T14:13:54Z three\n", nil, true
	case f[0] == "journalctl":
		var out []string
		for i, m := range []string{"pulling", "unauthorized", "Started loke.service."} {
			e, _ := json.Marshal(map[string]any{"__REALTIME_TIMESTAMP": "1796767000000000", "PRIORITY": "3", "SYSLOG_IDENTIFIER": "podman", "MESSAGE": m, "i": i})
			out = append(out, string(e))
		}
		// journald keeps a message that is not text as its bytes
		e, _ := json.Marshal(map[string]any{"MESSAGE": []int{104, 105}})
		out = append(out, string(e))
		return strings.Join(out, "\n") + "\n", nil, true
	}
	return "", nil, false
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

func TestOpenReadsTheNodeFromItsOwnSyncEnv(t *testing.T) {
	w := newWorld(t)
	if w.live.Src.Node != "mutable/n" || w.live.Src.Checkout != w.n.Path(Checkout) {
		t.Fatalf("source %+v", w.live.Src)
	}
	_ = os.Remove(w.n.Path(SyncEnv))
	if _, err := Open(w.n); err == nil {
		t.Fatal("a node with no sync.env opened")
	}
}

func TestStatusCountsEachScopeAndNamesTheLanesTheLastTickFailed(t *testing.T) {
	w := newWorld(t)
	s, err := w.live.Status(context.Background(), "0.11.0")
	if err != nil {
		t.Fatal(err)
	}
	if s.Node != "mutable/n" || s.Sync.Active != "failed" || s.Tick == nil || s.Tick.Rev != "5224a70" || s.Tick.OK || !reflect.DeepEqual(s.Tick.FailedLanes, []string{"containers@loke"}) {
		t.Fatalf("status %+v, tick %+v", s, s.Tick)
	}
	// the release the last tick held, with the commit it was built from, in the data and in the text
	if len(s.Tick.Releases) != 1 || s.Tick.Releases[0].Revision != "81cb33b0c2" || !s.Tick.Releases[0].Changed {
		t.Fatalf("releases %+v", s.Tick.Releases)
	}
	if text := Text(s); !strings.Contains(text, "release landl-db sha-81cb33b\tsha256:aa\trevision 81cb33b0c2\tsource https://github.com/matta-kelly/landl-db\tchanged true") {
		t.Fatalf("text:\n%s", text)
	}
	want := []ScopeCounts{
		{Scope: "root", Units: 4, Active: 3, Failed: 1}, // web.service, a.timer, oomd.service and dazoo-sync.service
		{Scope: "loke", Units: 1, NotInstalled: 1},
	}
	if !reflect.DeepEqual(s.Scopes, want) {
		t.Fatalf("scopes %+v, want %+v", s.Scopes, want)
	}
}

func TestAScopesStatusGivesTheTicksReasonAndEachUnitDeclaredAndInstalled(t *testing.T) {
	w := newWorld(t)
	s, err := w.live.ScopeStatus(context.Background(), "loke")
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Tick) != 1 || s.Tick[0].Lane != "containers@loke" || s.Tick[0].Failed[0].Reason != "app.service failed" || s.Tick[0].Failed[0].Step != "healthy" {
		t.Fatalf("tick %+v", s.Tick)
	}
	if len(s.Units) != 1 || s.Units[0].Unit != "app.service" || s.Units[0].From != "app.container" || !s.Units[0].Declared || s.Units[0].Installed {
		t.Fatalf("units %+v; want app.service declared, not installed", s.Units)
	}
	root, err := w.live.ScopeStatus(context.Background(), "root")
	if err != nil {
		t.Fatal(err)
	}
	for _, lane := range root.Tick {
		if strings.HasPrefix(lane.Lane, "containers@") {
			t.Fatalf("root's status holds an account's lane: %+v", root.Tick)
		}
	}
}

func TestAScopeNoOneKeepsIsNotFoundAndNamesTheScopes(t *testing.T) {
	w := newWorld(t)
	_, err := w.live.ScopeStatus(context.Background(), "../../etc")
	var e *Error
	if !errors.As(err, &e) || e.Outcome != "not_found" || !strings.Contains(e.Reason, "root, loke") {
		t.Fatalf("err %v; want not_found naming the scopes", err)
	}
}

func TestPSRunsPodmanAsTheAccountAndNamesTheUnitThatMadeEachContainer(t *testing.T) {
	w := newWorld(t)
	cs, err := w.live.PS(context.Background(), "loke")
	if err != nil {
		t.Fatal(err)
	}
	if len(cs.Containers) != 2 || cs.Containers[0].Name != "loke-loke" || cs.Containers[0].Unit != "loke.service" || cs.Containers[0].ID != "3aba5cab8f34" ||
		cs.Containers[1].Name != "sandbox-7" || cs.Containers[1].Unit != "" || cs.Containers[1].ExitCode != 1 {
		t.Fatalf("containers %+v", cs.Containers)
	}
	if len(cs.Pods) != 1 || cs.Pods[0].Unit != "loke.service" {
		t.Fatalf("pods %+v", cs.Pods)
	}
	for _, c := range w.n.Calls() {
		if strings.Contains(c, "podman") && !strings.HasPrefix(c, "runuser -u loke -- env XDG_RUNTIME_DIR=/run/user/1003 podman") {
			t.Fatalf("podman ran other than as the account: %s", c)
		}
	}
	if dirs := w.n.Dirs(); len(dirs) == 0 || dirs[len(dirs)-1] != "/" {
		t.Fatalf("podman ran as the account from %q; want /, a folder any account enters", dirs)
	}
}

func TestAnAccountUnitsLogIsItsOwnLinesAndSystemdsAboutIt(t *testing.T) {
	w := newWorld(t)
	since := time.Date(2026, 12, 8, 13, 0, 0, 0, time.Local)
	log, err := w.live.UnitLogs(context.Background(), "loke", "app.service", 3, since)
	if err != nil {
		t.Fatal(err)
	}
	if !log.Truncated || len(log.Lines) != 3 || log.Lines[0].Message != "unauthorized" || log.Lines[2].Message != "hi" || *log.Lines[0].Priority != 3 || log.Lines[0].Source != "podman" || log.Lines[0].Time == "" {
		t.Fatalf("log %+v", log)
	}
	var call string
	for _, c := range w.n.Calls() {
		if strings.HasPrefix(c, "journalctl") {
			call = c
		}
	}
	if !strings.Contains(call, "_UID=1003 _SYSTEMD_USER_UNIT=app.service + _UID=1003 USER_UNIT=app.service") || !strings.Contains(call, "--since 2026-12-08 13:00:00") {
		t.Fatalf("journalctl %q", call)
	}
	if _, err := w.live.UnitLogs(context.Background(), "loke", "ssh.service", 10, time.Time{}); err == nil || !strings.Contains(err.Error(), "app.service") {
		t.Fatalf("a unit not the scope's: %v; want not_found naming its units", err)
	}
}

func TestAContainersLogIsPodmansAndOnlyForAContainerOfTheScope(t *testing.T) {
	w := newWorld(t)
	log, err := w.live.ContainerLogs(context.Background(), "loke", "loke-loke", 2, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if !log.Truncated || len(log.Lines) != 2 || log.Lines[1].Message != "three" || log.Lines[1].Time != "2026-12-08T14:13:54Z" {
		t.Fatalf("log %+v", log)
	}
	var e *Error
	if _, err := w.live.ContainerLogs(context.Background(), "loke", "web", 2, time.Time{}); !errors.As(err, &e) || e.Outcome != "not_found" {
		t.Fatalf("a container not the scope's: %v", err)
	}
}

func TestSinceIsATimeOrADurationBackAndNothingElse(t *testing.T) {
	now := time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC)
	for v, want := range map[string]time.Time{"1h": now.Add(-time.Hour), "-30m": now.Add(-30 * time.Minute), "2026-12-08T13:00:00Z": now.Add(-time.Hour), "": {}} {
		if got, err := Since(v, now); err != nil || !got.Equal(want) {
			t.Fatalf("Since(%q) = %v, %v; want %v", v, got, err, want)
		}
	}
	for _, v := range []string{"yesterday", "1h; rm -rf /", "0s"} {
		if _, err := Since(v, now); err == nil {
			t.Fatalf("Since(%q) was taken", v)
		}
	}
}

func TestAUnitTheUnitsLaneListsIsInstalledWhenSystemdHasItThoughTheLaneNeverStartedIt(t *testing.T) {
	w := newWorld(t)
	s, err := w.live.ScopeStatus(context.Background(), "root")
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range s.Units {
		if u.Unit == "oomd.service" && (!u.Declared || !u.Installed) {
			t.Fatalf("%+v; want declared and installed", u)
		}
	}
}

func TestAJournalMessagesOwnNewlineIsNotKept(t *testing.T) {
	l := journalLine(map[string]json.RawMessage{"MESSAGE": json.RawMessage(`"Started.\n"`)})
	if l.Message != "Started." {
		t.Fatalf("%q", l.Message)
	}
}
