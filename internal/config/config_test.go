package config

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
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
		if got, err := StoreDir(c.store, c.account, false); err != nil || got != c.want {
			t.Errorf("%+v = %q %v", c, got, err)
		}
	}
	if _, err := StoreDir("/tmp/a?b", "", false); err == nil {
		t.Error("'?' would corrupt the sqlite URI")
	}
	if _, err := StoreDir("", "../evil", false); err == nil {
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
	if got, err := StoreDir("", "", false); err != nil || got != data {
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
	if got, err := StoreDir("", "work", false); err != nil || got != filepath.Join(data, "accounts", "work") {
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
	if _, err := StoreDir("", "", false); err == nil || !strings.Contains(err.Error(), "will not merge") {
		t.Fatalf("want a refusal, got %v", err)
	}
	for _, d := range []string{state, data} {
		if _, err := os.Stat(d); err != nil {
			t.Errorf("%s was touched: %v", d, err)
		}
	}
}

func TestDefaultSameDir(t *testing.T) {
	root := t.TempDir()
	t.Setenv(EnvStoreDir, "")
	t.Setenv("XDG_STATE_HOME", root)
	t.Setenv("XDG_DATA_HOME", root)
	if err := os.Mkdir(filepath.Join(root, "msgr"), 0o700); err != nil {
		t.Fatal(err)
	}
	if got, err := StoreDir("", "", false); err != nil || got != filepath.Join(root, "msgr") {
		t.Fatalf("equal paths: got %q %v", got, err)
	}
	// the data root is a symlink to the state root: same directory, not two stores
	link := filepath.Join(t.TempDir(), "data")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_DATA_HOME", link)
	if got, err := StoreDir("", "", false); err != nil || got != filepath.Join(link, "msgr") {
		t.Fatalf("symlinked: got %q %v", got, err)
	}
}

func TestDefaultRefusesRunningMsgr(t *testing.T) {
	state, data := defaults(t)
	acc := filepath.Join(state, "accounts", "work")
	if err := os.MkdirAll(acc, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{state, acc} { // each LOCK on its own: base and account
		f, err := os.OpenFile(filepath.Join(d, "LOCK"), os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
			t.Fatal(err)
		}
		_, err = StoreDir("", "", false)
		if err == nil || !strings.Contains(err.Error(), "msgr is running") {
			t.Fatalf("lock in %s: want a refusal, got %v", d, err)
		}
		f.Close()
	}
	if _, err := os.Stat(data); err == nil {
		t.Error("store moved while locked")
	}
	if got, err := StoreDir("", "", false); err != nil || got != data { // locks released: the move works
		t.Fatalf("after release: got %q %v", got, err)
	}
}

func TestDefaultStatErrorIsReturned(t *testing.T) {
	root := t.TempDir()
	t.Setenv(EnvStoreDir, "")
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "file")) // a file in the path: stat says ENOTDIR, not "absent"
	if err := os.WriteFile(filepath.Join(root, "file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := StoreDir("", "", false); err == nil {
		t.Fatalf("got %q, want the stat error", got)
	}
}

func TestDefaultReadOnlyDoesNotMove(t *testing.T) {
	state, data := defaults(t)
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	if got, err := StoreDir("", "", true); err != nil || got != state {
		t.Fatalf("got %q %v, want the old dir in place", got, err)
	}
	if _, err := os.Stat(data); err == nil {
		t.Error("read-only created the new dir")
	}
	if _, err := os.Stat(state); err != nil {
		t.Errorf("read-only moved the old dir: %v", err)
	}
	// fresh install, read-only: the new path comes back and nothing is created
	if err := os.Remove(state); err != nil {
		t.Fatal(err)
	}
	if got, err := StoreDir("", "", true); err != nil || got != data {
		t.Fatalf("fresh: got %q %v", got, err)
	}
	if _, err := os.Stat(filepath.Dir(data)); err == nil {
		t.Error("read-only created the data root")
	}
}
