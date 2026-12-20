package server

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/0ceanslim/grain/config"
	"github.com/0ceanslim/grain/server/db/nostrdb"
	nostr "github.com/0ceanslim/grain/server/types"
)

// exportFlags open the database for reading only, beside a relay that may
// be running on it: no migrations and no text indexing, so the export's
// nostrdb never writes. (NO_STATS is already among the relay flags.)
const exportFlags = 1<<0 | 1<<2 // NDB_FLAG_NOMIGRATE | NDB_FLAG_NO_FULLTEXT

// ParseExportArgs reads --export <file> and the filter flags that narrow
// it from args. file is "" when there's no --export. "-" means stdout.
//
//	--kinds 1,7  --authors <hex>,<hex>  --since <unix>  --until <unix>
func ParseExportArgs(args []string) (file string, f *nostr.Filter, err error) {
	var filter nostr.Filter
	narrowed := false
	for i := 0; i < len(args); i++ {
		name := args[i]
		switch name {
		case "--export", "--kinds", "--authors", "--since", "--until":
		default:
			continue
		}
		if i+1 >= len(args) {
			return "", nil, fmt.Errorf("%s needs a value", name)
		}
		i++
		v := args[i]
		switch name {
		case "--export":
			file = v
		case "--kinds":
			for _, s := range strings.Split(v, ",") {
				k, err := strconv.Atoi(strings.TrimSpace(s))
				if err != nil || k < 0 {
					return "", nil, fmt.Errorf("--kinds: %q isn't a kind", s)
				}
				filter.Kinds = append(filter.Kinds, k)
			}
			narrowed = true
		case "--authors":
			for _, s := range strings.Split(v, ",") {
				s = strings.ToLower(strings.TrimSpace(s))
				if len(s) != 64 || strings.Trim(s, "0123456789abcdef") != "" {
					return "", nil, fmt.Errorf("--authors: %q isn't a hex pubkey", s)
				}
				filter.Authors = append(filter.Authors, s)
			}
			narrowed = true
		case "--since", "--until":
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n < 0 {
				return "", nil, fmt.Errorf("%s: %q isn't a unix timestamp", name, v)
			}
			t := time.Unix(n, 0)
			if name == "--since" {
				filter.Since = &t
			} else {
				filter.Until = &t
			}
			narrowed = true
		}
	}
	if file == "" {
		if narrowed {
			return "", nil, fmt.Errorf("--kinds, --authors, --since and --until only go with --export")
		}
		return "", nil, nil
	}
	if narrowed {
		f = &filter
	}
	return file, f, nil
}

// ExportEvents writes the relay's events, or those f matches, to filename
// as JSON lines, the format --import reads. "-" writes to stdout. The relay
// can keep running: the export reads one snapshot and never writes.
func ExportEvents(filename string, f *nostr.Filter) error {
	if err := ensureConfigFiles(); err != nil {
		return fmt.Errorf("failed to ensure config files: %w", err)
	}
	cfg, err := config.LoadConfig(config.ConfigPath("config.yml"))
	if err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}
	dbPath := cfg.Database.Path
	if dbPath == "" {
		dbPath = "data"
	}
	if !filepath.IsAbs(dbPath) {
		dbPath = filepath.Join(config.GetDataDir(), dbPath)
	}
	if _, err := os.Stat(filepath.Join(dbPath, "data.mdb")); err != nil {
		return fmt.Errorf("no database at %s: %w", dbPath, err)
	}
	mapSizeMB := cfg.Database.MapSizeMB
	if mapSizeMB <= 0 {
		mapSizeMB = 65536
	}

	var out io.Writer = os.Stdout
	var file *os.File
	if filename != "-" {
		if file, err = os.Create(filename); err != nil {
			return fmt.Errorf("failed to create export file: %w", err)
		}
		out = file
	}

	db, err := nostrdb.OpenWithOptions(dbPath, nostrdb.Options{
		MapSizeMB:     mapSizeMB,
		IngestThreads: 1,
		Flags:         exportFlags,
	})
	if err != nil {
		if file != nil {
			file.Close()
			os.Remove(filename)
		}
		return fmt.Errorf("failed to open nostrdb: %w", err)
	}
	defer db.Close()

	fmt.Fprintf(os.Stderr, "Exporting from %s\n", dbPath)
	start := time.Now()
	last := start
	n, err := db.Export(out, f, func(n int) {
		if time.Since(last) >= 250*time.Millisecond {
			fmt.Fprintf(os.Stderr, "\r%d events", n)
			last = time.Now()
		}
	})
	if file != nil {
		if cerr := file.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			os.Remove(filename)
		}
	}
	if err != nil {
		return fmt.Errorf("export stopped: %w", err)
	}
	fmt.Fprintf(os.Stderr, "\rExported %d events in %s\n", n, time.Since(start).Round(time.Millisecond))
	return nil
}
