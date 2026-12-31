package releases

import (
	"context"
	"fmt"
	"time"

	"github.com/matta-kelly/monkeydo/engine"
)

// Time is what a tick gives its downloads, all of them together, so a slow one leaves the time the rest of the tick
// needs. The zero Time is no limit.
type Time struct {
	Total time.Duration // for all the downloads of the tick, from the first
	By    time.Time     // when the last must be done, however late the first began
}

// share gives each download of a tick its part of the time: what is left, divided by the downloads still to come. So one
// that hangs costs the others nothing but its own part, whatever their order, and what a quick one leaves goes to the
// ones after it.
type share struct {
	time Time
	end  time.Time // set by the first download
	left int       // the downloads still to come
}

// take is ctx with one download's part. A tick with no time left leaves the download for the next one.
func (s *share) take(ctx context.Context) (context.Context, context.CancelFunc, error) {
	if s.time.Total == 0 {
		return ctx, func() {}, nil
	}
	if s.end.IsZero() {
		s.end = time.Now().Add(s.time.Total)
		if s.time.By.Before(s.end) {
			s.end = s.time.By
		}
	}
	left := time.Until(s.end)
	if left <= 0 {
		return nil, nil, engine.Deferred{Why: "the tick has no time left for a download"}
	}
	part := left / time.Duration(max(s.left, 1))
	s.left--
	ctx, cancel := context.WithTimeoutCause(ctx, part, fmt.Errorf("its download passed its part of the tick's time for downloads, %s", part.Round(time.Second)))
	return ctx, cancel, nil
}
