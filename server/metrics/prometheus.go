package metrics

import (
	"bufio"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// BuildInfo labels grain_build_info.
type BuildInfo struct {
	Version, Commit string
}

// WritePrometheus writes every counter and level in the Prometheus text
// format (version 0.0.4).
func WritePrometheus(w io.Writer, info BuildInfo) error {
	t := CurrentTotals()
	g := CurrentGauges()
	b := bufio.NewWriter(w)

	metric := func(name, typ, help string) {
		fmt.Fprintf(b, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, typ)
	}
	value := func(name string, v int64) {
		b.WriteString(name)
		b.WriteByte(' ')
		b.WriteString(strconv.FormatInt(v, 10))
		b.WriteByte('\n')
	}
	one := func(name, typ, help string, v int64) {
		metric(name, typ, help)
		value(name, v)
	}

	one("grain_events_accepted_total", "counter", "Client events stored.", t.Accepted)
	one("grain_events_duplicate_total", "counter", "Client events the relay already had.", t.Duplicates)
	one("grain_event_bytes_accepted_total", "counter", "Bytes of client events stored.", t.Bytes)
	metric("grain_events_rejected_total", "counter", "Client events refused, by the reason prefix of the OK message.")
	for i, r := range Reasons {
		value(`grain_events_rejected_total{reason="`+r+`"}`, t.Rejected[i])
	}
	metric("grain_connections_refused_total", "counter", "Connections turned away before being served, by reason.")
	for i, r := range RefuseReasons {
		value(`grain_connections_refused_total{reason="`+r+`"}`, t.Refused[i])
	}
	one("grain_connections_opened_total", "counter", "Connections accepted.", t.ConnsOpened)
	one("grain_reqs_total", "counter", "REQ subscriptions.", t.Reqs)
	one("grain_counts_total", "counter", "COUNT requests.", t.Counts)
	one("grain_neg_sessions_total", "counter", "NIP-77 sync sessions clients opened.", t.Negs)
	one("grain_purged_events_total", "counter", "Events the purger deleted.", t.Purged)
	one("grain_sync_pulled_total", "counter", "Events user sync fetched and stored.", t.SyncPulled)
	one("grain_sync_pushed_total", "counter", "Events user sync sent to users' relays.", t.SyncPushed)
	one("grain_messages_sent_total", "counter", "Messages sent to clients.", g.MessagesSent)
	one("grain_db_write_errors_total", "counter", "Database writes that failed after being queued.", g.WriteErrors)

	one("grain_connections", "gauge", "Open connections.", g.Conns)
	one("grain_heap_bytes", "gauge", "Go heap in use, garbage included.", g.HeapBytes)
	one("grain_heap_limit_bytes", "gauge", "heap_size_mb in bytes; 0 when unset.", g.HeapLimitBytes)
	one("grain_db_used_bytes", "gauge", "Bytes the database uses.", g.DBUsedBytes)
	one("grain_db_map_bytes", "gauge", "Database map size (map_size_mb).", g.DBMapBytes)
	one("grain_db_events", "gauge", "Stored events, refreshed at most every 30 s.", g.DBEvents)
	one("grain_uptime_seconds", "gauge", "Seconds since the process started.", g.UptimeSeconds)

	metric("grain_build_info", "gauge", "Always 1; labels carry the build.")
	value(`grain_build_info{version="`+labelValue(info.Version)+`",commit="`+labelValue(info.Commit)+`"}`, 1)

	return b.Flush()
}

// labelValue escapes a Prometheus label value.
func labelValue(s string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(s)
}

// Handler serves /metrics.
func Handler(info BuildInfo) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metrics" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		WritePrometheus(w, info)
	})
}
