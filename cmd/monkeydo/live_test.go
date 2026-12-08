package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/matta-kelly/monkeydo/live"
)

func verb(open func() (live.Live, error), args ...string) (int, string, string) {
	var out, errOut bytes.Buffer
	code := liveVerb(args, &out, &errOut, open)
	return code, out.String(), errOut.String()
}

func noNode() (live.Live, error) { return live.Live{}, errors.New("/etc/dazoo/sync.env: not readable") }

func TestAVerbsWrongArgumentsAreUsageAndTouchNoNode(t *testing.T) {
	opened := false
	open := func() (live.Live, error) { opened = true; return live.Live{}, nil }
	for _, args := range [][]string{
		{"ps"}, {"status", "a", "b"}, {"logs", "loke"}, {"logs", "loke", "u", "--container", "c"},
		{"logs", "loke", "u", "--lines", "0"}, {"logs", "loke", "u", "--lines", "2001"}, {"logs", "loke", "u", "--since", "yesterday"},
		{"status", "--lines", "5"}, {"ps", "loke", "--root", "/tmp"},
		{"restart", "loke"}, {"restart", "loke", "a", "b"}, {"rm", "loke"}, {"rm", "loke", "x", "--since", "1h"},
	} {
		if code, _, _ := verb(open, args...); code != 2 {
			t.Fatalf("%q: exit %d, want 2", args, code)
		}
	}
	if opened {
		t.Fatal("a usage error read the node")
	}
}

func TestAVerbThatCannotReadTheNodeAnswersFailedWithItsReason(t *testing.T) {
	code, out, _ := verb(noNode, "status", "--json")
	var e live.Error
	if code != 1 || json.Unmarshal([]byte(out), &e) != nil || e.Outcome != "failed" || !strings.Contains(e.Reason, "sync.env") {
		t.Fatalf("exit %d, out %q", code, out)
	}
	if code, _, errOut := verb(noNode, "ps", "loke"); code != 1 || !strings.Contains(errOut, "failed: ") {
		t.Fatalf("text: exit %d, %q", code, errOut)
	}
}

func TestHelpIsTheOneListOfVerbs(t *testing.T) {
	code, out := call("help")
	for _, v := range []string{"monkeydo run", "monkeydo check", "monkeydo pins", "monkeydo status", "monkeydo ps", "monkeydo logs", "monkeydo restart", "monkeydo rm", "monkeydo version"} {
		if code != 0 || !strings.Contains(out, v) {
			t.Fatalf("help: exit %d, no %q:\n%s", code, v, out)
		}
	}
}
