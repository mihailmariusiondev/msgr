package meta

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mihailmariusiondev/msgr/internal/pace"
)

// CONTRACT rule 16: fifty strangers writing at once ask for at most BackgroundBacklog names, one at a time; the rest are dropped.
func TestBackgroundReadsAreSerialAndCapped(t *testing.T) {
	s := session(t)
	t.Cleanup(s.stopBackground)
	old := pace.ReadGap
	pace.ReadGap = pace.Range{}
	t.Cleanup(func() { pace.ReadGap = old })

	s.line.Lock() // a request is in flight: the worker takes one job, then waits for its turn
	var ran, now, most atomic.Int32
	accepted := 0
	for range 50 {
		if s.background(func(context.Context) {
			if n := now.Add(1); n > most.Load() {
				most.Store(n)
			}
			time.Sleep(time.Millisecond)
			now.Add(-1)
			ran.Add(1)
		}) {
			accepted++
		}
	}
	if accepted < BackgroundBacklog || accepted > BackgroundBacklog+1 {
		t.Fatalf("accepted %d of 50, want the backlog of %d (plus the one the worker holds)", accepted, BackgroundBacklog)
	}
	s.line.Unlock()
	for deadline := time.Now().Add(5 * time.Second); int(ran.Load()) < accepted && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
	if int(ran.Load()) != accepted || most.Load() != 1 {
		t.Fatalf("ran %d of %d accepted, %d at once: want all, one at a time", ran.Load(), accepted, most.Load())
	}
}

// Every request, a read or a send, waits its gap since the last one, and two never overlap.
func TestTurnsWaitTheGapAndDoNotOverlap(t *testing.T) {
	s := session(t)
	gap := pace.Range{Min: 80 * time.Millisecond, Max: 80 * time.Millisecond}
	_, done, err := s.Turn(context.Background(), gap)
	if err != nil {
		t.Fatal(err)
	}
	done()
	var wg sync.WaitGroup
	var starts [2]time.Time
	for i := range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, done, err := s.Turn(context.Background(), gap)
			if err != nil {
				t.Error(err)
				return
			}
			starts[i] = time.Now()
			time.Sleep(10 * time.Millisecond)
			done()
		}()
	}
	wg.Wait()
	first, second := starts[0], starts[1]
	if second.Before(first) {
		first, second = second, first
	}
	if second.Sub(first) < 70*time.Millisecond {
		t.Fatalf("the second request started %v after the first: want a gap of 80ms", second.Sub(first))
	}
}

func TestAClosedSessionDropsBackgroundReads(t *testing.T) {
	s := session(t)
	s.stopBackground()
	if s.background(func(context.Context) { t.Error("ran after close") }) {
		t.Fatal("a closed session accepted a job")
	}
}

// Each turn is one request in the account's shared count; one that cannot be counted is not sent, and the line stays free.
func TestATurnIsCountedAndAnUncountableOneIsNotTaken(t *testing.T) {
	s := session(t)
	s.count = filepath.Join(t.TempDir(), "facebook.json")
	_, done, err := s.Turn(context.Background(), pace.Range{})
	if err != nil {
		t.Fatal(err)
	}
	done()
	if raw, err := os.ReadFile(s.count); err != nil || !strings.Contains(string(raw), ",1]]") {
		t.Fatalf("count %s %v", raw, err)
	}
	if err := os.WriteFile(s.count, []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 { // a line left locked would hang the second
		if _, _, err := s.Turn(context.Background(), pace.Range{}); err == nil {
			t.Fatal("an uncounted request was let through")
		}
	}
}
