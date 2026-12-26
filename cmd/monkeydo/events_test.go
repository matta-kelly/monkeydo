package main

import (
	"bytes"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/matta-kelly/monkeydo/engine"
	"github.com/matta-kelly/monkeydo/internal/contract"
)

// journal is a stand-in for journald under root: a socket that keeps each entry it is sent.
type journal struct {
	conn    *net.UnixConn
	entries chan map[string]string
}

func newJournal(t *testing.T, root string) *journal {
	t.Helper()
	sock := filepath.Join(root, "run/systemd/journal/socket")
	if err := os.MkdirAll(filepath.Dir(sock), 0o755); err != nil {
		t.Fatal(err)
	}
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: sock, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	j := &journal{conn: conn, entries: make(chan map[string]string, 64)}
	go func() {
		buf := make([]byte, 1<<16)
		for {
			n, err := conn.Read(buf)
			if err != nil {
				return
			}
			e := map[string]string{}
			for _, l := range strings.Split(strings.TrimSuffix(string(buf[:n]), "\n"), "\n") {
				k, v, _ := strings.Cut(l, "=")
				e[k] = v
			}
			j.entries <- e
		}
	}()
	return j
}

// lines are the entries the tick wrote, each one held to the contract.
func (j *journal) lines(t *testing.T, want int) []map[string]any {
	t.Helper()
	var out []map[string]any
	for len(out) < want {
		select {
		case e := <-j.entries:
			if e["SYSLOG_IDENTIFIER"] != "monkeydo" {
				t.Fatalf("identifier %q", e["SYSLOG_IDENTIFIER"])
			}
			contract.Check(t, []byte(e["MESSAGE"]))
			var m map[string]any
			_ = json.Unmarshal([]byte(e["MESSAGE"]), &m)
			if (m["verdict"] == "pass") != (e["PRIORITY"] == "6") {
				t.Fatalf("priority %s for verdict %v", e["PRIORITY"], m["verdict"])
			}
			out = append(out, m)
		case <-time.After(2 * time.Second):
			t.Fatalf("%d lines, want %d", len(out), want)
		}
	}
	select {
	case e := <-j.entries:
		t.Fatalf("one more line: %v", e)
	case <-time.After(50 * time.Millisecond):
	}
	return out
}

func gitCheckout(t *testing.T, checkout string) string {
	t.Helper()
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}, {"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "x"}} {
		if out, err := exec.Command("git", append([]string{"-C", checkout}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	out, err := exec.Command("git", "-C", checkout, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

func TestEachTickWritesItsTotalLineToTheJournalAndOnlyThat(t *testing.T) {
	checkout, root, state := setup(t, "dazoo/x.conf")
	sha := gitCheckout(t, checkout)
	j := newJournal(t, root)
	flags := []string{"run", "--checkout", checkout, "--node", "mutable/n", "--root", root, "--state", state}

	if code, out := call(flags...); code != 0 || out != "monkeydo: files: /etc/dazoo/x.conf: ok\n" {
		t.Fatalf("exit %d: %q", code, out)
	}
	first := j.lines(t, 1)[0]
	if first["step"] != "total" || first["verdict"] != "pass" || first["commit"] != sha || first["node"] != "n" || first["repo"] != "dazoo" ||
		first["source"] != "monkeydo" || first["event"] != "deployed" || first["layer"] != "deploy" {
		t.Fatalf("line: %v", first)
	}
	// the tick's status keeps the short form of the same commit
	data, _ := os.ReadFile(filepath.Join(state, "tick.json"))
	if !strings.Contains(string(data), `"rev": "`+sha[:7]+`"`) {
		t.Fatalf("tick.json: %s", data)
	}

	// a tick that changes nothing is a total line again, with a run of its own
	if code, out := call(flags...); code != 0 || out != "" {
		t.Fatalf("second run: exit %d, out %q", code, out)
	}
	second := j.lines(t, 1)[0]
	if second["step"] != "total" || second["verdict"] != "pass" || second["run"] == "" {
		t.Fatalf("second line: %v", second)
	}
	if _, err := os.Stat(filepath.Join(state, "logs")); !os.IsNotExist(err) {
		t.Fatalf("a tick that held keeps no output: %v", err)
	}
}

func TestAFailedTickKeepsItsOutputOnlyAndTheLineNamesTheFile(t *testing.T) {
	checkout, root, state := setup(t, "dazoo/x.conf")
	_ = os.WriteFile(filepath.Join(checkout, "nodes/mutable/n/packages"), []byte("not a package line !!\n"), 0o644)
	gitCheckout(t, checkout)
	j := newJournal(t, root)

	code, out := call("run", "--checkout", checkout, "--node", "mutable/n", "--root", root, "--state", state, "--lanes", "files,packages")
	if code != 1 {
		t.Fatalf("exit %d: %s", code, out)
	}
	total := j.lines(t, 1)[0]
	if total["verdict"] != "error" || total["failed_check"] != "packages" || total["reason"] == "" {
		t.Fatalf("total: %v", total)
	}
	ref, _ := total["log_ref"].(string)
	path := strings.TrimPrefix(ref, "n:")
	if path == ref || !filepath.IsAbs(path) {
		t.Fatalf("log_ref %q", ref)
	}
	kept, err := os.ReadFile(path)
	info, _ := os.Stat(path)
	if err != nil || string(kept) != out || info.Mode().Perm() != 0o600 {
		t.Fatalf("kept %q (%v), tick said %q", kept, err, out)
	}

	// an output past the retention goes with the next failed tick's
	old := time.Now().Add(-logRetention - time.Hour)
	_ = os.Chtimes(path, old, old)
	call("run", "--checkout", checkout, "--node", "mutable/n", "--root", root, "--state", state, "--lanes", "files,packages")
	j.lines(t, 1)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the old output is still there: %v", err)
	}
}

func TestAnAppsLineIsWrittenWhenItsChangeEnds(t *testing.T) {
	root := t.TempDir()
	j := newJournal(t, root)
	output := bytes.NewBufferString("what the tick said so far\n")
	e := openEvents(tickRun{root: root, state: t.TempDir(), node: "n", commit: strings.Repeat("a", 40), start: time.Now(), output: output}, os.Stderr)
	defer e.close()

	e.app(engine.Applied{Lane: "releases", Thing: "shop", AppRef: engine.AppRef{App: "shop", Version: "2"}, End: time.Now()}) // a fetch is no deploy
	e.app(engine.Applied{Lane: "containers", Thing: "/x/shop.kube", AppRef: engine.AppRef{App: "shop", Version: "2", New: true}, End: time.Now()})
	if l := j.lines(t, 1)[0]; l["app"] != "shop" || l["step"] != "release" || l["verdict"] != "pass" {
		t.Fatalf("line: %v", l)
	}

	e.app(engine.Applied{Lane: "containers", Thing: "/x/cart.kube", AppRef: engine.AppRef{App: "cart", Version: "3", New: true}, End: time.Now(),
		Failure: &engine.Failure{Thing: "/x/cart.kube", Step: "healthy", Reason: "cart.service is not active"}})
	l := j.lines(t, 1)[0]
	ref, _ := l["log_ref"].(string)
	kept, err := os.ReadFile(strings.TrimPrefix(ref, "n:"))
	if l["app"] != "cart" || l["verdict"] != "fail" || err != nil || string(kept) != output.String() {
		t.Fatalf("line: %v, kept %q (%v)", l, kept, err)
	}
}

func TestATickFetchesAnAppAndLeavesItsCurrentToItsUnits(t *testing.T) {
	checkout, root, state := setup(t, "dazoo/x.conf")
	pin := func(app string) {
		p := filepath.Join(checkout, "nodes/mutable/n")
		_ = os.MkdirAll(filepath.Join(p, "releases"), 0o755)
		_ = os.MkdirAll(filepath.Join(p, "apps", app), 0o755)
		_ = os.WriteFile(filepath.Join(p, "releases", app), []byte(app+" 2 localhost:1/x/"+app+" sha256:"+strings.Repeat("0", 64)+"\n"), 0o644)
		_ = os.WriteFile(filepath.Join(p, "apps", app, "x"), nil, 0o644) // git keeps no empty folder
	}
	pin("cart")
	pin("shop")
	// shop's version is on the node already, and no unit runs it; cart's cannot be fetched
	_ = os.MkdirAll(filepath.Join(root, "usr/local/lib/shop/2"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "usr/local/lib/shop/2/.monkeydo-digest"), []byte("sha256:"+strings.Repeat("0", 64)+"\n"), 0o644)
	gitCheckout(t, checkout)
	j := newJournal(t, root)

	code, out := call("run", "--checkout", checkout, "--node", "mutable/n", "--root", root, "--state", state, "--lanes", "releases")

	lines := j.lines(t, 2)
	if code != 1 || lines[0]["app"] != "cart" || lines[0]["verdict"] != "error" || lines[1]["step"] != "total" {
		t.Fatalf("exit %d, lines %v\n%s", code, lines, out)
	}
	if v, err := os.Readlink(filepath.Join(root, "usr/local/lib/shop/current")); err == nil {
		t.Fatalf("no unit of shop ran, and its current is %s", v)
	}
}

func TestAMachineWithNoJournalRunsItsTickAndSaysNothing(t *testing.T) {
	checkout, root, state := setup(t, "dazoo/x.conf")
	gitCheckout(t, checkout)
	var out, errs bytes.Buffer
	code := run([]string{"run", "--checkout", checkout, "--node", "mutable/n", "--root", root, "--state", state}, &out, &errs)
	if code != 0 || errs.Len() != 0 {
		t.Fatalf("exit %d, stderr %q", code, errs.String())
	}
}
