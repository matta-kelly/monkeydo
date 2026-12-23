package releases

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"github.com/matta-kelly/monkeydo/internal/releasetest"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/matta-kelly/monkeydo/engine"
	"github.com/matta-kelly/monkeydo/node"
)

// archive is a tar of files (name -> content; a name ending in * is executable, -> is a symlink), gzipped or not.
func archive(t *testing.T, gz bool, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	var w *tar.Writer
	var z *gzip.Writer
	if gz {
		z = gzip.NewWriter(&buf)
		w = tar.NewWriter(z)
	} else {
		w = tar.NewWriter(&buf)
	}
	for name, content := range files {
		if target, ok := strings.CutPrefix(content, "->"); ok {
			_ = w.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeSymlink, Linkname: target})
			continue
		}
		mode := int64(0o644)
		if n, ok := strings.CutSuffix(name, "*"); ok {
			name, mode = n, 0o755
		}
		_ = w.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: int64(len(content)), Typeflag: tar.TypeReg})
		_, _ = w.Write([]byte(content))
	}
	_ = w.Close()
	if z != nil {
		_ = z.Close()
	}
	return buf.Bytes()
}

func digest(b []byte) string {
	s := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(s[:])
}

// web is a stand-in for the internet: a TLS server that serves tarballs by path, and a registry that serves each
// artifact's manifest and layers by digest, to a bearer token it gives only for the node's login.
type web struct {
	srv       *httptest.Server
	files     map[string][]byte // path -> body
	blobs     map[string][]byte // digest -> body
	manifests map[string][]byte // repo@digest -> body
	login     string            // base64 user:password the token service takes; "" takes anyone
	pulls     int
}

func (wb *web) ServeHTTP(rw http.ResponseWriter, req *http.Request) {
	p := req.URL.Path
	switch {
	case p == "/token":
		if wb.login != "" && req.Header.Get("Authorization") != "Basic "+wb.login {
			rw.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = rw.Write([]byte(`{"token":"t0k"}`))
	case strings.HasPrefix(p, "/v2/"):
		if req.Header.Get("Authorization") != "Bearer t0k" {
			rw.Header().Set("WWW-Authenticate", `Bearer realm="`+wb.srv.URL+`/token",service="reg",scope="repository:x:pull"`)
			rw.WriteHeader(http.StatusUnauthorized)
			return
		}
		rest := strings.TrimPrefix(p, "/v2/")
		if repo, dg, ok := strings.Cut(rest, "/manifests/"); ok {
			body, found := wb.manifests[repo+"@"+dg]
			if !found {
				rw.WriteHeader(http.StatusNotFound)
				return
			}
			wb.pulls++
			_, _ = rw.Write(body)
			return
		}
		if _, dg, ok := strings.Cut(rest, "/blobs/"); ok {
			body, found := wb.blobs[dg]
			if !found {
				rw.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = rw.Write(body)
			return
		}
		rw.WriteHeader(http.StatusNotFound)
	default:
		body, found := wb.files[p]
		if !found {
			rw.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = rw.Write(body)
	}
}

// artifact publishes layers (title -> body) as an artifact at repo, and returns its reference and manifest digest.
func (wb *web) artifact(repo string, layers map[string][]byte) (string, string) {
	return wb.annotated(repo, layers, "")
}

// annotated is artifact with the manifest's own annotations (a JSON object), as crate ships them.
func (wb *web) annotated(repo string, layers map[string][]byte, annotations string) (string, string) {
	var ls []string
	for title, body := range layers {
		d := digest(body)
		wb.blobs[d] = body
		ls = append(ls, `{"mediaType":"application/x-tar","digest":"`+d+`","size":`+strconv.Itoa(len(body))+`,"annotations":{"org.opencontainers.image.title":"`+title+`"}}`)
	}
	m := []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","artifactType":"application/vnd.dazoo.quadlets","layers":[` + strings.Join(ls, ",") + `]` + annotationsField(annotations) + `}`)
	d := digest(m)
	wb.manifests[repo+"@"+d] = m
	return strings.TrimPrefix(wb.srv.URL, "https://") + "/" + repo, d
}

func annotationsField(a string) string {
	if a == "" {
		return ""
	}
	return `,"annotations":` + a
}

type world struct {
	t        *testing.T
	checkout string
	web      *web
	node     *node.Fake
	rec      *engine.Record
	log      bytes.Buffer
}

func newWorld(t *testing.T) *world {
	t.Helper()
	rec, err := engine.LoadRecord(filepath.Join(t.TempDir(), "record.json"))
	if err != nil {
		t.Fatal(err)
	}
	wb := &web{files: map[string][]byte{}, blobs: map[string][]byte{}, manifests: map[string][]byte{}}
	wb.srv = httptest.NewTLSServer(wb)
	t.Cleanup(wb.srv.Close)
	return &world{t: t, checkout: t.TempDir(), web: wb, node: &node.Fake{Root: t.TempDir()}, rec: rec}
}

func (w *world) list(content string) {
	if err := releasetest.Write(filepath.Join(w.checkout, "nodes", "mutable", "n", "releases"), content); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) tick() engine.Result {
	w.log.Reset()
	return engine.Run(context.Background(), engine.Source{Checkout: w.checkout, Node: "mutable/n"}, []engine.Lane{Lane{Node: w.node, HTTP: w.web.srv.Client()}}, w.rec, &w.log)
}

func (w *world) at(p string) string { return w.node.Path(filepath.Join("/usr/local/lib", p)) }

func (w *world) crate(version string) (line string) {
	path := "/matta-kelly/crate/releases/download/" + version + "/crate-linux-amd64.tar.gz"
	url := w.web.srv.URL + path
	data := archive(w.t, true, map[string]string{"bin/crate*": "crate " + version, "hooks/pre-receive*": "#!/bin/sh", "COMMIT": "abc"})
	w.web.files[path] = data
	return "crate " + version + " " + url + " " + digest(data) + "\n"
}

func TestATarballIsFetchedProvedAndMadeCurrent(t *testing.T) {
	w := newWorld(t)
	w.list("# crate, for every crate user\n" + w.crate("v3.4.0"))

	res := w.tick()

	if !res.OK() {
		t.Fatalf("log:\n%s", w.log.String())
	}
	if cur, _ := os.Readlink(w.at("crate/current")); cur != "v3.4.0" {
		t.Fatalf("current -> %q", cur)
	}
	info, err := os.Stat(w.at("crate/current/bin/crate"))
	if err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("bin/crate: %v %v", err, info)
	}
	if !reflect.DeepEqual(w.rec.Owned("releases"), []string{"crate"}) {
		t.Fatalf("owned = %v", w.rec.Owned("releases"))
	}
}

func TestATarballThatDoesNotMatchItsDigestIsRefusedAndNothingChanges(t *testing.T) {
	w := newWorld(t)
	line := w.crate("v3.4.0")
	for p := range w.web.files {
		w.web.files[p] = append(w.web.files[p], 0) // tampered after it was pinned
	}
	w.list(line)

	res := w.tick()

	if res.OK() || !strings.Contains(w.log.String(), "does not match its pinned digest") {
		t.Fatalf("log:\n%s", w.log.String())
	}
	if entries, _ := os.ReadDir(w.at("crate")); len(entries) != 0 {
		t.Fatalf("left behind: %v", entries)
	}
}

func TestANewVersionSwapsCurrentKeepsPrevAndDropsOlder(t *testing.T) {
	w := newWorld(t)
	for _, v := range []string{"v3.3.0", "v3.4.0", "v3.5.0"} {
		w.list(w.crate(v))
		if res := w.tick(); !res.OK() {
			t.Fatalf("%s: log:\n%s", v, w.log.String())
		}
	}
	cur, _ := os.Readlink(w.at("crate/current"))
	prev, _ := os.Readlink(w.at("crate/prev"))
	_, oldErr := os.Stat(w.at("crate/v3.3.0"))
	if cur != "v3.5.0" || prev != "v3.4.0" || !os.IsNotExist(oldErr) {
		t.Fatalf("current %q, prev %q, v3.3.0 %v", cur, prev, oldErr)
	}
}

func TestAnArtifactIsPulledByDigestWithTheLoginAndUnpacked(t *testing.T) {
	w := newWorld(t)
	w.web.login = base64.StdEncoding.EncodeToString([]byte("puller:secret"))
	host := strings.TrimPrefix(w.web.srv.URL, "https://")
	authfile := `{"auths":{"` + host + `":{"auth":"` + w.web.login + `"}}}`
	if err := node.Write(w.node, "/etc/dazoo/registry-auth.json", node.File{Data: []byte(authfile), Mode: 0o600}); err != nil {
		t.Fatal(err)
	}
	ref, dg := w.web.artifact("matta-kelly/landl-db-deploy", map[string][]byte{
		"quadlets.tar": archive(t, false, map[string]string{"code-location.container": "[Container]\nImage=x\n"}),
	})
	w.list("landl-db sha-81cb33b " + ref + " " + dg + "\n")

	res := w.tick()

	if !res.OK() || w.web.pulls != 1 {
		t.Fatalf("pulls %d; log:\n%s", w.web.pulls, w.log.String())
	}
	if data, err := os.ReadFile(w.at("landl-db/current/code-location.container")); err != nil || !strings.Contains(string(data), "Image=x") {
		t.Fatalf("unpacked: %v %q", err, data)
	}
	if strings.Contains(w.log.String(), "secret") || strings.Contains(strings.Join(w.node.Calls(), "\n"), "secret") {
		t.Fatal("the login reached the log or a command line")
	}
}

func TestAnArtifactWithNoLoginIsRefusedByAPrivateRegistry(t *testing.T) {
	w := newWorld(t)
	w.web.login = base64.StdEncoding.EncodeToString([]byte("puller:secret"))
	ref, dg := w.web.artifact("matta-kelly/landl-db-deploy", map[string][]byte{"q.tar": archive(t, false, map[string]string{"a": "b"})})
	w.list("landl-db sha-1 " + ref + " " + dg + "\n")
	if res := w.tick(); res.OK() || !strings.Contains(w.log.String(), "refused a pull token") {
		t.Fatalf("log:\n%s", w.log.String())
	}
}

func TestAnArtifactWhoseLayerWasSwappedIsRefused(t *testing.T) {
	w := newWorld(t)
	ref, dg := w.web.artifact("matta-kelly/x", map[string][]byte{"q.tar": archive(t, false, map[string]string{"a": "b"})})
	for d := range w.web.blobs {
		w.web.blobs[d] = archive(t, false, map[string]string{"a": "evil"})
	}
	w.list("x 1 " + ref + " " + dg + "\n")
	if res := w.tick(); res.OK() || !strings.Contains(w.log.String(), "does not match its digest") {
		t.Fatalf("log:\n%s", w.log.String())
	}
}

func TestAnArchiveThatLeavesItsFolderIsRefused(t *testing.T) {
	for _, files := range []map[string]string{{"../../etc/cron.d/x": "boom"}, {"hooks/x": "->/etc/shadow"}, {"a/b": "->../../../etc"}} {
		w := newWorld(t)
		url := w.web.srv.URL + "/bad.tar.gz"
		data := archive(t, true, files)
		w.web.files["/bad.tar.gz"] = data
		w.list("bad 1.0 " + url + " " + digest(data) + "\n")
		if res := w.tick(); res.OK() {
			t.Fatalf("%v was not refused", files)
		}
		if _, err := os.Stat(w.node.Path("/etc/cron.d/x")); err == nil {
			t.Fatal("a file was written outside the release")
		}
	}
}

func TestAReleaseThatLeavesGitIsRemoved(t *testing.T) {
	w := newWorld(t)
	w.list(w.crate("v3.4.0"))
	w.tick()
	w.list("")
	if res := w.tick(); !res.OK() {
		t.Fatalf("log:\n%s", w.log.String())
	}
	if _, err := os.Stat(w.at("crate")); !os.IsNotExist(err) || len(w.rec.Owned("releases")) != 0 {
		t.Fatalf("still there: %v, owned %v", err, w.rec.Owned("releases"))
	}
}

func TestASecondTickChangesNothing(t *testing.T) {
	w := newWorld(t)
	w.list(w.crate("v3.4.0"))
	w.tick()
	before := len(w.node.Calls())
	if res := w.tick(); !res.OK() || w.log.Len() != 0 || len(w.node.Calls()) != before {
		t.Fatalf("ok %v, log %q, calls %v", res.OK(), w.log.String(), w.node.Calls()[before:])
	}
}

// bin is where the program file name is linked on the node.
func (w *world) bin(name string) string { return w.node.Path(filepath.Join("/usr/local/bin", name)) }

func TestAReleaseLinksItsProgramsIntoBinThroughCurrent(t *testing.T) {
	w := newWorld(t)
	for _, v := range []string{"v3.4.0", "v3.5.0"} {
		w.list(strings.TrimSuffix(w.crate(v), "\n") + " bin=bin/crate\n")
		if res := w.tick(); !res.OK() {
			t.Fatalf("%s: log:\n%s", v, w.log.String())
		}
		if got, _ := os.Readlink(w.bin("crate")); got != "/usr/local/lib/crate/current/bin/crate" {
			t.Fatalf("%s: bin/crate -> %q", v, got)
		}
		if data, err := os.ReadFile(w.at("crate/current/bin/crate")); err != nil || string(data) != "crate "+v {
			t.Fatalf("%s: the program is %q, %v", v, data, err)
		}
	}
}

func TestALinkTheLineDropsGoesAndSoDoTheLinksOfAReleaseThatLeftGit(t *testing.T) {
	w := newWorld(t)
	line := strings.TrimSuffix(w.crate("v3.4.0"), "\n")
	w.list(line + " bin=bin/crate,hooks/pre-receive\n")
	if res := w.tick(); !res.OK() {
		t.Fatalf("log:\n%s", w.log.String())
	}
	w.list(line + " bin=bin/crate\n")
	if res := w.tick(); !res.OK() {
		t.Fatalf("log:\n%s", w.log.String())
	}
	if _, err := os.Lstat(w.bin("pre-receive")); !os.IsNotExist(err) {
		t.Fatalf("pre-receive is still linked: %v", err)
	}
	if _, err := os.Lstat(w.bin("crate")); err != nil {
		t.Fatalf("crate lost its link: %v", err)
	}
	w.list("")
	if res := w.tick(); !res.OK() {
		t.Fatalf("log:\n%s", w.log.String())
	}
	if _, err := os.Lstat(w.bin("crate")); !os.IsNotExist(err) {
		t.Fatalf("crate is still linked after the release left git: %v", err)
	}
}

func TestALinkIsNeverPutOverAFileTheLaneDidNotMake(t *testing.T) {
	w := newWorld(t)
	if err := node.Write(w.node, "/usr/local/bin/crate", node.File{Data: []byte("mine"), Mode: 0o755}); err != nil {
		t.Fatal(err)
	}
	w.list(strings.TrimSuffix(w.crate("v3.4.0"), "\n") + " bin=bin/crate\n")
	if res := w.tick(); res.OK() || !strings.Contains(w.log.String(), "is not crate's link") {
		t.Fatalf("log:\n%s", w.log.String())
	}
	if data, _ := os.ReadFile(w.bin("crate")); string(data) != "mine" {
		t.Fatalf("the file was replaced: %q", data)
	}
}

func TestABadListIsRefusedWhole(t *testing.T) {
	d := digest([]byte("x"))
	for _, bad := range []string{
		"crate v3 https://x/y.tar.gz\n",                // no digest
		"crate v3 https://x/y.tar.gz sha256:abc\n",     // short digest
		"crate v3 http://x/y.tar.gz " + d + "\n",       // not https
		"crate current https://x/y.tar.gz " + d + "\n", // a reserved name
		"monkeydo 1.0 https://x/y.tar.gz " + d + "\n",  // the bootstrap's
		"Crate v3 https://x/y.tar.gz " + d + "\n",      // a bad name
		"crate v3 https://x/a.tar.gz " + d + "\ncrate v4 https://x/b.tar.gz " + d + "\n",
		"crate v3 https://x/y.tar.gz " + d + " bin=../../etc/x\n",                              // a program outside the release
		"crate v3 https://x/y.tar.gz " + d + " bin=/usr/bin/x\n",                               // an absolute path
		"crate v3 https://x/y.tar.gz " + d + " links=bin/crate\n",                              // not bin=
		"crate v3 https://x/y.tar.gz " + d + " bin=a bin=b\n",                                  // two fields
		"a v3 https://x/a.tar.gz " + d + " bin=x\nb v3 https://x/b.tar.gz " + d + " bin=y/x\n", // one name, two releases
	} {
		w := newWorld(t)
		w.list(bad)
		if res := w.tick(); res.OK() || len(w.node.Calls()) != 0 {
			t.Fatalf("%q: ok %v, calls %v", bad, res.OK(), w.node.Calls())
		}
	}
}

const crateAnnotations = `{"org.opencontainers.image.revision":"81cb33b0c2","org.opencontainers.image.source":"https://github.com/matta-kelly/landl-db","org.opencontainers.image.created":"2026-12-08T10:00:00Z"}`

func (w *world) provenanceList(build string) {
	ref, dg := w.web.annotated("matta-kelly/landl-db-deploy", map[string][]byte{
		"quadlets.tar": archive(w.t, false, map[string]string{"a.container": "[Container]\nImage=" + build + "\n"}),
	}, crateAnnotations)
	w.list("landl-db " + build + " " + ref + " " + dg + "\n")
}

func TestTheTicksReleasesNameTheSourceCommitOfEachArtifactAndWhetherTheTickChangedIt(t *testing.T) {
	w := newWorld(t)
	w.provenanceList("sha-81cb33b")

	res := w.tick()
	if len(res.Releases) != 1 {
		t.Fatalf("releases %+v; log:\n%s", res.Releases, w.log.String())
	}
	_, dg, _ := strings.Cut(strings.TrimSpace(mustRead(t, filepath.Join(w.checkout, "nodes/mutable/n/releases/landl-db"))), "sha256:")
	want := engine.ReleaseStatus{App: "landl-db", Build: "sha-81cb33b", Digest: "sha256:" + strings.Fields(dg)[0],
		Revision: "81cb33b0c2", Source: "https://github.com/matta-kelly/landl-db", Changed: true}
	if got := res.Releases[0]; got != want {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}

	// a held release keeps its provenance, from the node, with no registry call, and is no change
	pulls := w.web.pulls
	res = w.tick()
	want.Changed = false
	if len(res.Releases) != 1 || res.Releases[0] != want || w.web.pulls != pulls {
		t.Fatalf("held: %+v, pulls %d -> %d", res.Releases, pulls, w.web.pulls)
	}
}

func TestATarballOrAnArtifactWithNoAnnotationsReportsNoRevision(t *testing.T) {
	w := newWorld(t)
	w.list(w.crate("v3.4.0"))
	res := w.tick()
	if len(res.Releases) != 1 || res.Releases[0].App != "crate" || res.Releases[0].Build != "v3.4.0" || res.Releases[0].Revision != "" || res.Releases[0].Source != "" || !res.Releases[0].Changed {
		t.Fatalf("releases %+v", res.Releases)
	}
}

func mustRead(t *testing.T, p string) string {
	t.Helper()
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// the folder, as git holds it: a file for each release
func (w *world) folder(files map[string]string) {
	dir := filepath.Join(w.checkout, "nodes", "mutable", "n", "releases")
	_ = os.RemoveAll(dir)
	_ = os.MkdirAll(dir, 0o755)
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			w.t.Fatal(err)
		}
	}
}

func (w *world) read() ([]Release, error) {
	return Read(engine.Source{Checkout: w.checkout, Node: "mutable/n"})
}

func TestAFolderOfReleaseFilesIsReadWithItsCommentsAndInstalled(t *testing.T) {
	w := newWorld(t)
	line := w.crate("v3.4.0")
	other := strings.Replace(strings.Replace(line, "crate", "other", 1), "bin/crate", "bin/other", 1)
	w.folder(map[string]string{"crate": "# crate, for every crate user\n" + line, "other": "# the other one\n" + other})
	got, err := w.read()
	if err != nil || len(got) != 2 || got[0].Name != "crate" || got[1].Name != "other" {
		t.Fatalf("%+v, %v", got, err)
	}
	if res := w.tick(); !res.OK() {
		t.Fatalf("tick: %s", w.log.String())
	}
	if !reflect.DeepEqual(w.rec.Owned("releases"), []string{"crate", "other"}) {
		t.Fatalf("owned = %v", w.rec.Owned("releases"))
	}
}

func TestAFolderThatIsNotPlainReleaseFilesIsRefusedWholeAndNothingChanges(t *testing.T) {
	w := newWorld(t)
	line := w.crate("v3.4.0")
	good := map[string]string{"crate": strings.TrimSuffix(line, "\n") + " bin=bin/crate\n"}
	if res := (func() engine.Result { w.folder(good); return w.tick() })(); !res.OK() {
		t.Fatalf("a good folder: %s", w.log.String())
	}
	d := digest([]byte("x"))
	two := "a 1 https://x/a.tar.gz " + d + "\na 2 https://x/a.tar.gz " + d + "\n"
	for name, bad := range map[string]func(dir string){
		"a file with no line":   func(dir string) { _ = os.WriteFile(filepath.Join(dir, "empty"), []byte("# only a comment\n"), 0o644) },
		"a file with two lines": func(dir string) { _ = os.WriteFile(filepath.Join(dir, "a"), []byte(two), 0o644) },
		"a name that is not the file's": func(dir string) {
			_ = os.WriteFile(filepath.Join(dir, "b"), []byte("c 1 https://x/c.tar.gz "+d+"\n"), 0o644)
		},
		"a folder":                  func(dir string) { _ = os.Mkdir(filepath.Join(dir, "sub"), 0o755) },
		"a hidden file":             func(dir string) { _ = os.WriteFile(filepath.Join(dir, ".gitkeep"), nil, 0o644) },
		"a file that is not a name": func(dir string) { _ = os.WriteFile(filepath.Join(dir, "README.md"), []byte("x\n"), 0o644) },
		"a link":                    func(dir string) { _ = os.Symlink("crate", filepath.Join(dir, "link")) },
		"two releases linking a program": func(dir string) {
			_ = os.WriteFile(filepath.Join(dir, "z"), []byte("z 1 https://x/z.tar.gz "+d+" bin=bin/crate\n"), 0o644)
		},
	} {
		w.folder(good)
		bad(filepath.Join(w.checkout, "nodes", "mutable", "n", "releases"))
		calls := len(w.node.Calls())
		if res := w.tick(); res.OK() || len(w.node.Calls()) != calls {
			t.Fatalf("%s: ok %v, calls %v", name, res.OK(), w.node.Calls()[calls:])
		}
		if _, err := os.Stat(w.at("crate")); err != nil || len(w.rec.Owned("releases")) != 1 {
			t.Fatalf("%s: crate was touched: %v, owned %v", name, err, w.rec.Owned("releases"))
		}
	}
}

func TestANodeWithNoReleasesFolderIsAnErrorAndRemovesNothing(t *testing.T) {
	w := newWorld(t)
	w.list(w.crate("v3.4.0"))
	if res := w.tick(); !res.OK() {
		t.Fatalf("setup: %s", w.log.String())
	}
	_ = os.RemoveAll(filepath.Join(w.checkout, "nodes", "mutable", "n", "releases"))
	calls := len(w.node.Calls())
	res := w.tick()
	if res.OK() || len(w.node.Calls()) != calls {
		t.Fatalf("ok %v, calls %v", res.OK(), w.node.Calls()[calls:])
	}
	if _, err := os.Stat(w.at("crate")); err != nil || !reflect.DeepEqual(w.rec.Owned("releases"), []string{"crate"}) {
		t.Fatalf("a missing folder removed a release: %v, owned %v", err, w.rec.Owned("releases"))
	}
	if _, err := w.read(); err == nil || !strings.Contains(err.Error(), "is not there") {
		t.Fatalf("read: %v", err)
	}
}

func TestAReleasesThatIsOneFileIsAnErrorAndRemovesNothing(t *testing.T) {
	w := newWorld(t)
	w.list(w.crate("v3.4.0"))
	if res := w.tick(); !res.OK() {
		t.Fatalf("setup: %s", w.log.String())
	}
	p := filepath.Join(w.checkout, "nodes", "mutable", "n", "releases")
	_ = os.RemoveAll(p)
	_ = os.WriteFile(p, []byte("# crate\n"+w.crate("v3.4.0")), 0o644)
	calls := len(w.node.Calls())
	res := w.tick()
	if res.OK() || len(w.node.Calls()) != calls {
		t.Fatalf("ok %v, calls %v", res.OK(), w.node.Calls()[calls:])
	}
	if _, err := os.Stat(w.at("crate")); err != nil || !reflect.DeepEqual(w.rec.Owned("releases"), []string{"crate"}) {
		t.Fatalf("a file removed a release: %v, owned %v", err, w.rec.Owned("releases"))
	}
	if _, err := w.read(); err == nil || !strings.Contains(err.Error(), "not a folder") {
		t.Fatalf("read: %v", err)
	}
}
