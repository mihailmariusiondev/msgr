// Package config resolves where one account keeps its files.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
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
// Releases up to 0.1.5 kept it under the state dir ($XDG_STATE_HOME/msgr, ~/.local/state/msgr): the first call moves it.
func BaseDir() (string, error) {
	if d := os.Getenv(EnvStoreDir); d != "" {
		return d, nil
	}
	dir, old := xdgDir("XDG_DATA_HOME", ".local/share"), xdgDir("XDG_STATE_HOME", ".local/state")
	if dir == "" {
		return ".msgr", nil
	}
	if _, err := os.Stat(old); err != nil { // nothing to migrate
		return dir, nil
	}
	if _, err := os.Stat(dir); err == nil {
		return "", fmt.Errorf("two msgr stores exist, %s (old) and %s: msgr will not merge them; move or delete the old one", old, dir)
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return "", err
	}
	if err := os.Rename(old, dir); err != nil && !os.IsNotExist(err) { // IsNotExist: another msgr moved it first
		return "", fmt.Errorf("moving the store %s to %s: %w", old, dir, err)
	}
	return dir, nil
}

// StoreDir is the directory of one account: --store wins, then <base>/accounts/<name> for --account, else the base.
func StoreDir(store, account string) (string, error) {
	if store != "" {
		if strings.ContainsAny(store, "?#") { // the path goes into a sqlite file: URI
			return "", fmt.Errorf("store path must not contain '?' or '#'")
		}
		return filepath.Clean(store), nil
	}
	base, err := BaseDir()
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
