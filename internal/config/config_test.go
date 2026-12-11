package config

import (
	"path/filepath"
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
