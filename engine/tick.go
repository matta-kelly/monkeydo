package engine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// Tick is the status the last tick leaves: when it ran, the monkeydo and the checkout it ran, and each lane's outcome
// with the step and the reason of each failure. A reader learns why a thing is not on the node from it, and parses no
// log.
type Tick struct {
	At      time.Time  `json:"at"`
	Version string     `json:"version"`
	Rev     string     `json:"rev,omitempty"` // the checkout's commit, when it could be read
	OK      bool       `json:"ok"`
	Lanes   []TickLane `json:"lanes"`
}

// TickLane is one lane's outcome in a tick.
type TickLane struct {
	Lane   string    `json:"lane"`
	OK     bool      `json:"ok"`
	Failed []Failure `json:"failed,omitempty"`
}

// Tick is the result as the status a tick leaves.
func (r Result) Tick(at time.Time, version, rev string) Tick {
	t := Tick{At: at, Version: version, Rev: rev, OK: r.OK(), Lanes: []TickLane{}}
	for _, lane := range r.Lanes {
		t.Lanes = append(t.Lanes, TickLane{Lane: lane, OK: len(r.Failed[lane]) == 0, Failed: r.Failed[lane]})
	}
	return t
}

// SaveTick writes the status at path, mode 0600, by an atomic rename, so a reader never sees half of one. Its reasons
// are errors of the node's own commands, so only root reads them.
func SaveTick(path string, t Tick) error {
	data, err := json.MarshalIndent(t, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".new"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
