// Package pace keeps requests slow and stops everything for 12 h once Meta shows a checkpoint or rate limit.
package pace

import (
	"context"
	"fmt"
	"math/rand/v2"
	"strconv"
	"strings"
	"time"

	"github.com/mihailmariusiondev/msgr/internal/store"
)

// CooldownFor is how long a block stops all network use.
const CooldownFor = 12 * time.Hour

// Range is a send gap picked uniformly between Min and Max.
type Range struct{ Min, Max time.Duration }

// Default is the gap between two sends.
var Default = Range{5 * time.Second, 15 * time.Second}

// ReadGap is the gap before any request that is not a send: reads, lookups, downloads, background fetches (CONTRACT rule 16).
var ReadGap = Range{time.Second, 3 * time.Second}

// ParseRange reads "5s", "0" or "5s-15s".
func ParseRange(s string) (Range, error) {
	lo, hi, found := strings.Cut(strings.TrimSpace(s), "-")
	min, err := time.ParseDuration(lo)
	if err != nil {
		return Range{}, fmt.Errorf("bad spacing %q", s)
	}
	max := min
	if found {
		if max, err = time.ParseDuration(hi); err != nil || max < min {
			return Range{}, fmt.Errorf("bad spacing %q", s)
		}
	}
	return Range{min, max}, nil
}

// Pick returns one gap from the range.
func (r Range) Pick() time.Duration {
	if r.Max <= r.Min {
		return r.Min
	}
	return r.Min + rand.N(r.Max-r.Min)
}

// Wait sleeps until a jittered gap has passed since the last Stamp. Callers Stamp after the send attempt, so a slow upload
// counts inside the gap and a refused input never moves it.
func Wait(ctx context.Context, db *store.DB, r Range) (time.Duration, error) {
	var waited time.Duration
	if last := db.StateTime("last_send_ms"); !last.IsZero() {
		if d := time.Until(last.Add(r.Pick())); d > 0 {
			select {
			case <-time.After(d):
				waited = d
			case <-ctx.Done():
				return 0, ctx.Err()
			}
		}
	}
	return waited, nil
}

// Stamp records that a send attempt just finished.
func Stamp(db *store.DB) error {
	return db.SetState("last_send_ms", strconv.FormatInt(time.Now().UnixMilli(), 10))
}

// unknownEnd is the end of a block that cannot be read: it holds, and nobody knows until when.
var unknownEnd = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)

// Date is a cooldown end for the user, or "" when the end is not known.
func Date(until time.Time) string {
	if until.Equal(unknownEnd) {
		return ""
	}
	return until.Format(time.RFC3339)
}

// Active returns the cooldown end (see Date) and reason, or zero time when none is running.
func Active(db *store.DB) (time.Time, string) {
	raw, err := db.ReadState("cooldown_until_ms")
	if err != nil {
		return unknownEnd, "the cooldown cannot be read (" + err.Error() + "): check the store with `msgr doctor`"
	}
	if raw != "" {
		if _, err := strconv.ParseInt(raw, 10, 64); err != nil { // a damaged value must keep the block, not lift it
			return unknownEnd, "unreadable cooldown value (" + raw + "); `msgr cooldown --clear` after checking the official app"
		}
	}
	until := db.StateTime("cooldown_until_ms")
	if until.IsZero() || !until.After(time.Now()) {
		return time.Time{}, ""
	}
	return until, db.State("cooldown_reason")
}

// Set starts a cooldown of CooldownFor.
func Set(db *store.DB, reason string) error {
	if err := db.SetState("cooldown_reason", reason); err != nil {
		return err
	}
	return db.SetState("cooldown_until_ms", strconv.FormatInt(time.Now().Add(CooldownFor).UnixMilli(), 10))
}

// Clear ends the cooldown.
func Clear(db *store.DB) error {
	if err := db.SetState("cooldown_reason", ""); err != nil {
		return err
	}
	return db.SetState("cooldown_until_ms", "0")
}
