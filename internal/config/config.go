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

// BaseDir is the state root: $MSGR_STORE_DIR, else $XDG_STATE_HOME/msgr, else ~/.local/state/msgr.
func BaseDir() string {
	if d := os.Getenv(EnvStoreDir); d != "" {
		return d
	}
	if x := os.Getenv("XDG_STATE_HOME"); filepath.IsAbs(x) {
		return filepath.Join(x, "msgr")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".msgr"
	}
	return filepath.Join(home, ".local", "state", "msgr")
}

// StoreDir is the directory of one account: --store wins, then <base>/accounts/<name> for --account, else the base.
func StoreDir(store, account string) (string, error) {
	if store != "" {
		if strings.ContainsAny(store, "?#") { // the path goes into a sqlite file: URI
			return "", fmt.Errorf("store path must not contain '?' or '#'")
		}
		return filepath.Clean(store), nil
	}
	if account == "" {
		return BaseDir(), nil
	}
	if !accountRE.MatchString(account) {
		return "", fmt.Errorf("invalid account name %q: use letters, digits, '.', '_' or '-'", account)
	}
	return filepath.Join(BaseDir(), "accounts", account), nil
}
