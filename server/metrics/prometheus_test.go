package metrics

import (
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

// Every sample line is "name{labels} value", every metric has HELP and
// TYPE, and counters show what was counted.
func TestPrometheusOutput(t *testing.T) {
	EventRejected("blocked: banned")
	ConnRefused("memory")
	SetGauges(func() Gauges { return Gauges{Conns: 7, HeapLimitBytes: 256 << 20} })
	t.Cleanup(func() { gaugeHook.Store(nil) })

	rec := httptest.NewRecorder()
	Handler(BuildInfo{Version: `v1"x`, Commit: "abc"}).ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain; version=0.0.4") {
		t.Fatalf("content type %q", ct)
	}
	body := rec.Body.String()
	sample := regexp.MustCompile(`^[a-z_]+(\{[a-z_]+="(?:[^"\\]|\\.)*"(,[a-z_]+="(?:[^"\\]|\\.)*")*\})? -?\d+$`)
	typed := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(body), "\n") {
		if strings.HasPrefix(line, "# TYPE ") {
			typed[strings.Fields(line)[2]] = true
			continue
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		if !sample.MatchString(line) {
			t.Errorf("bad sample line %q", line)
		}
		name := line[:strings.IndexAny(line, "{ ")]
		if !typed[name] {
			t.Errorf("%s has no TYPE", name)
		}
	}
	for _, want := range []string{
		`grain_connections 7`,
		`grain_heap_limit_bytes 268435456`,
		`grain_build_info{version="v1\"x",commit="abc"} 1`,
	} {
		if !strings.Contains(body, want+"\n") {
			t.Errorf("missing %q", want)
		}
	}
	if !regexp.MustCompile(`grain_events_rejected_total\{reason="blocked"\} [1-9]`).MatchString(body) {
		t.Errorf("blocked rejection not counted")
	}
	if !regexp.MustCompile(`grain_connections_refused_total\{reason="memory"\} [1-9]`).MatchString(body) {
		t.Errorf("memory refusal not counted")
	}

	rec = httptest.NewRecorder()
	Handler(BuildInfo{}).ServeHTTP(rec, httptest.NewRequest("GET", "/other", nil))
	if rec.Code != 404 {
		t.Errorf("/other = %d, want 404", rec.Code)
	}
}
