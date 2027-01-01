package pace

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCountAddsOneRowToTheSharedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "counts", "facebook.json")
	if err := Count(path); err != nil {
		t.Fatal(err)
	}
	old := float64(time.Now().Add(-9 * 24 * time.Hour).Unix())
	seed, _ := json.Marshal([][2]float64{{old, 1}, {old + 2*86400, 5}})
	if err := os.WriteFile(path, seed, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Count(path); err != nil {
		t.Fatal(err)
	}
	var rows [][2]float64
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &rows); err != nil || len(rows) != 2 || rows[0][1] != 5 || rows[1][1] != 1 || time.Since(time.Unix(int64(rows[1][0]), 0)) > time.Minute {
		t.Fatalf("rows %s (%v): want the week's row kept, the older one dropped and this request added", raw, err)
	}
}

func TestCountThatCannotBeReadSaysSo(t *testing.T) {
	path := filepath.Join(t.TempDir(), "facebook.json")
	if err := os.WriteFile(path, []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Count(path); err == nil {
		t.Fatal("a count nobody can read must stop the request, not be overwritten")
	}
}

func TestCountFileNamesTheAccount(t *testing.T) {
	t.Setenv("HOME", "/h")
	for dir, want := range map[string]string{"/s/msgr": "facebook.json", "/s/msgr/accounts/work": "facebook.work.json"} {
		if got := CountFile(dir); got != "/h/.local/state/cli-session/counts/"+want {
			t.Fatalf("%s: %s", dir, got)
		}
	}
}
