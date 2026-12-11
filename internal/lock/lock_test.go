package lock

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestExclusive(t *testing.T) {
	dir := t.TempDir()
	a, err := Acquire(context.Background(), dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Acquire(context.Background(), dir, 0); !errors.Is(err, ErrBusy) {
		t.Fatalf("second lock must be busy, got %v", err)
	}
	start := time.Now()
	if _, err := Acquire(context.Background(), dir, 300*time.Millisecond); !errors.Is(err, ErrBusy) || time.Since(start) < 250*time.Millisecond {
		t.Fatalf("lock-wait must wait before failing: %v after %v", err, time.Since(start))
	}
	a.Release()
	b, err := Acquire(context.Background(), dir, 0)
	if err != nil {
		t.Fatalf("lock must be free after release: %v", err)
	}
	b.Release()
}
