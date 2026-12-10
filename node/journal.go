package node

import (
	"fmt"
	"net"
	"path/filepath"
)

// journalSocket is where systemd-journald takes entries, by its native protocol.
const journalSocket = "/run/systemd/journal/socket"

// Journal is the host's journal, which a process writes to by journald's native protocol: a datagram of FIELD=value
// lines. It needs no command and no library, and the entry carries the identifier the caller gives, so what reads the
// journal (Alloy, journalctl -t) tells it from the unit that ran the process.
type Journal struct{ conn net.Conn }

// OpenJournal opens the journal of the machine root stands for. A root with no journal gives an error.
func OpenJournal(root string) (*Journal, error) {
	conn, err := net.Dial("unixgram", filepath.Join(root, journalSocket))
	if err != nil {
		return nil, err
	}
	return &Journal{conn: conn}, nil
}

// Write adds one entry: its message (one line), under identifier, at syslog priority (6 info, 3 err).
func (j *Journal) Write(identifier string, priority int, message string) error {
	for _, c := range message {
		if c == '\n' {
			return fmt.Errorf("a journal message is one line")
		}
	}
	_, err := fmt.Fprintf(j.conn, "SYSLOG_IDENTIFIER=%s\nPRIORITY=%d\nMESSAGE=%s\n", identifier, priority, message)
	return err
}

// Close closes the journal.
func (j *Journal) Close() error { return j.conn.Close() }
