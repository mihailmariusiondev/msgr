package main

import (
	"errors"
	"fmt"
	"testing"

	"go.mau.fi/mautrix-meta/pkg/messagix/httpclient"

	"github.com/mihailmariusiondev/msgr/internal/app"
)

// A block while reading the Marketplace folders must stop sync (the caller then starts the cooldown); any other failure is a warning.
func TestSyncMarketBlockStops(t *testing.T) {
	e := &app.Env{}
	if err := syncMarket(e, func() error { return nil }); err != nil {
		t.Fatalf("no error expected: %v", err)
	}
	if err := syncMarket(e, func() error { return errors.New("folder fetch timed out") }); err != nil {
		t.Fatalf("a plain failure must stay a warning: %v", err)
	}
	blocked := fmt.Errorf("fetch folder: %w", httpclient.ErrRateLimited)
	if err := syncMarket(e, func() error { return blocked }); !errors.Is(err, httpclient.ErrRateLimited) {
		t.Fatalf("a block must be returned, got %v", err)
	}
}
