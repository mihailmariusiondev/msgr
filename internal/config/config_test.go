package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStoreDir(t *testing.T) {
	t.Setenv(EnvStoreDir, "/base")
	for _, c := range []struct{ store, account, want string }{
		{"", "", "/base"},
		{"/x/../y", "", "/y"},
		{"", "work", filepath.Join("/base", "accounts", "work")},
		{"/s", "work", "/s"},
	} {
		if got, err := StoreDir(c.store, c.account); err != nil || got != c.want {
			t.Errorf("%+v = %q %v", c, got, err)
		}
	}
	if _, err := StoreDir("/tmp/a?b", ""); err == nil {
		t.Error("'?' would corrupt the sqlite URI")
	}
	if _, err := StoreDir("", "../evil"); err == nil {
		t.Error("account names must not escape the base dir")
	}
}

// defaults points both XDG roots at a temp dir and clears the override.
func defaults(t *testing.T) (state, data string) {
	root := t.TempDir()
	state, data = filepath.Join(root, "state", "msgr"), filepath.Join(root, "data", "msgr")
	t.Setenv(EnvStoreDir, "")
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
	return
}

func TestDefaultFresh(t *testing.T) {
	_, data := defaults(t)
	if got, err := StoreDir("", ""); err != nil || got != data {
		t.Fatalf("got %q %v, want %q", got, err, data)
	}
}

func TestDefaultMigratesOldStore(t *testing.T) {
	state, data := defaults(t)
	if err := os.MkdirAll(filepath.Join(state, "accounts"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "messages.db"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := StoreDir("", "work"); err != nil || got != filepath.Join(data, "accounts", "work") {
		t.Fatalf("got %q %v", got, err)
	}
	if _, err := os.Stat(state); err == nil {
		t.Error("old dir still there")
	}
	for p, mode := range map[string]os.FileMode{data: 0o700, filepath.Join(data, "messages.db"): 0o600} {
		if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != mode {
			t.Errorf("%s: %v %v, want %v", p, fi, err, mode)
		}
	}
}

func TestDefaultRefusesTwoStores(t *testing.T) {
	state, data := defaults(t)
	for _, d := range []string{state, data} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := StoreDir("", ""); err == nil || !strings.Contains(err.Error(), "will not merge") {
		t.Fatalf("want a refusal, got %v", err)
	}
	for _, d := range []string{state, data} {
		if _, err := os.Stat(d); err != nil {
			t.Errorf("%s was touched: %v", d, err)
		}
	}
}
