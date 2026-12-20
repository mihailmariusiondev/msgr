package lock

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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

func TestProbeNeverWrites(t *testing.T) {
	dir := t.TempDir()
	if free, err := Probe(dir); !free || err != nil {
		t.Fatalf("no LOCK file means free: %v %v", free, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "LOCK")); err == nil {
		t.Fatal("Probe must not create the LOCK file")
	}
	held, err := Acquire(context.Background(), dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	if free, err := Probe(dir); free || err != nil {
		t.Fatalf("a held lock is not free: %v %v", free, err)
	}
	held.Release()
	before, _ := os.Stat(filepath.Join(dir, "LOCK"))
	if free, err := Probe(dir); !free || err != nil {
		t.Fatalf("released lock is free: %v %v", free, err)
	}
	after, _ := os.Stat(filepath.Join(dir, "LOCK"))
	if !after.ModTime().Equal(before.ModTime()) || after.Size() != before.Size() {
		t.Fatal("Probe must leave LOCK as it was")
	}
}
