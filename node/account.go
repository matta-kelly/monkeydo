package node

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// An Account is a user of the node, as its passwd line has it. Root reaches into an account as the account itself
// (As), so it never follows a path the account controls.
type Account struct {
	Name string
	UID  string
	Home string
}

// ErrNoAccount is a name the node's passwd does not have: not an account on the node yet. Any other error from
// LookupAccount is a passwd that could not be read, which a caller must raise, never take for an account that is not
// there.
var ErrNoAccount = errors.New("no such account")

// LookupAccount is name's account on the node. A node read through a root has its own passwd there, and none is a node
// with no accounts; a node that is the machine itself, or a fake of one, answers getent.
func LookupAccount(ctx context.Context, n Node, name string) (Account, error) {
	line, err := passwd(ctx, n, name)
	if err != nil {
		return Account{}, err
	}
	f := strings.Split(strings.TrimSpace(line), ":")
	if len(f) < 6 || f[2] == "" || f[5] == "" {
		return Account{}, fmt.Errorf("%s has no uid or home in its passwd line", name)
	}
	return Account{Name: name, UID: f[2], Home: f[5]}, nil
}

func passwd(ctx context.Context, n Node, name string) (string, error) {
	if r, ok := n.(Real); ok && r.Root != "" && r.Root != "/" {
		data, err := os.ReadFile(filepath.Join(r.Root, "etc", "passwd"))
		if errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("%s: %w", name, ErrNoAccount)
		}
		if err != nil {
			return "", err
		}
		for _, line := range strings.Split(string(data), "\n") {
			if f := strings.Split(line, ":"); len(f) >= 6 && f[0] == name {
				return line, nil
			}
		}
		return "", fmt.Errorf("%s is not in the node's passwd: %w", name, ErrNoAccount)
	}
	out, err := n.Run(ctx, "getent", "passwd", name)
	// getent exits 2 for a name it has no line for, and 1 for a database it could not read: only the first is no account
	var exit *Exit
	if errors.As(err, &exit) && exit.Code == 2 {
		return "", fmt.Errorf("%s: %w", name, ErrNoAccount)
	}
	if err != nil {
		return "", err
	}
	return out, nil
}

// As runs c as the account, by runuser, from /. podman runs with the account's runtime folder, the one its systemd and
// its rootless podman share, which runuser does not set. runuser keeps the caller's folder, which the account may not
// enter (a caller through sudo is in its own home), so it runs from /, as a tick does.
func (a Account) As(ctx context.Context, n Node, c Cmd) (string, error) {
	c.Dir = "/"
	args := []string{"-u", a.Name, "--"}
	if c.Name == "podman" {
		args = append(args, "env", "XDG_RUNTIME_DIR=/run/user/"+a.UID)
	}
	c.Args = append(append(args, c.Name), c.Args...)
	c.Name = "runuser"
	return n.RunCmd(ctx, c)
}
