// Package config resolves where one account keeps its files.
package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

// EnvStoreDir overrides the default store directory.
const EnvStoreDir = "MSGR_STORE_DIR"

var accountRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// xdgDir is $<env>/msgr when env is an absolute path, else ~/<rel>/msgr; "" when there is no home.
func xdgDir(env, rel string) string {
	if x := os.Getenv(env); filepath.IsAbs(x) {
		return filepath.Join(x, "msgr")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, rel, "msgr")
}

// BaseDir is the data root: $MSGR_STORE_DIR, else $XDG_DATA_HOME/msgr, else ~/.local/share/msgr.
// Releases up to 0.1.5 kept it under the state dir ($XDG_STATE_HOME/msgr, ~/.local/state/msgr): the first call moves it,
// unless a msgr process holds a lock in it. With readOnly nothing is moved or created: the old store is read where it is.
func BaseDir(readOnly bool) (string, error) {
	if d := os.Getenv(EnvStoreDir); d != "" {
		return d, nil
	}
	dir, old := xdgDir("XDG_DATA_HOME", ".local/share"), xdgDir("XDG_STATE_HOME", ".local/state")
	if dir == "" {
		return ".msgr", nil
	}
	if dir == old {
		return dir, nil
	}
	oldInfo, err := os.Stat(old)
	if errors.Is(err, fs.ErrNotExist) { // nothing to migrate
		return dir, nil
	}
	if err != nil {
		return "", err
	}
	newInfo, err := os.Stat(dir)
	if err == nil {
		if os.SameFile(oldInfo, newInfo) { // symlinked or bind-mounted to each other
			return dir, nil
		}
		return "", fmt.Errorf("two msgr stores exist, %s (old) and %s: msgr will not merge them; move or delete the old one", old, dir)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	if readOnly {
		return old, nil
	}
	if err := checkIdle(old); err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return "", err
	}
	// shortcut: the probe and the rename are not atomic, a msgr started in between loses its open files' path; negligible for a one-time move.
	if err := os.Rename(old, dir); err != nil && !errors.Is(err, fs.ErrNotExist) { // ErrNotExist: another msgr moved it first
		return "", fmt.Errorf("moving the store %s to %s: %w", old, dir, err)
	}
	return dir, nil
}

// checkIdle fails when a msgr process holds the LOCK of the store or of one of its accounts.
func checkIdle(dir string) error {
	locks, _ := filepath.Glob(filepath.Join(dir, "accounts", "*", "LOCK"))
	for _, p := range append(locks, filepath.Join(dir, "LOCK")) {
		f, err := os.Open(p)
		if err != nil {
			continue // no lock file: no process
		}
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		f.Close() // closing also drops our probe lock
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return fmt.Errorf("msgr is running on %s: stop it (or finish the sync) before the store moves to its new place", filepath.Dir(p))
		}
	}
	return nil
}

// StoreDir is the directory of one account: --store wins, then <base>/accounts/<name> for --account, else the base.
func StoreDir(store, account string, readOnly bool) (string, error) {
	if store != "" {
		if strings.ContainsAny(store, "?#") { // the path goes into a sqlite file: URI
			return "", fmt.Errorf("store path must not contain '?' or '#'")
		}
		return filepath.Clean(store), nil
	}
	base, err := BaseDir(readOnly)
	if err != nil {
		return "", err
	}
	if account == "" {
		return base, nil
	}
	if !accountRE.MatchString(account) {
		return "", fmt.Errorf("invalid account name %q: use letters, digits, '.', '_' or '-'", account)
	}
	return filepath.Join(base, "accounts", account), nil
}
