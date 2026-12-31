package releases

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/matta-kelly/monkeydo/engine"
	"github.com/matta-kelly/monkeydo/node"
)

func TestADownloadThatHangsEndsAndTheReleaseAfterItIsInstalled(t *testing.T) {
	body := archive(t, true, map[string]string{"tool*": "x"})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/slow.tar.gz" {
			rw.WriteHeader(http.StatusOK)
			rw.(http.Flusher).Flush()
			<-req.Context().Done() // it began, and gives nothing more
			return
		}
		_, _ = rw.Write(body)
	}))
	defer srv.Close()
	src := engine.Source{Checkout: t.TempDir(), Node: "mutable/n"}
	for _, name := range []string{"slow", "tool"} {
		p := filepath.Join(src.Checkout, "nodes", "mutable", "n", "releases", name)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		_ = os.WriteFile(p, []byte(name+" 1 "+srv.URL+"/"+name+".tar.gz "+digest(body)+"\n"), 0o644)
	}
	run := func(d Time) (engine.Result, time.Duration) {
		rec, _ := engine.LoadRecord(filepath.Join(t.TempDir(), "record.json"))
		began := time.Now()
		// the test's own end, so a download with no limit fails the test and does not hang it
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		l := Lane{Node: &node.Fake{Root: t.TempDir()}, HTTP: srv.Client(), Time: d}
		return engine.Run(ctx, src, []engine.Lane{l}, rec, &strings.Builder{}), time.Since(began)
	}

	res, took := run(Time{Total: 2 * time.Second, By: time.Now().Add(time.Hour)})

	f := res.Failed["releases"]
	if len(f) != 1 || f[0].Thing != "slow" || !strings.Contains(f[0].Reason, "its part of the tick's time for downloads, 1s") || took > 5*time.Second {
		t.Fatalf("took %s, failed %+v; want slow alone, ended at its half", took, f)
	}
	if len(res.Releases) != 1 || res.Releases[0].App != "tool" {
		t.Fatalf("the node holds %+v, not tool", res.Releases)
	}

	// a tick whose time went before the downloads leaves them, and that is no failure
	if res, _ := run(Time{Total: time.Second, By: time.Now().Add(-time.Second)}); !res.OK() || len(res.Left) != 2 {
		t.Fatalf("failed %+v, left %+v", res.Failed, res.Left)
	}
}
