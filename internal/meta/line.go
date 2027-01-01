package meta

import (
	"context"
	"time"

	"github.com/mihailmariusiondev/msgr/internal/pace"
)

// BackgroundBacklog is how many background reads (names of strangers, folder refetches) may wait for their turn; more are dropped.
const BackgroundBacklog = 20

// Turn enters the session's one line of network requests (CONTRACT rule 16): requests go one at a time, each `gap` after the last one,
// whoever asked (a command, the daemon, a background read). done ends the turn: it stamps the clock and lets the next request in.
func (s *Session) Turn(ctx context.Context, gap pace.Range) (waited time.Duration, done func(), err error) {
	s.line.Lock()
	if waited, err = pace.Wait(ctx, s.DB, gap); err == nil {
		err = s.counted()
	}
	if err != nil {
		s.line.Unlock()
		return 0, nil, err
	}
	return waited, func() { _ = pace.Stamp(s.DB); s.line.Unlock() }, nil
}

// counted adds one request to the count every program of the account shares; one that cannot be counted is not sent.
func (s *Session) counted() error {
	if s.count == "" {
		return nil
	}
	return pace.Count(s.count)
}

// stored says a store write that failed: a later read would miss that message, name or mark without a word.
func (s *Session) stored(err error) {
	if err != nil {
		s.log.Error().Err(err).Msg("not saved to the local store")
	}
}

// background queues a read for one worker that runs them in order, each in its own turn. It reports false, and does nothing, when
// BackgroundBacklog reads already wait or the session is closed.
func (s *Session) background(job func(context.Context)) bool {
	s.bgOnce.Do(func() {
		var ctx context.Context
		ctx, s.bgStop = context.WithCancel(context.Background())
		s.bg = make(chan func(context.Context), BackgroundBacklog)
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case next := <-s.bg:
					_, done, err := s.Turn(ctx, pace.ReadGap)
					if err != nil {
						if ctx.Err() != nil {
							return
						}
						s.log.Error().Err(err).Msg("background read skipped")
						continue
					}
					jctx, cancel := context.WithTimeout(ctx, 30*time.Second)
					next(jctx)
					cancel()
					done()
				}
			}
		}()
	})
	select {
	case s.bg <- job:
		return true
	default:
		return false // full, or closed before it started (nil channel)
	}
}

func (s *Session) stopBackground() {
	s.bgOnce.Do(func() {}) // a worker that never started never will
	if s.bgStop != nil {
		s.bgStop()
	}
}
