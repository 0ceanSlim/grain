package metrics

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestReasonIndex(t *testing.T) {
	for msg, want := range map[string]string{
		"invalid: bad sig":         "invalid",
		"rate-limited: slow down":  "rate-limited",
		"blocked: pubkey banned":   "blocked",
		"auth-required: login":     "auth-required",
		"Global event size limit":  "other",
		"duplicate: already have":  "other",
		"error: database not here": "error",
	} {
		if got := Reasons[reasonIndex(msg)]; got != want {
			t.Errorf("%q -> %q, want %q", msg, got, want)
		}
	}
}

// Minutes roll into the hour and day they fall in; a new hour or day
// closes the last one.
func TestTickRollsUp(t *testing.T) {
	hist := &history{}
	base := time.Date(2026, 12, 20, 23, 58, 0, 0, time.UTC)
	var tot Totals
	step := func(min int, accepted int64, reject string) {
		tot.Accepted += accepted
		tot.Bytes += accepted * 100
		if reject != "" {
			tot.Rejected[reasonIndex(reject)]++
		}
		hist.tick(base.Add(time.Duration(min)*time.Minute), tot, Gauges{Conns: int64(min), DBUsedBytes: int64(1000 + min)})
	}
	step(1, 5, "")                // 23:58
	step(2, 3, "invalid: x")      // 23:59
	step(3, 7, "rate-limited: y") // 00:00 next day
	step(4, 1, "")                // 00:01

	if len(hist.minutes) != 4 {
		t.Fatalf("minutes = %d", len(hist.minutes))
	}
	if len(hist.hours) != 1 || hist.hours[0].Accepted != 8 || hist.hours[0].Rejected["invalid"] != 1 {
		t.Fatalf("closed hour = %+v", hist.hours)
	}
	if hist.hours[0].PeakConns != 2 || hist.hours[0].DBBytes != 1002 {
		t.Errorf("closed hour levels = %+v", hist.hours[0])
	}
	if len(hist.days) != 1 || hist.days[0].Accepted != 8 || hist.days[0].Bytes != 800 {
		t.Fatalf("closed day = %+v", hist.days)
	}
	if hist.hour.Accepted != 8 || hist.hour.Rejected["rate-limited"] != 1 {
		t.Errorf("current hour = %+v", hist.hour)
	}
	if want := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC).Unix(); hist.day.Start != want {
		t.Errorf("current day starts %d, want %d", hist.day.Start, want)
	}
}

func TestHoursAndMinutesBounded(t *testing.T) {
	hist := &history{}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var tot Totals
	for i := 1; i <= (keepHours+50)*60; i += 30 {
		tot.Accepted++
		hist.tick(base.Add(time.Duration(i)*time.Minute), tot, Gauges{})
	}
	if len(hist.minutes) > keepMinutes {
		t.Errorf("minutes = %d", len(hist.minutes))
	}
	if len(hist.hours) != keepHours {
		t.Errorf("hours = %d, want %d", len(hist.hours), keepHours)
	}
	if len(hist.days) < 31 {
		t.Errorf("days = %d, want every day kept", len(hist.days))
	}
}

// The saved file brings hours and days back, and stays small: a year of
// days is well under the 150 KB the docs promise.
func TestFlushAndLoad(t *testing.T) {
	dir := t.TempDir()
	old := h
	t.Cleanup(func() { h = old })
	h = &history{path: filepath.Join(dir, historyFile)}
	base := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	var tot Totals
	for d := 0; d < 366; d++ {
		tot.Accepted += 1000
		tot.Bytes += 900_000
		tot.Rejected[0] += 3
		tot.Reqs += 5000
		h.tick(base.Add(time.Duration(d)*24*time.Hour+time.Minute), tot, Gauges{Conns: 40, HeapBytes: 50 << 20, DBUsedBytes: int64(d) << 20, DBEvents: int64(d) * 1000})
	}
	Flush()
	fi, err := os.Stat(h.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("metrics.json: %d bytes, %d days, %d hours", fi.Size(), len(h.days), len(h.hours))
	// 366 days plus up to 720 hours of the same shape.
	if fi.Size() > 400_000 {
		t.Errorf("metrics.json is %d bytes for a year", fi.Size())
	}

	days := len(h.days)
	h = &history{path: h.path}
	h.load()
	if len(h.days) != days || h.day.Start == 0 {
		t.Fatalf("loaded %d days (want %d), current day %d", len(h.days), days, h.day.Start)
	}
	b, _ := os.ReadFile(h.path)
	if strings.Contains(string(b), `"duplicates":0`) {
		t.Errorf("zero counters should be left out of the file")
	}
}

func TestConnOpenedTracksPeak(t *testing.T) {
	peakConns.Store(0)
	ConnOpened(3)
	ConnOpened(9)
	ConnOpened(4)
	if p := peakConns.Load(); p != 9 {
		t.Fatalf("peak = %d", p)
	}
}
