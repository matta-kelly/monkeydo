// Package accounts is the lane for the accounts a node's rootless apps run as. git lists them in
// nodes/<node>/accounts, one account a line. Each account exists, has a home, has its own subuid and subgid range for
// rootless podman, and lingers, so its services run with no one logged in. An account that leaves git is no longer
// kept, and is left in place: its home holds an app's data, so monkeydo never deletes it.
//
// An account's line may give its login shell: "<name> shell=<path>", as "assembly shell=/bin/bash". A new account gets
// the shell its line gives, or /usr/sbin/nologin when it gives none. An account that exists is set to the shell its line
// gives at each tick (usermod --shell), so a shell changed by hand goes back to git's; a line with no shell leaves an
// existing account's shell as it is. A shell must be in the node's /etc/shells, as chsh(1) requires, or the change fails
// before it touches the account.
//
// The name containers is not an account: it is the range rootful Podman gives each container with UserNS=auto
// (podman-run(1)), at the place its manual names. The lane writes its line in /etc/subuid and /etc/subgid and makes no
// user. One that leaves git is left in place too: a container may still run in it.
//
// The same file declares groups, one line each: "group <name> [<member>,<member>...]". A group that is missing is
// created, and each declared member is added. The lane adds the members it declares and removes only a member it once
// added and no longer declares, so a member it did not add (a system group's own) is never touched. A group is never
// deleted. What it added is in its record as "member:<group>:<user>", and a group it made as "group:<name>".
package accounts

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/matta-kelly/monkeydo/engine"
	"github.com/matta-kelly/monkeydo/node"
)

// rangeSize is each account's subuid and subgid count, Debian's default.
const rangeSize = 65536

// pool is the name of rootful Podman's range for UserNS=auto, and podman-run(1)'s place for it: the top half of the
// 32-bit ids, clear of every account's.
const (
	pool      = "containers"
	poolStart = 2147483647
	poolCount = 2147483648
)

// NoLogin is the shell of a new account whose line gives none: it runs services and takes no login.
const NoLogin = "/usr/sbin/nologin"

var (
	name  = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	shell = regexp.MustCompile(`^/[A-Za-z0-9._/-]+$`)
)

// Lane is the accounts lane on one node.
type Lane struct {
	Node node.Node
}

func (Lane) Name() string { return "accounts" }

// Group is a group git declares and the members it gives it.
type Group struct {
	Name    string
	Members []string
}

// Account is an account git declares, and the login shell its line gives: empty for none.
type Account struct {
	Name  string
	Shell string
}

// Read is the node's account list in git: a missing file is no accounts.
func Read(src engine.Source) ([]Account, error) {
	accts, _, err := parse(src)
	return accts, err
}

// parse reads the node's accounts file: its accounts, and its groups.
func parse(src engine.Source) ([]Account, []Group, error) {
	f, err := os.Open(filepath.Join(src.Checkout, "nodes", src.Node, "accounts"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	seen := map[string]bool{}
	groups := map[string]*Group{}
	var out []Account
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if i := strings.Index(line, "#"); i >= 0 {
			line = strings.TrimSpace(line[:i])
		}
		if line == "" {
			continue
		}
		if fields := strings.Fields(line); fields[0] == "group" {
			g, err := parseGroup(fields[1:])
			if err != nil {
				return nil, nil, fmt.Errorf("accounts: %q: %w", line, err)
			}
			if groups[g.Name] != nil {
				return nil, nil, fmt.Errorf("accounts: group %q is declared twice", g.Name)
			}
			groups[g.Name] = &g
			continue
		}
		a, err := parseAccount(strings.Fields(line))
		if err != nil {
			return nil, nil, fmt.Errorf("accounts: %q: %w", line, err)
		}
		if seen[a.Name] {
			return nil, nil, fmt.Errorf("accounts: account %q is declared twice", a.Name)
		}
		seen[a.Name] = true
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	var gs []Group
	for _, g := range groups {
		gs = append(gs, *g)
	}
	sort.Slice(gs, func(i, j int) bool { return gs[i].Name < gs[j].Name })
	return out, gs, sc.Err()
}

// parseAccount reads an account's line: a name, and an optional "shell=<path>". The containers range has no user, so
// it has no shell.
func parseAccount(f []string) (Account, error) {
	if len(f) > 2 {
		return Account{}, errors.New(`want "<name> [shell=<path>]"`)
	}
	a := Account{Name: f[0]}
	if !name.MatchString(a.Name) || a.Name == "root" {
		return Account{}, fmt.Errorf("%q is not an account monkeydo may keep", a.Name)
	}
	if len(f) == 2 {
		s, ok := strings.CutPrefix(f[1], "shell=")
		if !ok || !shell.MatchString(s) || strings.Contains(s, "..") {
			return Account{}, fmt.Errorf(`%q is not "shell=<absolute path>"`, f[1])
		}
		if a.Name == pool {
			return Account{}, fmt.Errorf("%s is a range, not a user, so it has no shell", pool)
		}
		a.Shell = s
	}
	return a, nil
}

// parseGroup reads the fields after "group": a name, and an optional comma list of members.
func parseGroup(f []string) (Group, error) {
	if len(f) < 1 || len(f) > 2 {
		return Group{}, errors.New(`want "group <name> [<member>,<member>...]"`)
	}
	g := Group{Name: f[0]}
	if !name.MatchString(g.Name) || g.Name == "root" {
		return Group{}, fmt.Errorf("%q is not a group monkeydo may keep", g.Name)
	}
	seen := map[string]bool{}
	if len(f) == 2 {
		for _, m := range strings.Split(f[1], ",") {
			if !name.MatchString(m) || m == "root" {
				return Group{}, fmt.Errorf("%q is not a member monkeydo may add", m)
			}
			if !seen[m] {
				seen[m] = true
				g.Members = append(g.Members, m)
			}
		}
	}
	sort.Strings(g.Members)
	return g, nil
}

// Plan names each listed account that is missing, lacks its range or linger, or has a shell other than its line gives,
// and each kept account that left git.
func (l Lane) Plan(ctx context.Context, src engine.Source, owned []string) ([]engine.Change, []string, error) {
	accts, groups, err := parse(src)
	if err != nil {
		return nil, nil, err
	}
	var changes []engine.Change
	var want []string
	listed := map[string]bool{}
	for _, a := range accts {
		listed[a.Name] = true
		want = append(want, a.Name)
		s, err := look(ctx, l.Node, a.Name)
		if err != nil {
			return nil, nil, err
		}
		if !s.ok(a.Shell) {
			changes = append(changes, &change{n: l.Node, account: a.Name, shell: a.Shell, keep: true, was: s})
		}
	}
	var things []string
	for _, a := range owned {
		if strings.Contains(a, ":") {
			things = append(things, a)
		} else if !listed[a] {
			changes = append(changes, &change{n: l.Node, account: a, keep: false})
		}
	}
	gchanges, gwant, err := l.planGroups(ctx, groups, things)
	if err != nil {
		return nil, nil, err
	}
	return append(changes, gchanges...), append(want, gwant...), nil
}

// state is what the node has of an account: shell is its passwd's, empty for none.
type state struct {
	exists, subuid, subgid, linger bool
	shell                          string
}

// ok says whether the account is as git declares it: shell is the line's, and empty asks for none.
func (s state) ok(shell string) bool {
	return s.exists && s.subuid && s.subgid && s.linger && (shell == "" || s.shell == shell)
}

func look(ctx context.Context, n node.Node, a string) (state, error) {
	var s state
	if a == pool {
		// the pool is its two ranges only: no user, so nothing to exist or linger
		s.exists, s.linger = true, true
	} else if out, err := n.Run(ctx, "getent", "passwd", a); err == nil {
		s.exists = true
		// name:x:uid:gid:gecos:home:shell
		if f := strings.Split(strings.TrimSpace(out), ":"); len(f) == 7 {
			s.shell = f[6]
		}
	}
	var err error
	if s.subuid, err = hasRange(n, "/etc/subuid", a); err != nil {
		return s, err
	}
	if s.subgid, err = hasRange(n, "/etc/subgid", a); err != nil {
		return s, err
	}
	if s.exists && a != pool {
		out, err := n.Run(ctx, "loginctl", "show-user", a, "-p", "Linger", "--value")
		s.linger = err == nil && strings.TrimSpace(out) == "yes"
	}
	return s, nil
}

// ranges are the lines of a subuid or subgid file, as name -> [start, count].
func ranges(n node.Node, file string) (map[string][2]int, error) {
	f, ok, err := node.Read(n, file)
	if err != nil || !ok {
		return map[string][2]int{}, err
	}
	out := map[string][2]int{}
	for _, line := range strings.Split(string(f.Data), "\n") {
		parts := strings.Split(strings.TrimSpace(line), ":")
		if len(parts) != 3 {
			continue
		}
		start, err1 := strconv.Atoi(parts[1])
		count, err2 := strconv.Atoi(parts[2])
		if err1 == nil && err2 == nil {
			out[parts[0]] = [2]int{start, count}
		}
	}
	return out, nil
}

func hasRange(n node.Node, file, a string) (bool, error) {
	r, err := ranges(n, file)
	_, ok := r[a]
	return ok, err
}

// free is the start of the lowest range of rangeSize that no line of file overlaps, never below 100000, where Debian
// starts them: the first gap, so a range high up (the pool's) leaves room below it.
func free(n node.Node, file string) (int, error) {
	r, err := ranges(n, file)
	if err != nil {
		return 0, err
	}
	taken := make([][2]int, 0, len(r))
	for _, sc := range r {
		taken = append(taken, sc)
	}
	sort.Slice(taken, func(i, j int) bool { return taken[i][0] < taken[j][0] })
	next := 100000
	for _, sc := range taken {
		if next+rangeSize <= sc[0] {
			break
		}
		if end := sc[0] + sc[1]; end > next {
			next = end
		}
	}
	if next+rangeSize > poolStart && next < poolStart+poolCount {
		return 0, fmt.Errorf("%s has no free range of %d below %d", file, rangeSize, poolStart)
	}
	return next, nil
}

// addPool adds the pool's line to file, refused when it overlaps a range already there.
func addPool(n node.Node, file string) error {
	r, err := ranges(n, file)
	if err != nil {
		return err
	}
	for name, sc := range r {
		if sc[0] < poolStart+poolCount && poolStart < sc[0]+sc[1] {
			return fmt.Errorf("%s: %s's range overlaps the containers range %d:%d", file, name, poolStart, poolCount)
		}
	}
	f, ok, err := node.Read(n, file)
	if err != nil {
		return err
	}
	if !ok {
		f.Mode = 0o644
	}
	data := f.Data
	if len(data) > 0 && data[len(data)-1] != '\n' {
		data = append(data, '\n')
	}
	data = append(data, fmt.Sprintf("%s:%d:%d\n", pool, poolStart, poolCount)...)
	return node.Write(n, file, node.File{Data: data, Mode: f.Mode})
}

type change struct {
	n       node.Node
	account string
	shell   string // the line's shell, empty for none
	keep    bool
	was     state
}

func (c *change) Thing() string { return c.account }
func (c *change) Owned() bool   { return c.keep }

// Fix makes what the account lacks, and sets its shell to the line's. An account that left git is left in place, with
// nothing run.
func (c *change) Fix(ctx context.Context) (engine.Undo, error) {
	if !c.keep {
		return func(context.Context) error { return nil }, nil
	}
	if c.account == pool {
		return c.fixPool()
	}
	if c.shell != "" {
		if err := listed(c.n, c.shell); err != nil {
			return nil, err
		}
	}
	made, reshelled := false, false
	undo := func(ctx context.Context) error {
		if made {
			_, err := c.n.Run(ctx, "userdel", c.account)
			return err
		}
		if reshelled {
			_, err := c.n.Run(ctx, "usermod", "--shell", c.was.shell, c.account)
			return err
		}
		return nil
	}
	if !c.was.exists {
		sh := c.shell
		if sh == "" {
			sh = NoLogin
		}
		if _, err := c.n.Run(ctx, "useradd", "--create-home", "--shell", sh, c.account); err != nil {
			return undo, err
		}
		made = true
	} else if c.shell != "" && c.was.shell != c.shell {
		if _, err := c.n.Run(ctx, "usermod", "--shell", c.shell, c.account); err != nil {
			return undo, err
		}
		reshelled = true
	}
	// useradd may give the account a range itself (login.defs SUB_UID_COUNT); only a missing one is added
	for _, f := range []struct{ file, flag string }{{"/etc/subuid", "--add-subuids"}, {"/etc/subgid", "--add-subgids"}} {
		has, err := hasRange(c.n, f.file, c.account)
		if err != nil {
			return undo, err
		}
		if has {
			continue
		}
		start, err := free(c.n, f.file)
		if err != nil {
			return undo, err
		}
		r := fmt.Sprintf("%d-%d", start, start+rangeSize-1)
		if _, err := c.n.Run(ctx, "usermod", f.flag, r, c.account); err != nil {
			return undo, err
		}
	}
	if !c.was.linger {
		if _, err := c.n.Run(ctx, "loginctl", "enable-linger", c.account); err != nil {
			return undo, err
		}
	}
	return undo, nil
}

// fixPool writes the pool's line where it is missing; the undo puts each file back as it was.
func (c *change) fixPool() (engine.Undo, error) {
	var was []struct {
		file string
		f    node.File
		had  bool
	}
	undo := func(context.Context) error {
		for _, w := range was {
			if !w.had {
				continue
			}
			if err := node.Write(c.n, w.file, w.f); err != nil {
				return err
			}
		}
		return nil
	}
	for _, file := range []string{"/etc/subuid", "/etc/subgid"} {
		has, err := hasRange(c.n, file, pool)
		if err != nil {
			return undo, err
		}
		if has {
			continue
		}
		f, had, err := node.Read(c.n, file)
		if err != nil {
			return undo, err
		}
		was = append(was, struct {
			file string
			f    node.File
			had  bool
		}{file, f, had})
		if err := addPool(c.n, file); err != nil {
			return undo, err
		}
	}
	return undo, nil
}

// Healthy reads the account back: it exists, has both ranges, lingers, and has the line's shell.
func (c *change) Healthy(ctx context.Context) error {
	if !c.keep {
		return nil
	}
	s, err := look(ctx, c.n, c.account)
	if err != nil {
		return err
	}
	if !s.ok(c.shell) {
		return fmt.Errorf("%s after the change: exists %v, subuid %v, subgid %v, linger %v, shell %q (want %q)", c.account, s.exists, s.subuid, s.subgid, s.linger, s.shell, c.shell)
	}
	return nil
}

// listed proves a shell before an account is given it: it is in the node's /etc/shells, as chsh(1) requires of a login
// shell, so a shell the node lacks never locks an account out.
func listed(n node.Node, sh string) error {
	f, ok, err := node.Read(n, "/etc/shells")
	if err != nil {
		return err
	}
	if ok {
		for _, line := range strings.Split(string(f.Data), "\n") {
			if strings.TrimSpace(line) == sh {
				return nil
			}
		}
	}
	return fmt.Errorf("shell %s is not in the node's /etc/shells", sh)
}

// planGroups names each declared group that is missing, each declared member the group lacks, and each member the lane
// once added that git no longer declares. It returns, as what the lane owns, the groups it made and the members it
// added: a member that was in the group before the lane came is not in it. things are the lane's group and member
// records.
func (l Lane) planGroups(ctx context.Context, groups []Group, things []string) ([]engine.Change, []string, error) {
	prev := map[string]bool{}
	for _, t := range things {
		prev[t] = true
	}
	var changes []engine.Change
	var want []string
	declared := map[string]bool{}
	for _, g := range groups {
		gt := "group:" + g.Name
		members, exists, err := lookGroup(ctx, l.Node, g.Name)
		if err != nil {
			return nil, nil, err
		}
		if !exists {
			changes = append(changes, &groupChange{n: l.Node, group: g.Name, create: true})
			want = append(want, gt)
		} else if prev[gt] {
			want = append(want, gt)
		}
		for _, m := range g.Members {
			mt := memberThing(g.Name, m)
			declared[mt] = true
			switch {
			case !members[m]:
				changes = append(changes, &groupChange{n: l.Node, group: g.Name, member: m, add: true})
				want = append(want, mt)
			case prev[mt]:
				want = append(want, mt)
			}
		}
	}
	for _, t := range things {
		group, user, ok := splitMember(t)
		if !ok || declared[t] {
			continue
		}
		changes = append(changes, &groupChange{n: l.Node, group: group, member: user})
	}
	return changes, want, nil
}

func memberThing(group, user string) string { return "member:" + group + ":" + user }

func splitMember(t string) (group, user string, ok bool) {
	parts := strings.Split(t, ":")
	if len(parts) != 3 || parts[0] != "member" {
		return "", "", false
	}
	return parts[1], parts[2], true
}

// lookGroup reads a group's members from getent: "name:x:gid:a,b". A name getent does not know is no group.
func lookGroup(ctx context.Context, n node.Node, g string) (map[string]bool, bool, error) {
	out, err := n.Run(ctx, "getent", "group", g)
	if err != nil {
		return nil, false, nil
	}
	members := map[string]bool{}
	if parts := strings.Split(strings.TrimSpace(out), ":"); len(parts) == 4 {
		for _, m := range strings.Split(parts[3], ",") {
			if m != "" {
				members[m] = true
			}
		}
	}
	return members, true, nil
}

// groupChange is one step on a group: make it, add a member, or remove a member the lane added.
type groupChange struct {
	n      node.Node
	group  string
	member string
	create bool // make the group
	add    bool // add the member; false with a member is a removal
}

func (c *groupChange) Thing() string {
	if c.create {
		return "group:" + c.group
	}
	return memberThing(c.group, c.member)
}

// Owned is true for a group made and a member added, and false for a member removed.
func (c *groupChange) Owned() bool { return c.create || c.add }

func (c *groupChange) Fix(ctx context.Context) (engine.Undo, error) {
	switch {
	case c.create:
		if _, err := c.n.Run(ctx, "groupadd", "--system", c.group); err != nil {
			return nil, err
		}
		return func(ctx context.Context) error {
			_, err := c.n.Run(ctx, "groupdel", c.group)
			return err
		}, nil
	case c.add:
		if _, err := c.n.Run(ctx, "gpasswd", "--add", c.member, c.group); err != nil {
			return nil, err
		}
		return func(ctx context.Context) error {
			_, err := c.n.Run(ctx, "gpasswd", "--delete", c.member, c.group)
			return err
		}, nil
	}
	members, exists, err := lookGroup(ctx, c.n, c.group)
	if err != nil {
		return nil, err
	}
	if !exists || !members[c.member] {
		return func(context.Context) error { return nil }, nil
	}
	if _, err := c.n.Run(ctx, "gpasswd", "--delete", c.member, c.group); err != nil {
		return nil, err
	}
	return func(ctx context.Context) error {
		_, err := c.n.Run(ctx, "gpasswd", "--add", c.member, c.group)
		return err
	}, nil
}

func (c *groupChange) Healthy(ctx context.Context) error {
	members, exists, err := lookGroup(ctx, c.n, c.group)
	if err != nil {
		return err
	}
	switch {
	case c.create && !exists:
		return fmt.Errorf("group %s is missing after the change", c.group)
	case c.add && !members[c.member]:
		return fmt.Errorf("%s is not in group %s after the change", c.member, c.group)
	case !c.create && !c.add && members[c.member]:
		return fmt.Errorf("%s is still in group %s after the change", c.member, c.group)
	}
	return nil
}
