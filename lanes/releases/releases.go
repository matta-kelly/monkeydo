// Package releases is the lane for software a node runs that is neither a Debian package nor a container: a release
// another repo's CI built and published, pinned in git by its digest. git lists them in the folder nodes/<node>/releases,
// one file for each release, named as it, with its comment and its one line: name, version, source, digest, and
// bin=<path>[,<path>] for the programs every shell runs. The source is a tarball's https URL with the sha256 of the tarball, or an OCI
// artifact's reference on a registry with its manifest digest, pulled with the node's registry login (fetch.go).
//
// A release is kept at /usr/local/lib/<name>/<version>, with current linking the one git names and prev the one
// before it, so a program still running from the previous version keeps its files until it lets go. Older versions
// are removed. A switch that does not read back is put back to the previous version.
//
// An app's release is only fetched here: current is the version the app runs, so the containers lane moves it, when the
// app's units run the new one (MakeCurrent).
//
// Each program bin= names, a path in the release, is linked from /usr/local/bin by its file name, through current, so
// a new version needs no new link. A link the line no longer names, or of a release that left git, goes. A file in
// /usr/local/bin the lane did not link is never replaced.
package releases

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/matta-kelly/monkeydo/engine"
	"github.com/matta-kelly/monkeydo/node"
)

var (
	nameRe    = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
	versionRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]*$`)
	programRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]*$`)
	digestRe  = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	refRe     = regexp.MustCompile(`^[a-z0-9.-]+(:[0-9]+)?/[a-z0-9._/-]+$`)
)

// NotOwned are the names the lane never keeps: monkeydo itself is the bootstrap's to install.
var NotOwned = []string{"monkeydo"}

// Release is one pinned release in git.
type Release struct {
	Name, Version, Source, Digest string
	Bins                          []string // the programs linked from the bin folder: paths in the release
}

// artifact is whether the source is an OCI artifact on a registry, not a tarball's URL.
func (r Release) artifact() bool { return !strings.HasPrefix(r.Source, "https://") }

// Lane is the releases lane on one node. Dir and AuthFile have defaults.
type Lane struct {
	Node     node.Node
	Dir      string       // default /usr/local/lib
	BinDir   string       // default /usr/local/bin: where each program a release names is linked
	AuthFile string       // default /etc/dazoo/registry-auth.json: the registry login, used when it is on the node
	HTTP     *http.Client // default: a client with a five-minute limit
	Scheme   string       // the registry's scheme, default https (a test's registry may be plain http)
	Apps     []string     // the releases that run as apps: the lane fetches one, and the containers lane makes it current
	Time     Time         // the tick's time for downloads: none is no limit but the client's
	Blobs    string       // a store of fetched blobs (an OCI image layout) to read each blob from in place of the network
}

func (Lane) Name() string { return "releases" }

func (l Lane) paths() Lane {
	if l.Dir == "" {
		l.Dir = libDir
	}
	if l.BinDir == "" {
		l.BinDir = "/usr/local/bin"
	}
	if l.AuthFile == "" {
		l.AuthFile = "/etc/dazoo/registry-auth.json"
	}
	return l
}

// Read is the node's releases in git, each checked. The list is the folder nodes/<node>/releases: one file for each
// release, named as the release, with its comment and its one line. A node whose lanes name releases and has no folder
// is an error, never no releases: an empty list reads as every app having left git, and the lane would remove them all.
// Anything in the folder that is not a plain release file is an error, never skipped.
// The old one-file list is not read: a file where the folder belongs is an error too.
func Read(src engine.Source) ([]Release, error) {
	path := filepath.Join(src.Checkout, "nodes", src.Node, "releases")
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("releases: nodes/%s/releases is not there, so the node has no releases: refused, since an empty list would remove every release it holds", src.Node)
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("releases: nodes/%s/releases is not a folder: a node's releases are a file for each release in it", src.Node)
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}
	programs := map[string]string{}
	var out []Release
	for _, e := range entries {
		if !e.Type().IsRegular() || !nameRe.MatchString(e.Name()) {
			return nil, fmt.Errorf("releases: %s is not a plain release file named as its release", e.Name())
		}
		f, err := os.Open(filepath.Join(path, e.Name()))
		if err != nil {
			return nil, err
		}
		rels, err := parse(f, programs)
		_ = f.Close()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", e.Name(), err)
		}
		switch {
		case len(rels) == 0:
			return nil, fmt.Errorf("releases: %s holds no release line", e.Name())
		case len(rels) > 1:
			return nil, fmt.Errorf("releases: %s holds %d release lines, not one", e.Name(), len(rels))
		case rels[0].Name != e.Name():
			return nil, fmt.Errorf("releases: %s holds the release %s: a file is named as its release", e.Name(), rels[0].Name)
		}
		out = append(out, rels[0])
	}
	return out, nil // ReadDir sorts by name, and a release's name is its file's
}

// parse reads the release lines of one file, each checked. programs holds each program a release links, across the
// files of one read: two releases may not link the same one.
func parse(f io.Reader, programs map[string]string) ([]Release, error) {
	var out []Release
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if i := strings.Index(line, "#"); i >= 0 {
			line = line[:i]
		}
		fl := strings.Fields(line)
		if len(fl) == 0 {
			continue
		}
		if len(fl) < 4 || len(fl) > 5 {
			return nil, fmt.Errorf("releases: %q is not <name> <version> <source> <digest> [bin=<path>[,<path>]]", strings.TrimSpace(line))
		}
		r := Release{Name: fl[0], Version: fl[1], Source: fl[2], Digest: fl[3]}
		if len(fl) == 5 {
			list, ok := strings.CutPrefix(fl[4], "bin=")
			if !ok {
				return nil, fmt.Errorf("releases: %s: %q is not bin=<path>[,<path>]", r.Name, fl[4])
			}
			for _, p := range strings.Split(list, ",") {
				if p == "" || filepath.IsAbs(p) || filepath.Clean(p) != p || p == ".." || strings.HasPrefix(p, "../") || !programRe.MatchString(filepath.Base(p)) {
					return nil, fmt.Errorf("releases: %s: %q is not a path in the release", r.Name, p)
				}
				if other, ok := programs[filepath.Base(p)]; ok {
					return nil, fmt.Errorf("releases: %s and %s both link %s", other, r.Name, filepath.Base(p))
				}
				programs[filepath.Base(p)] = r.Name
				r.Bins = append(r.Bins, p)
			}
		}
		switch {
		case !nameRe.MatchString(r.Name):
			return nil, fmt.Errorf("releases: %q is not a release name", r.Name)
		case !versionRe.MatchString(r.Version) || r.Version == "current" || r.Version == "prev":
			return nil, fmt.Errorf("releases: %s: %q is not a version", r.Name, r.Version)
		case !digestRe.MatchString(r.Digest):
			return nil, fmt.Errorf("releases: %s: %q is not sha256:<64 hex>", r.Name, r.Digest)
		case r.artifact() && !refRe.MatchString(r.Source):
			return nil, fmt.Errorf("releases: %s: %q is neither an https URL nor a registry reference", r.Name, r.Source)
		}
		for _, no := range NotOwned {
			if r.Name == no {
				return nil, fmt.Errorf("releases: %s is not monkeydo's to keep", r.Name)
			}
		}
		out = append(out, r)
	}
	return out, sc.Err()
}

// libDir is where releases are kept.
const libDir = "/usr/local/lib"

// marker is the file in a version's folder that names the digest it was installed from.
const marker = ".monkeydo-digest"

// provenanceFile is the file in a version's folder that holds the provenance its artifact named when it was installed
// (an artifact only), so a later tick reports it with no registry call.
const provenanceFile = ".monkeydo-provenance"

func (l Lane) home(name string) string { return filepath.Join(l.Dir, name) }

// installed is whether current is r's version, installed from r's digest, with its programs linked.
func (l Lane) installed(r Release) bool {
	return l.fetched(r) && l.linked(r)
}

// fetched is whether current is r's version, installed from r's digest.
func (l Lane) fetched(r Release) bool {
	home := l.Node.Path(l.home(r.Name))
	cur, err := os.Readlink(filepath.Join(home, "current"))
	if err != nil || cur != r.Version {
		return false
	}
	got, err := os.ReadFile(filepath.Join(home, r.Version, marker))
	return err == nil && strings.TrimSpace(string(got)) == r.Digest
}

// target is where the link of a program at path in release name points: through current, as the node sees it.
func (l Lane) target(name, path string) string { return filepath.Join(l.Dir, name, "current", path) }

// links is the links in the bin folder that point into release name's current: file name -> target.
func (l Lane) links(name string) map[string]string {
	out := map[string]string{}
	bin := l.Node.Path(l.BinDir)
	entries, _ := os.ReadDir(bin)
	prefix := filepath.Join(l.Dir, name, "current") + "/"
	for _, e := range entries {
		t, err := os.Readlink(filepath.Join(bin, e.Name()))
		if err == nil && strings.HasPrefix(t, prefix) {
			out[e.Name()] = t
		}
	}
	return out
}

// linked is whether the bin folder links exactly r's programs.
func (l Lane) linked(r Release) bool {
	want := map[string]string{}
	for _, p := range r.Bins {
		want[filepath.Base(p)] = l.target(r.Name, p)
	}
	return reflect.DeepEqual(want, l.links(r.Name))
}

// link makes the bin folder link exactly the programs given (file name -> target) for release name: each one missing
// is linked, and each of name's links not given goes. A file there that is not name's link is refused, never replaced.
func (l Lane) link(name string, want map[string]string) error {
	bin := l.Node.Path(l.BinDir)
	have := l.links(name)
	for base := range have {
		if _, ok := want[base]; !ok {
			if err := os.Remove(filepath.Join(bin, base)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	if len(want) == 0 {
		return nil
	}
	if err := os.MkdirAll(bin, 0o755); err != nil {
		return err
	}
	for base, target := range want {
		if have[base] == target {
			continue
		}
		if _, ok := have[base]; !ok {
			if _, err := os.Lstat(filepath.Join(bin, base)); err == nil {
				return fmt.Errorf("%s is there and is not %s's link: it is left as it is", filepath.Join(l.BinDir, base), name)
			}
		}
		if err := link(bin, base, target); err != nil {
			return err
		}
	}
	return nil
}

// Plan fetches each app's release that is not on the node, installs each other release whose current is not git's version
// and digest, and removes each it kept that left git.
func (l Lane) Plan(ctx context.Context, src engine.Source, owned []string) ([]engine.Change, []string, error) {
	l = l.paths()
	want, err := Read(src)
	if err != nil {
		return nil, nil, err
	}
	var changes []engine.Change
	var names []string
	downloads := &share{time: l.Time}
	listed := map[string]bool{}
	for _, r := range want {
		listed[r.Name] = true
		names = append(names, r.Name)
		if slices.Contains(l.Apps, r.Name) {
			if !Staged(l.Node, r) || !l.linked(r) {
				changes = append(changes, &change{l: l, r: r, keep: true, app: true, downloads: downloads})
				if !Staged(l.Node, r) {
					downloads.left++
				}
			}
		} else if !l.installed(r) {
			fresh := !l.fetched(r)
			changes = append(changes, &change{l: l, r: r, keep: true, fresh: fresh, downloads: downloads})
			if fresh {
				downloads.left++
			}
		}
	}
	for _, name := range owned {
		if !listed[name] {
			changes = append(changes, &change{l: l, r: Release{Name: name}, keep: false})
		}
	}
	return changes, names, nil
}

// Releases says what the node holds of each release git lists: its app and build, the digest it was installed from,
// and the provenance kept with it. It reads the node, so a release that did not install shows what is still there, and
// one with nothing there is left out. changed names the releases this tick changed.
func (l Lane) Releases(src engine.Source, changed map[string]bool) []engine.ReleaseStatus {
	l = l.paths()
	want, err := Read(src)
	if err != nil {
		return nil
	}
	var out []engine.ReleaseStatus
	for _, r := range want {
		home := l.Node.Path(l.home(r.Name))
		build, err := os.Readlink(filepath.Join(home, "current"))
		if err != nil {
			continue
		}
		got, err := os.ReadFile(filepath.Join(home, build, marker))
		if err != nil {
			continue
		}
		var prov Provenance
		if data, err := os.ReadFile(filepath.Join(home, build, provenanceFile)); err == nil {
			_ = json.Unmarshal(data, &prov) // a file that does not read is no provenance
		}
		out = append(out, engine.ReleaseStatus{App: r.Name, Build: build, Digest: strings.TrimSpace(string(got)),
			Revision: prov.Revision, Source: prov.Source, Changed: changed[r.Name]})
	}
	return out
}

type change struct {
	l    Lane
	r    Release
	keep bool // false: the release left git, and its folder goes
	// fresh: git's version is not in place yet. false for a release whose version is there and only its links change
	fresh bool
	// app: the release runs as an app, so the lane only fetches it. It is current when its units run it (MakeCurrent)
	app bool
	// downloads is shared by the changes of a tick: each takes its part of the time
	downloads *share
}

// Staged is whether the version r pins is on the node, from r's digest, current or not.
func Staged(n node.Node, r Release) bool {
	got, err := os.ReadFile(n.Path(filepath.Join(libDir, r.Name, r.Version, marker)))
	return err == nil && strings.TrimSpace(string(got)) == r.Digest
}

// Running is the version of an app that runs, "" for one that never did: what its current link names.
func Running(n node.Node, app string) string {
	v, _ := os.Readlink(n.Path(filepath.Join(libDir, app, "current")))
	return v
}

// MakeCurrent makes version the app's current one, and the one before it prev. It is the last step of an app's deploy,
// taken when each of its units runs that version, so nothing can fail after current moves, and nothing has to put it back.
// Then a version that is neither goes: one that was fetched and that the app never took is held by nothing.
func MakeCurrent(n node.Node, app, version string) error {
	home := n.Path(filepath.Join(libDir, app))
	before := Running(n, app)
	beforePrev, _ := os.Readlink(filepath.Join(home, "prev"))
	if before != "" {
		if err := link(home, "prev", before); err != nil {
			return err
		}
	}
	if err := link(home, "current", version); err != nil {
		if beforePrev == "" {
			return errors.Join(err, rmLink(home, "prev"))
		}
		return errors.Join(err, link(home, "prev", beforePrev))
	}
	clean(home, version, before)
	return nil
}

func (c *change) Thing() string { return c.r.Name }
func (c *change) Owned() bool   { return c.keep }

// App says the release this change is for: a release git keeps, and whether it puts a new version in place.
func (c *change) App() (engine.AppRef, bool) {
	return engine.AppRef{App: c.r.Name, Version: c.r.Version, New: c.fresh}, c.keep
}

func (c *change) Fix(ctx context.Context) (engine.Undo, error) {
	home := c.l.Node.Path(c.l.home(c.r.Name))
	if !c.keep {
		if err := c.l.link(c.r.Name, nil); err != nil {
			return nil, err
		}
		return engine.NoWayBack("the release's folder is removed: git's line for it fetches it again"), os.RemoveAll(home)
	}
	want := map[string]string{}
	for _, p := range c.r.Bins {
		want[filepath.Base(p)] = c.l.target(c.r.Name, p)
	}
	linksBefore := c.l.links(c.r.Name)
	relink := func(context.Context) error { return c.l.link(c.r.Name, linksBefore) }
	if c.l.fetched(c.r) {
		// the version is in place: only its links change
		return relink, c.l.link(c.r.Name, want)
	}
	if err := os.MkdirAll(home, 0o755); err != nil {
		return nil, err
	}
	before, _ := os.Readlink(filepath.Join(home, "current"))
	beforePrev, _ := os.Readlink(filepath.Join(home, "prev"))
	dir := filepath.Join(home, c.r.Version)
	_, hadDir := os.Stat(dir)
	if c.app {
		if !Staged(c.l.Node, c.r) {
			if before == c.r.Version {
				return nil, fmt.Errorf("%s runs %s from another digest: publish the change as a new version", c.r.Name, c.r.Version)
			}
			if err := c.fetch(ctx, home, dir); err != nil {
				return nil, err
			}
			clean(home, c.r.Version, before, beforePrev)
		}
		// a program of the app is linked through current, so its link holds for each version the app takes
		return relink, c.l.link(c.r.Name, want)
	}
	undo := func(context.Context) error {
		var errs []error
		if before != "" {
			errs = append(errs, link(home, "current", before))
		} else {
			errs = append(errs, rmLink(home, "current"))
		}
		if beforePrev != "" {
			errs = append(errs, link(home, "prev", beforePrev))
		} else {
			errs = append(errs, rmLink(home, "prev"))
		}
		if hadDir != nil && c.r.Version != before && c.r.Version != beforePrev {
			errs = append(errs, os.RemoveAll(dir))
		}
		errs = append(errs, relink(ctx))
		return errors.Join(errs...)
	}
	if err := c.fetch(ctx, home, dir); err != nil {
		return undo, err
	}
	if before != "" && before != c.r.Version {
		if err := link(home, "prev", before); err != nil {
			return undo, err
		}
	}
	if err := link(home, "current", c.r.Version); err != nil {
		return undo, err
	}
	// a version neither current nor prev is held by nothing: it goes
	if before == c.r.Version {
		clean(home, before, beforePrev)
	} else {
		clean(home, c.r.Version, before)
	}
	return undo, c.l.link(c.r.Name, want)
}

// clean removes each version in home but keep.
func clean(home string, keep ...string) {
	entries, _ := os.ReadDir(home)
	for _, e := range entries {
		if e.IsDir() && !slices.Contains(keep, e.Name()) && !strings.HasPrefix(e.Name(), ".") {
			_ = os.RemoveAll(filepath.Join(home, e.Name()))
		}
	}
}

// fetch puts the release in dir (paths on this machine, under the node's root), proved by its digest, through a folder beside it renamed into place. A dir already
// there from another digest (the same version republished) is replaced.
func (c *change) fetch(ctx context.Context, home, dir string) error {
	tmp, err := os.MkdirTemp(home, ".new-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	got := filepath.Join(tmp, "got")
	if err := os.Mkdir(got, 0o755); err != nil {
		return err
	}
	root := filepath.Join(tmp, "root")
	if err := os.Mkdir(root, 0o755); err != nil {
		return err
	}
	dctx, done, err := c.downloads.take(ctx)
	if err != nil {
		return err
	}
	defer done()
	var prov Provenance
	if c.r.artifact() {
		prov, err = c.l.fetchArtifact(dctx, c.r, got)
	} else {
		err = c.l.fetchTarball(dctx, c.r, got)
	}
	if err != nil {
		if dctx.Err() != nil {
			return context.Cause(dctx)
		}
		return err
	}
	files, err := os.ReadDir(got)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return fmt.Errorf("%s holds no file", c.r.Source)
	}
	for _, f := range files {
		p := filepath.Join(got, f.Name())
		if isTar(f.Name()) {
			if err := untar(p, root); err != nil {
				return fmt.Errorf("%s: %v", f.Name(), err)
			}
		} else if err := os.Rename(p, filepath.Join(root, f.Name())); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(root, marker), []byte(c.r.Digest+"\n"), 0o644); err != nil {
		return err
	}
	if prov != (Provenance{}) {
		data, err := json.Marshal(prov)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(root, provenanceFile), append(data, '\n'), 0o644); err != nil {
			return err
		}
	}
	if err := os.Chmod(root, 0o755); err != nil {
		return err
	}
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	return os.Rename(root, dir)
}

// Healthy reads back what Fix did: current is git's version, from git's digest, with its programs linked; or the
// folder and its links are gone.
func (c *change) Healthy(context.Context) error {
	if !c.keep {
		if _, err := os.Stat(c.l.Node.Path(c.l.home(c.r.Name))); err == nil {
			return fmt.Errorf("%s is still there after its removal", c.l.home(c.r.Name))
		}
		if left := c.l.links(c.r.Name); len(left) != 0 {
			return fmt.Errorf("%s still links %v after its removal", c.l.BinDir, left)
		}
		return nil
	}
	if c.app {
		if !Staged(c.l.Node, c.r) {
			return fmt.Errorf("%s %s is not there from %s", c.r.Name, c.r.Version, c.r.Digest)
		}
	} else if !c.l.fetched(c.r) {
		return fmt.Errorf("%s/current is not %s from %s", c.l.home(c.r.Name), c.r.Version, c.r.Digest)
	}
	if !c.l.linked(c.r) {
		return fmt.Errorf("%s does not link exactly %s's programs %v", c.l.BinDir, c.r.Name, c.r.Bins)
	}
	return nil
}

// link points home/name at target, replacing it in one rename.
func link(home, name, target string) error {
	tmp := filepath.Join(home, "."+name+".new")
	_ = os.Remove(tmp)
	if err := os.Symlink(target, tmp); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(home, name))
}

func rmLink(home, name string) error {
	err := os.Remove(filepath.Join(home, name))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func isTar(name string) bool {
	return strings.HasSuffix(name, ".tar") || strings.HasSuffix(name, ".tar.gz") || strings.HasSuffix(name, ".tgz")
}

// untar unpacks regular files, folders and symlinks into dir. A path that leaves dir, or a link that points out of it,
// is refused: the release is data from another repo.
func untar(file, dir string) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	var r io.Reader = f
	if !strings.HasSuffix(file, ".tar") {
		gz, err := gzip.NewReader(f)
		if err != nil {
			return err
		}
		defer gz.Close()
		r = gz
	}
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := filepath.Clean(h.Name)
		if name == "." {
			continue
		}
		if filepath.IsAbs(name) || name == ".." || strings.HasPrefix(name, "../") {
			return fmt.Errorf("%s leaves the release", h.Name)
		}
		p := filepath.Join(dir, name)
		mode := os.FileMode(0o644)
		if h.FileInfo().Mode().Perm()&0o111 != 0 {
			mode = 0o755
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(p, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				return err
			}
			out, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, tr); err != nil {
				_ = out.Close()
				return err
			}
			if err := out.Close(); err != nil {
				return err
			}
		case tar.TypeSymlink:
			target := filepath.Clean(filepath.Join(filepath.Dir(name), h.Linkname))
			if filepath.IsAbs(h.Linkname) || target == ".." || strings.HasPrefix(target, "../") {
				return fmt.Errorf("%s links out of the release", h.Name)
			}
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				return err
			}
			if err := os.Symlink(h.Linkname, p); err != nil {
				return err
			}
		case tar.TypeXGlobalHeader:
			// git archive writes the commit here: not a file
		default:
			return fmt.Errorf("%s is not a file, folder or symlink", h.Name)
		}
	}
}
