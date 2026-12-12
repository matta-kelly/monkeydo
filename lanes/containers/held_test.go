package containers

import "testing"

func TestAUnitGitDeclaresStoppedIsWrittenAndNeverRestartedOrStarted(t *testing.T) {
	w := newWorld(t)
	w.git("web.container", web)
	w.git("api.container", "[Container]\nImage=api:1\n")
	w.git("units", "stop web.service the host is being moved\n")

	res := w.tick()

	if _, ok := w.onBox("web.container"); !res.OK() || !ok {
		t.Fatalf("the file of a stopped unit is not written: ok %v on box %v", res.OK(), ok)
	}
	if w.sd.started["web.service"] || !w.sd.started["api.service"] {
		t.Fatalf("started %v: the declared stop was started, or the other unit was not", w.sd.started)
	}
	// a change to it is written, and still no restart
	w.git("web.container", web+"Environment=X=1\n")
	delete(w.sd.started, "web.service")
	w.tick()
	if data, _ := w.onBox("web.container"); w.sd.started["web.service"] || data == web {
		t.Fatalf("started %v, file %q", w.sd.started["web.service"], data)
	}
	// a unit never started since boot is not started either
	w.sd.never["web.service"] = true
	w.tick()
	if w.sd.started["web.service"] {
		t.Fatal("a declared stop was started as a unit that never ran")
	}
}
