package client

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	cfgType "github.com/0ceanslim/grain/config/types"
	"github.com/0ceanslim/grain/server/metrics"
)

var seedOnce sync.Once

// seedTraffic writes a metrics.json with 60 days and 48 hours of made-up
// traffic and starts the metrics history from it. The history starts once
// per process, so every test shares the seed.
func seedTraffic(t *testing.T) {
	t.Helper()
	seedOnce.Do(func() {
		dir, err := os.MkdirTemp("", "grain-traffic")
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC().Truncate(time.Hour)
		var hours, days []metrics.Bucket
		for i := 47; i >= 1; i-- {
			n := int64(200 + (i*37)%150)
			hours = append(hours, metrics.Bucket{Start: now.Add(-time.Duration(i) * time.Hour).Unix(),
				Accepted: n, Bytes: n * 900, Rejected: map[string]int64{"rate-limited": int64(i % 9), "invalid": 2},
				Refused: map[string]int64{"memory": int64(i % 3)}, PeakConns: 40 + int64(i%7)})
		}
		today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
		for i := 59; i >= 1; i-- {
			n := int64(5000 + (i*911)%3000)
			days = append(days, metrics.Bucket{Start: today.AddDate(0, 0, -i).Unix(), Accepted: n, Bytes: n * 850,
				Rejected: map[string]int64{"blocked": int64(i % 40)}, DBBytes: int64(60-i) * 9 << 20, DBEvents: int64(60-i) * 5000})
		}
		b, _ := json.Marshal(map[string]any{"version": 1, "hours": hours, "days": days,
			"hour": metrics.Bucket{Start: now.Unix(), Accepted: 120, Bytes: 120 * 800},
			"day":  metrics.Bucket{Start: today.Unix(), Accepted: 3000, Bytes: 3000 * 820, DBBytes: 545 << 20}})
		if err := os.WriteFile(filepath.Join(dir, "metrics.json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
		metrics.Start(dir)
	})
}

func TestAdminTrafficPanel(t *testing.T) {
	seedTraffic(t)
	d := buildTraffic(time.Now())
	if d.Empty {
		t.Fatal("seeded history reads as empty")
	}
	body := renderSections(t, AdminSection{ID: "ops", Title: "Operations", Config: d})
	for _, want := range []string{
		"Events per hour, last 48 hours", "Events per day, last 90 days", "Database size, end of each day",
		`class="viz-s1"`, `class="viz-s2"`, "<title>", "rate-limited", "memory", "Show as a table",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("traffic panel missing %q", want)
		}
	}
	if n := strings.Count(body, `class="viz-hit"`); n < 48+60 {
		t.Errorf("%d hover targets, want one per bar and point", n)
	}
}

func TestCountAndSizes(t *testing.T) {
	for in, want := range map[int64]string{0: "0", 999: "999", 1000: "1,000", 1234567: "1,234,567", -4500: "-4,500"} {
		if got := count(in); got != want {
			t.Errorf("count(%d) = %q, want %q", in, got, want)
		}
	}
	if got := byteSize(1536); got != "1.5 KB" {
		t.Errorf("byteSize(1536) = %q", got)
	}
	if got := niceCeil(347); got != 500 {
		t.Errorf("niceCeil(347) = %v", got)
	}
}

func TestAdminMetricsSection(t *testing.T) {
	body := renderSections(t, AdminSection{ID: "metrics", Title: "Metrics", Method: "grain_updatemetrics",
		Config: cfgType.MetricsConfig{Enabled: true, Listen: "10.0.0.5:9187"}})
	for _, want := range []string{`data-method="grain_updatemetrics"`, `name="enabled"`, "checked", `value="10.0.0.5:9187"`} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics section missing %q", want)
		}
	}
}
