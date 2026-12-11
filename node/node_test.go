package node

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestACommandRunsUnderTheNodesLimitOrTheOneTheContextGives(t *testing.T) {
	n := Real{Limit: 200 * time.Millisecond}
	if _, err := n.Run(context.Background(), "sleep", "1"); err == nil || !strings.Contains(err.Error(), "passed its limit") {
		t.Fatalf("the node's limit: %v", err)
	}
	if _, err := n.Run(WithLimit(context.Background(), 5*time.Second), "sleep", "1"); err != nil {
		t.Fatalf("a longer limit of the context: %v", err)
	}
}
