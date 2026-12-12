package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/matta-kelly/monkeydo/engine"
	"github.com/matta-kelly/monkeydo/expect"
	"github.com/matta-kelly/monkeydo/node"
)

// textfileDir is where Alloy's textfile collector reads, under the node's root.
const textfileDir = "/var/lib/alloy/textfile"

// writeExpected says the units the node should have running, as metrics (expect). Where is --textfile: "none" writes
// nothing, "" is the collector's folder when the node has one. A failure says on stderr and never fails the tick, which
// has done its work: the alert on the metric's absence is the guard.
func writeExpected(ctx context.Context, n node.Node, src engine.Source, rec *engine.Record, root, where string, stderr io.Writer) {
	path := where
	switch where {
	case "none":
		return
	case "":
		dir := filepath.Join(root, textfileDir)
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			return
		}
		path = filepath.Join(dir, expect.File)
	}
	units, err := expect.Collect(ctx, n, src, rec.Lanes())
	if err == nil {
		err = expect.Write(path, units)
	}
	if err != nil {
		fmt.Fprintf(stderr, "monkeydo: the units a node should have running were not written: %v\n", err)
	}
}
