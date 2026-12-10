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

	"github.com/matta-kelly/monkeydo/internal/schema"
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
	t.Cleanup(func() { conn.Close() })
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

// lines are the entries the tick wrote, each one held to the contract, as the schema copy in testdata says it.
func (j *journal) lines(t *testing.T, want int) []map[string]any {
	t.Helper()
	contract, err := os.ReadFile("../../testdata/change-event.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for len(out) < want {
		select {
		case e := <-j.entries:
			if e["SYSLOG_IDENTIFIER"] != "monkeydo" {
				t.Fatalf("identifier %q", e["SYSLOG_IDENTIFIER"])
			}
			if err := schema.Validate(contract, []byte(e["MESSAGE"])); err != nil {
				t.Fatalf("%s: %v", e["MESSAGE"], err)
			}
			var m map[string]any
			json.Unmarshal([]byte(e["MESSAGE"]), &m)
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
	os.WriteFile(filepath.Join(checkout, "nodes/mutable/n/packages"), []byte("not a package line !!\n"), 0o644)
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
	os.Chtimes(path, old, old)
	call("run", "--checkout", checkout, "--node", "mutable/n", "--root", root, "--state", state, "--lanes", "files,packages")
	j.lines(t, 1)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the old output is still there: %v", err)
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
