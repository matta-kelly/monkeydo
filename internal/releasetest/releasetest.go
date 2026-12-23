// Package releasetest is for tests: it writes a node's releases folder from the lines the old one-file list held, so a
// test says its releases as a list and the folder is what the lane reads.
package releasetest

import (
	"os"
	"path/filepath"
	"strings"
)

// Write makes dir the node's releases folder from content: each release line becomes a file named as the line's first
// field, with the comment lines above it. A second line of the same name goes into the same file, so a test can make
// the error that is. An empty content makes an empty folder.
func Write(dir, content string) error {
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	var comments string
	for _, line := range strings.SplitAfter(content, "\n") {
		fl := strings.Fields(line)
		switch {
		case len(fl) == 0:
		case strings.HasPrefix(fl[0], "#"):
			comments += line
		default:
			f, err := os.OpenFile(filepath.Join(dir, fl[0]), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
			if err != nil {
				return err
			}
			if _, err := f.WriteString(comments + line); err != nil {
				_ = f.Close()
				return err
			}
			if err := f.Close(); err != nil {
				return err
			}
			comments = ""
		}
	}
	return nil
}
