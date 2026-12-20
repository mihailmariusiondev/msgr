package chrome

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func seal(host, value string) []byte {
	plain := append(sha256Of(host), value...)
	pad := aes.BlockSize - len(plain)%aes.BlockSize
	plain = append(plain, []byte(strings.Repeat(string(rune(pad)), pad))...)
	block, _ := aes.NewCipher(key())
	out := make([]byte, len(plain))
	cipher.NewCBCEncrypter(block, []byte(strings.Repeat(" ", aes.BlockSize))).CryptBlocks(out, plain)
	return append([]byte("v10"), out...)
}

func sha256Of(s string) []byte { h := sha256.Sum256([]byte(s)); return h[:] }

// A synthetic v24 Cookies database: encrypted values, one expired cookie, one of another site.
func profile(t *testing.T) string {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "Default"), 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite3", filepath.Join(dir, "Default", "Cookies"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	future := (time.Now().Unix() + 11644473600 + 3600) * 1_000_000
	past := (time.Now().Unix() + 11644473600 - 3600) * 1_000_000
	for _, q := range []string{
		`create table meta (key text, value text)`, `insert into meta values ('version', '24')`,
		`create table cookies (host_key text, name text, value text, encrypted_value blob, expires_utc integer)`,
	} {
		if _, err = db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		host, name, value string
		expires           int64
	}{{".facebook.com", "xs", "sealed-xs", future}, {".facebook.com", "datr", "sealed-datr", 0}, {".facebook.com", "old", "gone", past}, {".example.com", "xs", "other-site", future}} {
		if _, err = db.Exec(`insert into cookies values (?, ?, '', ?, ?)`, c.host, c.name, seal(c.host, c.value), c.expires); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestCookiesDecryptsLiveCookiesOfTheHostOnly(t *testing.T) {
	got, err := Cookies(profile(t), "facebook.com")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got["xs"] != "sealed-xs" || got["datr"] != "sealed-datr" {
		t.Fatalf("got %v", got)
	}
}

func TestNoProfileOrNoCookiesIsAnError(t *testing.T) {
	if _, err := Cookies(t.TempDir(), "facebook.com"); err == nil {
		t.Fatal("empty dir must fail")
	}
	if _, err := Cookies(profile(t), "linkedin.com"); err == nil {
		t.Fatal("a host with no cookies must fail")
	}
}
