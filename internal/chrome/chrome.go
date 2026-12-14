// Package chrome reads a Chrome user-data dir's cookies from its files on disk: no browser is started and no debugging port is used.
package chrome

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha1"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

// EnvProfile names the Chrome user-data dir; the default is Chrome's own on Linux.
const EnvProfile = "MSGR_CHROME_PROFILE"

// Profile is the owner Chrome's user-data dir.
func Profile() string {
	if p := os.Getenv(EnvProfile); p != "" {
		return p
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "google-chrome")
}

// shortcut: only the `v10` encryption (Linux `--password-store=basic`, key "peanuts"); a keyring-backed `v11` cookie is skipped, add a secret-tool lookup if ever needed.
func key() []byte {
	mac := hmac.New(sha1.New, []byte("peanuts"))
	mac.Write([]byte("saltysalt\x00\x00\x00\x01")) // PBKDF2-HMAC-SHA1, one iteration: the first block is HMAC(password, salt || 1)
	return mac.Sum(nil)[:16]
}

func decrypt(blob []byte, stripHash bool) (string, bool) {
	if len(blob) < 3+aes.BlockSize || string(blob[:3]) != "v10" || (len(blob)-3)%aes.BlockSize != 0 {
		return "", false
	}
	block, err := aes.NewCipher(key())
	if err != nil {
		return "", false
	}
	plain := make([]byte, len(blob)-3)
	cipher.NewCBCDecrypter(block, []byte(strings.Repeat(" ", aes.BlockSize))).CryptBlocks(plain, blob[3:])
	pad := int(plain[len(plain)-1])
	if pad == 0 || pad > aes.BlockSize || pad > len(plain) {
		return "", false
	}
	plain = plain[:len(plain)-pad]
	if stripHash { // database version 24+ prefixes the host's SHA-256
		if len(plain) < 32 {
			return "", false
		}
		plain = plain[32:]
	}
	return string(plain), true
}

// Cookies returns name -> value of the live cookies of host and its subdomains (the latest-expiring one wins a name).
func Cookies(profile, host string) (map[string]string, error) {
	var src string
	for _, p := range []string{"Default/Network/Cookies", "Default/Cookies"} {
		if _, err := os.Stat(filepath.Join(profile, p)); err == nil {
			src = filepath.Join(profile, p)
			break
		}
	}
	if src == "" {
		return nil, fmt.Errorf("no Cookies file in Chrome profile %s", profile)
	}
	dir, err := os.MkdirTemp("", "msgr-chrome-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	copyPath := filepath.Join(dir, "Cookies") // Chrome keeps the live file locked
	in, err := os.Open(src)
	if err != nil {
		return nil, err
	}
	out, err := os.OpenFile(copyPath, os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		in.Close()
		return nil, err
	}
	_, err = io.Copy(out, in)
	in.Close()
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite3", "file:"+copyPath+"?mode=ro")
	if err != nil {
		return nil, err
	}
	defer db.Close()
	var version int
	_ = db.QueryRow(`select cast(value as integer) from meta where key = 'version'`).Scan(&version)
	rows, err := db.Query(`select name, value, encrypted_value, expires_utc from cookies where host_key = ? or host_key like ? order by expires_utc`, host, "%."+host)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	now := time.Now().Unix()
	jar := map[string]string{}
	for rows.Next() {
		var name, value string
		var blob []byte
		var expires int64
		if err = rows.Scan(&name, &value, &blob, &expires); err != nil {
			return nil, err
		}
		if expires != 0 && expires/1_000_000-11644473600 < now {
			continue
		}
		if value == "" {
			var ok bool
			if value, ok = decrypt(blob, version >= 24); !ok {
				continue
			}
		}
		jar[name] = value
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if len(jar) == 0 {
		return nil, errors.New("no cookies of " + host + " in the Chrome profile")
	}
	return jar, nil
}
