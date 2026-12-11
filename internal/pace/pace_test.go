package pace

import (
	"context"
	"testing"
	"time"

	"github.com/mihailmariusiondev/msgr/internal/store"
)

func TestParseRange(t *testing.T) {
	for in, want := range map[string]Range{"0": {}, "2s": {2 * time.Second, 2 * time.Second}, "5s-15s": {5 * time.Second, 15 * time.Second}} {
		got, err := ParseRange(in)
		if err != nil || got != want {
			t.Errorf("%q: %v %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "x", "9s-1s", "1s-x"} {
		if _, err := ParseRange(bad); err == nil {
			t.Errorf("%q should fail", bad)
		}
	}
	r := Range{time.Second, 3 * time.Second}
	for range 50 {
		if d := r.Pick(); d < r.Min || d >= r.Max {
			t.Fatalf("pick %v outside range", d)
		}
	}
}

func TestCooldownAndWait(t *testing.T) {
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if u, _ := Active(db); !u.IsZero() {
		t.Fatal("fresh store has no cooldown")
	}
	_ = Set(db, "checkpoint")
	u, why := Active(db)
	if why != "checkpoint" || time.Until(u) < 11*time.Hour {
		t.Fatalf("cooldown %v %q", u, why)
	}
	_ = Clear(db)
	if u, _ := Active(db); !u.IsZero() {
		t.Fatal("clear must end the cooldown")
	}
	// first send does not wait, the second waits for the gap
	if w, _ := Wait(context.Background(), db, Range{200 * time.Millisecond, 200 * time.Millisecond}); w != 0 {
		t.Fatalf("first send waited %v", w)
	}
	if w, _ := Wait(context.Background(), db, Range{time.Hour, time.Hour}); w != 0 {
		t.Fatalf("Wait alone must not stamp, waited %v", w)
	}
	_ = Stamp(db)
	if w, _ := Wait(context.Background(), db, Range{200 * time.Millisecond, 200 * time.Millisecond}); w < 100*time.Millisecond {
		t.Fatalf("second send should wait, waited %v", w)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Wait(ctx, db, Range{time.Hour, time.Hour}); err == nil {
		t.Fatal("a cancelled context must stop the wait")
	}
}
