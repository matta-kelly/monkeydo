package node

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Fake is a node for tests: real files under Root, and commands that are written down and answered from Answers.
type Fake struct {
	Root string
	// Answers maps a command line ("sysctl -n vm.dirty_bytes") to its output; a line in Fails fails with that text.
	Answers map[string]string
	Fails   map[string]string
	// Do, when set, answers a command first: handled false hands it on to Fails and Answers. A test uses it for a
	// machine whose answers change, such as dpkg after an install.
	Do func(line string, stdin []byte) (out string, err error, handled bool)
	// Takes is how long a command line takes, with no wait: one that passes its time limit fails as a Real node's does,
	// and what it asked for still happens, as systemd goes on with a start whose systemctl was ended.
	Takes map[string]time.Duration

	mu    sync.Mutex
	calls []string
	dirs  []string
}

func (f *Fake) Path(p string) string { return filepath.Join(f.Root, p) }

func (f *Fake) Run(ctx context.Context, name string, args ...string) (string, error) {
	return f.RunCmd(ctx, Cmd{Name: name, Args: args})
}

// RunCmd writes the command line down, never its stdin.
func (f *Fake) RunCmd(ctx context.Context, c Cmd) (string, error) {
	out, err := f.answer(c)
	if limit := limitOf(ctx, 0); f.Takes[c.line()] > limit {
		return out, fmt.Errorf("%s passed its limit of %s", c.line(), limit)
	}
	return out, err
}

func (f *Fake) answer(c Cmd) (string, error) {
	line := c.line()
	f.mu.Lock()
	f.calls = append(f.calls, line)
	f.dirs = append(f.dirs, c.Dir)
	f.mu.Unlock()
	if f.Do != nil {
		if out, err, ok := f.Do(line, c.Stdin); ok {
			// as Real does: output is trimmed unless the command asks for it raw
			if !c.Raw {
				out = strings.TrimSpace(out)
			}
			return out, err
		}
	}
	if msg, ok := f.Fails[line]; ok {
		return msg, fmt.Errorf("%s: %s", line, msg)
	}
	return f.Answers[line], nil
}

// Calls is every command run, in order.
func (f *Fake) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

// Dirs is the folder each command ran in, in order, as Calls: "" for the caller's own.
func (f *Fake) Dirs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.dirs...)
}
