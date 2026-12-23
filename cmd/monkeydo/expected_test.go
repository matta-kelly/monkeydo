package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/matta-kelly/monkeydo/engine"
	"github.com/matta-kelly/monkeydo/node"
)

func TestATickSaysTheUnitsItKeepsInTheCollectorsFolderWhenThereIsOne(t *testing.T) {
	checkout := t.TempDir()
	p := filepath.Join(checkout, "nodes", "mutable", "n", "web.container")
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	_ = os.WriteFile(p, []byte("[Container]\nImage=x\n"), 0o644)
	src := engine.Source{Checkout: checkout, Node: "mutable/n"}
	n := &node.Fake{Root: t.TempDir(), Answers: map[string]string{
		"systemctl show -p LoadState -p ActiveState -p Type -p RemainAfterExit -p TriggeredBy web.service": "LoadState=loaded\nActiveState=inactive\nType=notify",
	}}
	rec, _ := engine.LoadRecord(filepath.Join(t.TempDir(), "record.json"))
	var stderr strings.Builder

	// no folder: nothing is written, and nothing is said
	root := t.TempDir()
	writeExpected(context.Background(), n, src, rec, root, "", &stderr)
	if _, err := os.Stat(filepath.Join(root, textfileDir)); err == nil || stderr.Len() != 0 {
		t.Fatalf("a node with no collector folder: %v %q", err, stderr.String())
	}

	_ = os.MkdirAll(filepath.Join(root, textfileDir), 0o755)
	writeExpected(context.Background(), n, src, rec, root, "", io.Discard)
	data, err := os.ReadFile(filepath.Join(root, textfileDir, "monkeydo_units.prom"))
	if err != nil || !strings.Contains(string(data), `monkeydo_unit_expected{scope="root",unit="web.service"} 1`) ||
		!strings.Contains(string(data), `monkeydo_unit_state{scope="root",unit="web.service",state="inactive"} 1`) {
		t.Fatalf("%v\n%s", err, data)
	}

	// none: nowhere
	_ = os.Remove(filepath.Join(root, textfileDir, "monkeydo_units.prom"))
	writeExpected(context.Background(), n, src, rec, root, "none", io.Discard)
	if _, err := os.Stat(filepath.Join(root, textfileDir, "monkeydo_units.prom")); err == nil {
		t.Fatal("none wrote a file")
	}
}
