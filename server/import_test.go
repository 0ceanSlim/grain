package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"

	"github.com/0ceanslim/grain/config"
	"github.com/0ceanslim/grain/server/db/nostrdb"
)

// Importing a file into a relay that already holds its events leaves every
// one of them in place, and a version older than the stored one is passed
// over at once rather than retried.
func TestImportTwiceKeepsEvents(t *testing.T) {
	old := config.GetDataDir()
	dir := t.TempDir()
	config.SetDataDir(dir)
	t.Cleanup(func() { config.SetDataDir(old) })
	for name, example := range map[string]string{
		"config.yml":          "config.example.yml",
		"whitelist.yml":       "whitelist.example.yml",
		"blacklist.yml":       "blacklist.example.yml",
		"relay_metadata.json": "relay_metadata.example.json",
	} {
		b, err := os.ReadFile(filepath.Join("..", "docs", "examples", example))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	priv, _ := btcec.NewPrivateKey()
	stale := signTest(t, priv, 0, `{"name":"old"}`, nil)
	time.Sleep(1100 * time.Millisecond) // created_at is in whole seconds
	keep := []any{
		signTest(t, priv, 0, `{"name":"new"}`, nil),
		signTest(t, priv, 1, "a note", nil),
		signTest(t, priv, 10002, "", [][]string{{"r", "wss://relay.example"}}),
		signTest(t, priv, 30078, "x", [][]string{{"d", "settings"}}),
	}
	file := filepath.Join(dir, "events.jsonl")
	f, err := os.Create(file)
	if err != nil {
		t.Fatal(err)
	}
	enc := json.NewEncoder(f)
	for _, e := range append(keep, stale) {
		if err := enc.Encode(e); err != nil {
			t.Fatal(err)
		}
	}
	f.Close()

	start := time.Now()
	for range 2 {
		if err := ImportEvents(file); err != nil {
			t.Fatal(err)
		}
	}
	if d := time.Since(start); d > 8*time.Second {
		t.Errorf("two imports took %s", d)
	}

	db, err := nostrdb.OpenWithOptions(filepath.Join(dir, "data"), nostrdb.Options{MapSizeMB: 64, IngestThreads: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	total, _, err := db.EventStats()
	if err != nil {
		t.Fatal(err)
	}
	if total != uint64(len(keep)) {
		t.Errorf("%d events after importing twice, want %d", total, len(keep))
	}
}
