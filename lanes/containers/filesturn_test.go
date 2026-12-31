package containers

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/matta-kelly/monkeydo/units"
)

// slowFiles is a scope whose writes take time, and which says when systemd reads the folder during one.
type slowFiles struct {
	scope
	t       *testing.T
	writing atomic.Int32
}

func (s *slowFiles) write(context.Context, string, []byte) error {
	if s.writing.Add(1) != 1 {
		s.t.Error("two apps' files were written at once")
	}
	time.Sleep(10 * time.Millisecond)
	s.writing.Add(-1)
	return nil
}

func (s *slowFiles) ctl() units.Ctl {
	return func(_ context.Context, verb units.Verb, _ ...string) (string, error) {
		if verb == units.DaemonReload && s.writing.Load() != 0 {
			s.t.Error("systemd read the files while an app's were half written")
		}
		return "", nil
	}
}

func TestAnAppIsNotPutBackWhileAnotherIsWritten(t *testing.T) {
	sc, files := &slowFiles{t: t}, &sync.Mutex{}
	app := func(name string) *unitChange {
		kube, yaml := name+".kube", name+".yaml"
		return &unitChange{
			sc: sc, file: kube, files: files, runs: []run{{file: kube}},
			write: map[string][]byte{kube: nil, yaml: nil},
			back:  map[string]prior{kube: {had: true}, yaml: {had: true}},
		}
	}
	undo, err := app("ecom").Fix(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var both sync.WaitGroup
	both.Go(func() {
		if err := undo(t.Context()); err != nil {
			t.Error(err)
		}
	})
	both.Go(func() {
		time.Sleep(5 * time.Millisecond)
		if _, err := app("sales").Fix(t.Context()); err != nil {
			t.Error(err)
		}
	})
	both.Wait()
}
