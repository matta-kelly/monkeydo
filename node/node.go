// Package node is the only code that touches the machine: its files, under a root, and the commands it runs. A lane
// asks the node; a test gives it a fake one.
package node

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Node is a machine: files under Root, and commands.
type Node interface {
	// Path is p, an absolute path on the machine, under the node's root.
	Path(p string) string
	// Run runs a command and returns its output, stdout and stderr together. A command that fails, or passes its time
	// limit, is an error that names it and holds its output.
	Run(ctx context.Context, name string, args ...string) (string, error)
	// RunCmd runs c, with its stdin and environment. A secret goes in on stdin, never in an argument, and an error
	// names the command, not its stdin.
	RunCmd(ctx context.Context, c Cmd) (string, error)
}

type limitKey struct{}

// WithLimit is ctx with a time limit for each command a Real node runs under it, in place of the node's own: a unit
// whose start is held for its readiness probe takes as long as the probe, which the node's 60 seconds would end. The time a
// unit's start may take is units.Restart's to give.
func WithLimit(ctx context.Context, d time.Duration) context.Context {
	return context.WithValue(ctx, limitKey{}, d)
}

// limitOf is a command's time limit: the one ctx gives, else the node's own, 60 seconds when it has none.
func limitOf(ctx context.Context, own time.Duration) time.Duration {
	if l, ok := ctx.Value(limitKey{}).(time.Duration); ok {
		return l
	}
	if own == 0 {
		return 60 * time.Second
	}
	return own
}

// Cmd is a command with what Run does not give it: stdin, and environment added to the node's own.
type Cmd struct {
	Name  string
	Args  []string
	Env   []string // KEY=value, added to the environment
	Stdin []byte
	Quiet bool // its output is secret: an error does not hold it
	Raw   bool // its output is data, returned exactly: not trimmed
	// StderrOnly drops stdout: a command that prints a lot there and its diagnostics on stderr would otherwise have the two
	// spliced into one another
	StderrOnly bool
	Dir        string // the folder it runs in; "" is the caller's own
}

func (c Cmd) line() string { return strings.Join(append([]string{c.Name}, c.Args...), " ") }

// Real is the machine this runs on. Root is "/" on a node, or a folder that stands for it.
type Real struct {
	Root  string
	Limit time.Duration // each command's time limit; 0 means 60 seconds
}

func (r Real) Path(p string) string { return filepath.Join(r.Root, p) }

func (r Real) Run(ctx context.Context, name string, args ...string) (string, error) {
	return r.RunCmd(ctx, Cmd{Name: name, Args: args})
}

func (r Real) RunCmd(ctx context.Context, c Cmd) (string, error) {
	limit := limitOf(ctx, r.Limit)
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	var out bytes.Buffer
	cmd := exec.CommandContext(ctx, c.Name, c.Args...)
	cmd.Dir = c.Dir
	cmd.Stdout, cmd.Stderr = &out, &out
	if c.StderrOnly {
		cmd.Stdout = io.Discard
	}
	if len(c.Env) > 0 {
		cmd.Env = append(os.Environ(), c.Env...)
	}
	if c.Stdin != nil {
		cmd.Stdin = bytes.NewReader(c.Stdin)
	}
	err := cmd.Run()
	text := out.String()
	if !c.Raw {
		text = strings.TrimSpace(text)
	}
	if ctx.Err() == context.DeadlineExceeded {
		return text, fmt.Errorf("%s passed its limit of %s", c.line(), limit)
	}
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return text, fmt.Errorf("%w: %s: %s", &Exit{Code: exit.ExitCode()}, c.line(), text)
		}
		if c.Quiet {
			return text, fmt.Errorf("%s: %v", c.line(), err)
		}
		return text, fmt.Errorf("%s: %v: %s", c.line(), err, text)
	}
	return text, nil
}

// File is a regular file's content and mode.
type File struct {
	Data []byte
	Mode os.FileMode
}

// Read reads the file at p on the node. A missing file is (File{}, false, nil).
func Read(n Node, p string) (File, bool, error) {
	full := n.Path(p)
	info, err := os.Lstat(full)
	if os.IsNotExist(err) {
		return File{}, false, nil
	}
	if err != nil {
		return File{}, false, err
	}
	if !info.Mode().IsRegular() {
		return File{}, false, fmt.Errorf("%s is not a regular file", p)
	}
	data, err := os.ReadFile(full)
	if err != nil {
		return File{}, false, err
	}
	return File{Data: data, Mode: info.Mode().Perm()}, true, nil
}

// Write puts f at p on the node atomically: a temporary file in the same folder, synced, then renamed over p. The
// folders it needs are made with mode 0755.
func Write(n Node, p string, f File) error {
	full := n.Path(p)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(full), "."+filepath.Base(full)+".monkeydo-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := tmp.Write(f.Data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(name, f.Mode); err != nil {
		return err
	}
	return os.Rename(name, full)
}

// Remove removes the file at p on the node. A missing file is no error.
func Remove(n Node, p string) error {
	err := os.Remove(n.Path(p))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// Exit is a command that failed with a status of its own: the status as it exited, so a caller can tell one failure
// from another (getent exits 2 for a name it has no line for, and 1 for a database it could not read).
type Exit struct {
	Code int
}

func (e *Exit) Error() string { return fmt.Sprintf("exit status %d", e.Code) }
