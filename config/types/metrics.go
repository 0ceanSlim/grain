package config

// DefaultMetricsListen is where /metrics listens unless set: loopback
// only, never the relay's public port.
const DefaultMetricsListen = "127.0.0.1:9187"

// MetricsConfig serves Prometheus metrics on their own address (#12).
// The dashboard's charts don't need it; this is for an operator's own
// Prometheus or Grafana.
type MetricsConfig struct {
	Enabled bool   `yaml:"enabled" json:"enabled"`
	Listen  string `yaml:"listen" json:"listen"` // host:port; default 127.0.0.1:9187
}
