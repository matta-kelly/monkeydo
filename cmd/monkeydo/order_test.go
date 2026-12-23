package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/matta-kelly/monkeydo/engine"
	"github.com/matta-kelly/monkeydo/lanes/accounts"
	"github.com/matta-kelly/monkeydo/lanes/files"
	"github.com/matta-kelly/monkeydo/node"
	"github.com/matta-kelly/monkeydo/units"
)

func TestLanesRunInDependencyOrderWhateverTheListSays(t *testing.T) {
	got := inOrder([]string{"units", "files", "containers", "accounts", "secrets", "releases", "packages", "files"})
	want := []string{"accounts", "files", "packages", "releases", "secrets", "containers", "units"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("order %v, want %v", got, want)
	}
}

// One tick makes a new group and applies a tmpfiles folder that the group owns: tmpfiles refuses an owner that is
// not there, so the files lane may not run before the accounts lane.
func TestOneTickAppliesANewGroupAndATmpfilesFolderItOwns(t *testing.T) {
	groups := map[string]bool{}
	n := &node.Fake{Root: t.TempDir()}
	n.Do = func(line string, _ []byte) (string, error, bool) {
		f := strings.Fields(line)
		switch {
		case f[0] == "getent" && f[1] == "group":
			if groups[f[2]] {
				return f[2] + ":x:990:core", nil, true
			}
			return "", errors.New("exit status 2"), true
		case f[0] == "groupadd":
			groups[f[len(f)-1]] = true
			return "", nil, true
		case f[0] == "gpasswd":
			return "", nil, true
		case f[0] == "systemd-tmpfiles":
			if !groups["crate-logs"] {
				return "Failed to resolve group 'crate-logs'", errors.New("exit status 65"), true
			}
			return "", nil, true
		}
		return "", nil, false
	}
	checkout := t.TempDir()
	dir := filepath.Join(checkout, "nodes", "mutable", "n")
	_ = os.MkdirAll(filepath.Join(dir, "etc", "tmpfiles.d"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "accounts"), []byte("group crate-logs core\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "etc", "tmpfiles.d", "logs.conf"), []byte("d /var/log/crate 2750 core crate-logs -\n"), 0o644)
	rec, err := engine.LoadRecord(filepath.Join(t.TempDir(), "record.json"))
	if err != nil {
		t.Fatal(err)
	}
	known := map[string]engine.Lane{"files": files.Lane{Node: n, Window: units.Default}, "accounts": accounts.Lane{Node: n}}
	var lanes []engine.Lane
	for _, name := range inOrder([]string{"files", "accounts"}) {
		lanes = append(lanes, known[name])
	}
	var log strings.Builder
	res := engine.Run(context.Background(), engine.Source{Checkout: checkout, Node: "mutable/n"}, lanes, rec, &log)
	if !res.OK() {
		t.Fatalf("the tick failed: %v\n%s", res.Failed, log.String())
	}
}
