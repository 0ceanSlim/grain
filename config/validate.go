package config

import (
	"fmt"
	"net"
	"strconv"
	"strings"

	cfgType "github.com/0ceanslim/grain/config/types"
	"github.com/0ceanslim/grain/server/utils"
)

// ValidateAndApplyDefaults checks the config for zero-valued fields and applies
// sensible defaults. It returns a list of warnings for each default applied and
// an error if the config is truly broken.
func ValidateAndApplyDefaults(cfg *cfgType.ServerConfig) (warnings []string, err error) {
	// Database defaults
	if cfg.Database.Path == "" {
		cfg.Database.Path = "data"
		warnings = append(warnings, "database.path was empty, defaulting to \"data\"")
	}
	if cfg.Database.MapSizeMB == 0 {
		cfg.Database.MapSizeMB = 4096
		warnings = append(warnings, "database.map_size_mb was 0, defaulting to 4096 (4 GB)")
	}
	// database.fulltext_kinds: nil means "not set" and nostrdb.Open applies
	// its default; an explicit empty list is a deliberate opt-out, so it is
	// left alone. Only the values need checking here.
	for _, k := range cfg.Database.FulltextKinds {
		if k < 0 || k > 65535 {
			return warnings, fmt.Errorf("database.fulltext_kinds: %d is not a valid event kind (0-65535)", k)
		}
	}

	// Server defaults
	if cfg.Server.Port == "" {
		cfg.Server.Port = ":8181"
		warnings = append(warnings, "server.port was empty, defaulting to \":8181\"")
	}
	if cfg.Server.ReadTimeout == 0 {
		cfg.Server.ReadTimeout = 10
		warnings = append(warnings, "server.read_timeout was 0, defaulting to 10")
	}
	if cfg.Server.WriteTimeout == 0 {
		cfg.Server.WriteTimeout = 10
		warnings = append(warnings, "server.write_timeout was 0, defaulting to 10")
	}
	if cfg.Server.IdleTimeout == 0 {
		cfg.Server.IdleTimeout = 120
		warnings = append(warnings, "server.idle_timeout was 0, defaulting to 120")
	}
	if cfg.Server.MaxSubscriptionsPerClient == 0 {
		cfg.Server.MaxSubscriptionsPerClient = 10
		warnings = append(warnings, "server.max_subscriptions_per_client was 0, defaulting to 10")
	}
	if cfg.Server.ImplicitReqLimit == 0 {
		cfg.Server.ImplicitReqLimit = 500
		warnings = append(warnings, "server.implicit_req_limit was 0, defaulting to 500")
	}
	if cfg.Server.MaxFiltersPerReq == 0 {
		cfg.Server.MaxFiltersPerReq = 32
		warnings = append(warnings, "server.max_filters_per_req was 0, defaulting to 32")
	}

	// Client (built-in Nostr client) defaults. An unset client_tag block (empty
	// name) means "never configured" → grain's client tag is on, named "grain"
	// (#99). Once the admin section writes it, the name is non-empty so this
	// won't re-trigger and an explicit `enabled: false` is respected.
	if cfg.Client.ClientTag.Name == "" {
		cfg.Client.ClientTag.Name = "grain"
		cfg.Client.ClientTag.Enabled = true
		warnings = append(warnings, "client.client_tag unset, defaulting to enabled (\"grain\")")
	}

	// Logging defaults
	if cfg.Logging.Level == "" {
		cfg.Logging.Level = "info"
		warnings = append(warnings, "logging.level was empty, defaulting to \"info\"")
	}
	if cfg.Logging.File == "" {
		cfg.Logging.File = "debug"
		warnings = append(warnings, "logging.file was empty, defaulting to \"debug\"")
	}
	if cfg.Logging.MaxSizeMB == 0 {
		cfg.Logging.MaxSizeMB = 10
		warnings = append(warnings, "logging.max_log_size_mb was 0, defaulting to 10")
	}
	if cfg.Logging.BackupCount == 0 {
		cfg.Logging.BackupCount = 2
		warnings = append(warnings, "logging.backup_count was 0, defaulting to 2")
	}
	if cfg.Logging.CheckIntervalMin == 0 {
		cfg.Logging.CheckIntervalMin = 5
		warnings = append(warnings, "logging.check_interval_min was 0, defaulting to 5")
	}

	// Event purge clock. Both keys are new in 0.8, so leaving them out of an
	// older config is normal and defaults quietly.
	if cfg.EventPurge.RetentionClock == "" {
		cfg.EventPurge.RetentionClock = cfgType.RetentionClockReceived
	}
	if cfg.EventPurge.LateArrivalMinutes == 0 {
		cfg.EventPurge.LateArrivalMinutes = cfgType.DefaultLateArrivalMinutes
	}
	if err := ValidateEventPurge(cfg.EventPurge); err != nil {
		return warnings, err
	}

	// User sync is new in 0.9; missing keys default quietly.
	if cfg.UserSync.PublicUsers == "" {
		cfg.UserSync.PublicUsers = cfgType.UserSyncPublicNIP05
	}
	if cfg.UserSync.MaxEventsPerUser == 0 {
		cfg.UserSync.MaxEventsPerUser = cfgType.DefaultUserSyncMaxEvents
	}
	if cfg.UserSync.IntervalHours == 0 {
		cfg.UserSync.IntervalHours = cfgType.DefaultUserSyncIntervalHours
	}
	if err := ValidateUserSync(cfg.UserSync); err != nil {
		return warnings, err
	}

	if strings.TrimSpace(cfg.Metrics.Listen) == "" {
		cfg.Metrics.Listen = cfgType.DefaultMetricsListen
	}
	if cfg.Metrics.Enabled {
		if err := ValidateListenAddr(cfg.Metrics.Listen); err != nil {
			return warnings, fmt.Errorf("metrics.listen: %w", err)
		}
	}

	// The level dropdown only has lowercase options and the logger takes
	// any case, so store it lowercase.
	cfg.Logging.Level = strings.ToLower(strings.TrimSpace(cfg.Logging.Level))

	// Rate limit defaults
	if cfg.RateLimit.MaxEventSize == 0 {
		cfg.RateLimit.MaxEventSize = 524288
		warnings = append(warnings, "rate_limit.max_event_size was 0, defaulting to 524288 (512 KB)")
	}

	// Validation errors (after defaults are applied)
	if perr := ValidateListenAddr(cfg.Server.Port); perr != nil {
		err = fmt.Errorf("server.port: %w", perr)
	}
	if err == nil && cfg.RateLimit.MaxContentLength < 0 {
		err = fmt.Errorf("rate_limit.max_content_length %d is invalid: must be >= 0 (0 = no limit)", cfg.RateLimit.MaxContentLength)
	}
	if err == nil {
		if _, perr := utils.ParseTrustedProxies(cfg.Server.TrustedProxies); perr != nil {
			err = fmt.Errorf("server.trusted_proxies: %w", perr)
		}
	}

	return warnings, err
}

// ValidateEventPurge rejects event_purge values the purger can't act on. It
// runs at load and on admin writes, so a bad value from the dashboard or API
// is refused instead of being saved and failing the next start.
func ValidateEventPurge(ep cfgType.EventPurgeConfig) error {
	switch ep.RetentionClock {
	case "", cfgType.RetentionClockReceived, cfgType.RetentionClockCreatedAt:
	default:
		return fmt.Errorf("event_purge.retention_clock %q is invalid: use %q or %q",
			ep.RetentionClock, cfgType.RetentionClockReceived, cfgType.RetentionClockCreatedAt)
	}
	if ep.Enabled && ep.PurgeIntervalMinutes < 1 {
		return fmt.Errorf("event_purge.purge_interval_minutes %d is invalid: must be at least 1", ep.PurgeIntervalMinutes)
	}
	if ep.Enabled && ep.KeepIntervalHours < 1 {
		return fmt.Errorf("event_purge.keep_interval_hours %d is invalid: must be at least 1", ep.KeepIntervalHours)
	}
	if ep.LateArrivalMinutes < 0 {
		return fmt.Errorf("event_purge.late_arrival_minutes %d is invalid: must be >= 0 (0 = default %d)",
			ep.LateArrivalMinutes, cfgType.DefaultLateArrivalMinutes)
	}
	return nil
}

// ValidateUserSync rejects user_sync values the syncer can't act on, at load
// and on admin writes.
func ValidateUserSync(us cfgType.UserSyncConfig) error {
	switch us.PublicUsers {
	case "", cfgType.UserSyncPublicNIP05, cfgType.UserSyncPublicAnyone:
	default:
		return fmt.Errorf("user_sync.public_users %q is invalid: use %q or %q",
			us.PublicUsers, cfgType.UserSyncPublicNIP05, cfgType.UserSyncPublicAnyone)
	}
	if us.SinceDays < 0 {
		return fmt.Errorf("user_sync.since_days %d is invalid: must be >= 0 (0 = all history)", us.SinceDays)
	}
	if us.MaxEventsPerUser < 0 {
		return fmt.Errorf("user_sync.max_events_per_user %d is invalid: must be >= 0", us.MaxEventsPerUser)
	}
	if us.IntervalHours < 0 {
		return fmt.Errorf("user_sync.interval_hours %d is invalid: must be >= 0", us.IntervalHours)
	}
	for _, k := range us.Kinds {
		if k < 0 || k > 65535 {
			return fmt.Errorf("user_sync.kinds: %d is not a kind", k)
		}
	}
	return nil
}

// ValidateListenAddr checks server.port: ":8181" or "host:8181", as
// http.Server takes it.
func ValidateListenAddr(addr string) error {
	host, port, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return fmt.Errorf("%q is invalid: use \":8181\" or \"127.0.0.1:8181\"", addr)
	}
	_ = host
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("%q is invalid: the port must be 1-65535", addr)
	}
	return nil
}

// ValidateRateLimit rejects limits that would cut clients off: a rate of
// zero lets a connection send only its burst, ever.
func ValidateRateLimit(rl cfgType.RateLimitConfig) error {
	check := func(name string, limit float64, burst int) error {
		if limit <= 0 {
			return fmt.Errorf("%s limit must be above 0 (got %v)", name, limit)
		}
		if burst < 1 {
			return fmt.Errorf("%s burst must be at least 1 (got %d)", name, burst)
		}
		return nil
	}
	if err := check("ws", rl.WsLimit, rl.WsBurst); err != nil {
		return err
	}
	if err := check("event", rl.EventLimit, rl.EventBurst); err != nil {
		return err
	}
	if err := check("req", rl.ReqLimit, rl.ReqBurst); err != nil {
		return err
	}
	for name, c := range rl.CategoryLimits {
		if err := check("category "+name, c.Limit, c.Burst); err != nil {
			return err
		}
	}
	for _, k := range rl.KindLimits {
		if err := check(fmt.Sprintf("kind %d", k.Kind), k.Limit, k.Burst); err != nil {
			return err
		}
	}
	for _, k := range rl.KindSizeLimits {
		if k.MaxSize < 1 {
			return fmt.Errorf("kind %d max size must be at least 1 byte", k.Kind)
		}
	}
	if rl.MaxEventSize < 0 || rl.MaxContentLength < 0 {
		return fmt.Errorf("max_event_size and max_content_length must be >= 0")
	}
	return nil
}
