// Package contract holds the tests of monkeydo to the change_event contract. The schema has one source, crate, which
// gives every check the file at the path in CRATE_CHANGE_EVENT_SCHEMA (mounted read-only; its source is dazoo's
// nodes/immutable/zookeeper/loki/change-event.schema.json). A test outside crate has no schema, and fails: a contract
// test that is skipped proves nothing. For tests only.
package contract

import (
	"os"
	"testing"

	"github.com/matta-kelly/monkeydo/internal/schema"
)

// Env is the variable crate sets to the schema's path.
const Env = "CRATE_CHANGE_EVENT_SCHEMA"

// Check fails the test unless line, one line monkeydo writes, validates against the contract.
func Check(t testing.TB, line []byte) {
	t.Helper()
	path := os.Getenv(Env)
	if path == "" {
		t.Fatalf("%s is not set, so the change_event contract is not there to check against: run the tests under crate (crate run scripts/check.sh), which gives every check the schema", Env)
	}
	contract, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%s=%s: %v", Env, path, err)
	}
	if err := schema.Validate(contract, line); err != nil {
		t.Fatalf("%s: %v", line, err)
	}
}
