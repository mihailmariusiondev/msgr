package meta

import (
	"os"
	"testing"
)

// A session opened for real counts its requests in the file every program shares: tests count under a scratch HOME.
func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "msgr-test-home")
	if err != nil {
		panic(err)
	}
	_ = os.Setenv("HOME", home)
	code := m.Run()
	_ = os.RemoveAll(home)
	os.Exit(code)
}
