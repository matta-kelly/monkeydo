package secrets

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/matta-kelly/monkeydo/node"
	"github.com/matta-kelly/monkeydo/units"
)

// A podman secret lives in one podman: root's, or an account's rootless podman. An account's is reached as the account,
// with runuser and its runtime folder, so root never follows a path the account controls; its consumers are the
// account's Quadlets, in ~/.config/containers/systemd, and its systemd restarts them. OpenBao names an account's secret
// <account>/<name> (openbao.go).

// pod is one podman a secret is loaded into.
type pod struct {
	l       Lane
	account string // "" for root's
	uid     string
	home    string
}

func (l Lane) root() pod { return pod{l: l} }

// in is account's podman. ok false: the account is not on the node yet, and a later tick, after the accounts lane, loads
// its secrets.
func (l Lane) in(ctx context.Context, account string) (pod, bool, error) {
	out, err := l.Node.Run(ctx, "getent", "passwd", account)
	if err != nil {
		return pod{}, false, nil
	}
	f := strings.Split(strings.TrimSpace(out), ":")
	if len(f) < 6 || f[2] == "" || f[5] == "" {
		return pod{}, false, fmt.Errorf("%s has no uid or home in its passwd line", account)
	}
	return pod{l: l, account: account, uid: f[2], home: f[5]}, true, nil
}

// run runs c in this podman's scope: for an account's, as the account, and podman with the account's runtime folder.
func (p pod) run(ctx context.Context, c node.Cmd) (string, error) {
	if p.account == "" {
		return p.l.Node.RunCmd(ctx, c)
	}
	args := []string{"-u", p.account, "--"}
	if c.Name == "podman" {
		args = append(args, "env", "XDG_RUNTIME_DIR=/run/user/"+p.uid)
	}
	c.Args = append(append(args, c.Name), c.Args...)
	c.Name = "runuser"
	return p.l.Node.RunCmd(ctx, c)
}

func (p pod) ctl() units.Ctl {
	if p.account == "" {
		return units.System(p.l.Node)
	}
	return units.Account(p.l.Node, p.account)
}

// current is the value of the podman secret name. ok false: there is none.
func (p pod) current(ctx context.Context, name string) ([]byte, bool) {
	out, err := p.run(ctx, node.Cmd{Name: "podman", Args: []string{"secret", "inspect", "--showsecret", "--format", "{{.SecretData}}", name}, Quiet: true, Raw: true})
	if err != nil {
		return nil, false
	}
	// --format ends its output with a newline that is not the value's
	return []byte(strings.TrimSuffix(out, "\n")), true
}

// exists is whether the podman secret name is there.
func (p pod) exists(ctx context.Context, name string) bool {
	_, err := p.run(ctx, node.Cmd{Name: "podman", Args: []string{"secret", "inspect", name}, Quiet: true})
	return err == nil
}

// load replaces the podman secret name with value: podman's secrets cannot be changed, only removed and made again.
func (p pod) load(ctx context.Context, name string, value []byte) error {
	p.remove(ctx, name) // a missing one is fine
	_, err := p.run(ctx, node.Cmd{Name: "podman", Args: []string{"secret", "create", name, "-"}, Stdin: value})
	return err
}

func (p pod) remove(ctx context.Context, name string) {
	p.run(ctx, node.Cmd{Name: "podman", Args: []string{"secret", "rm", name}})
}

// consumers are the units of the Quadlets that claim name: a .container with a line Secret=<name>, or
// Secret=<name>,<options>; or a .kube whose Kubernetes YAML (Yaml=) names it, as a secretKeyRef does, which kube play
// reads at its start. The YAML is matched by the name as a whole word, so a .kube that names it for anything else is
// restarted too: a consumer is never missed. A job (units.Job) is not one: its timer starts it, and it reads the new
// value at its next run.
func (p pod) consumers(ctx context.Context, name string) []string {
	var out []string
	word := regexp.MustCompile(`(^|[^A-Za-z0-9_.-])` + regexp.QuoteMeta(name) + `($|[^A-Za-z0-9_.-])`)
	for _, q := range p.quadlets(ctx) {
		if units.Job(q.data) {
			continue
		}
		unit := strings.TrimSuffix(strings.TrimSuffix(q.file, ".container"), ".kube") + ".service"
		for _, line := range strings.Split(string(q.data), "\n") {
			line = strings.TrimSpace(line)
			if v, ok := strings.CutPrefix(line, "Secret="); ok && strings.HasSuffix(q.file, ".container") && (v == name || strings.HasPrefix(v, name+",")) {
				out = append(out, unit)
				break
			}
			if v, ok := strings.CutPrefix(line, "Yaml="); ok && strings.HasSuffix(q.file, ".kube") && word.Match(p.read(ctx, strings.TrimSpace(v))) {
				out = append(out, unit)
				break
			}
		}
	}
	return out
}

type quadlet struct {
	file string
	data []byte
}

// dir is this podman's Quadlet folder: root's, or the account's.
func (p pod) dir() string {
	if p.account == "" {
		return p.l.Node.Path(p.l.Quadlets)
	}
	return filepath.Join(p.home, ".config", "containers", "systemd")
}

// read is a file of this podman's Quadlet folder, read as its owner; nil when it cannot be read. A path that leaves the
// folder is not read.
func (p pod) read(ctx context.Context, file string) []byte {
	if file == "" || filepath.IsAbs(file) || strings.Contains("/"+file+"/", "/../") {
		return nil
	}
	path := filepath.Join(p.dir(), file)
	if p.account == "" {
		data, _ := os.ReadFile(path)
		return data
	}
	data, err := p.run(ctx, node.Cmd{Name: "cat", Args: []string{path}, Raw: true})
	if err != nil {
		return nil
	}
	return []byte(data)
}

// quadlets are the .container and .kube files of this podman's systemd: root's folder, or the account's, read as the
// account.
func (p pod) quadlets(ctx context.Context) []quadlet {
	var names []string
	if p.account == "" {
		for _, kind := range []string{"*.container", "*.kube"} {
			files, _ := filepath.Glob(filepath.Join(p.dir(), kind))
			for _, f := range files {
				names = append(names, filepath.Base(f))
			}
		}
	} else {
		list, err := p.run(ctx, node.Cmd{Name: "find", Args: []string{p.dir(), "-mindepth", "1", "-maxdepth", "1", "(", "-name", "*.container", "-o", "-name", "*.kube", ")", "-printf", "%f\n"}})
		if err != nil {
			return nil
		}
		names = strings.Fields(list)
	}
	sort.Strings(names)
	var out []quadlet
	for _, n := range names {
		if data := p.read(ctx, n); data != nil {
			out = append(out, quadlet{file: n, data: data})
		}
	}
	return out
}

// restart restarts every container that claims name, onto the value it has now: an undo's last step.
func (p pod) restart(ctx context.Context, name string) error {
	var errs []string
	for _, u := range p.consumers(ctx, name) {
		if _, err := p.ctl()(ctx, "restart", u); err != nil {
			errs = append(errs, err.Error())
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}

// settle restarts every container that claims name and watches each settle: a change's health.
func (p pod) settle(ctx context.Context, name string) error {
	for _, u := range p.consumers(ctx, name) {
		base, err := units.Restart(ctx, p.ctl(), u)
		if err != nil {
			return err
		}
		if err := units.Settle(ctx, p.ctl(), u, base, p.l.Window); err != nil {
			return err
		}
	}
	return nil
}
