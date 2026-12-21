// Shared primitives for the admin write surface (NIP-86 #51 phase 1
// and the grain_* extensions to follow).
//
// Two pieces here:
//
//   - ConfigMu: a single package-wide mutex that callers acquire
//     before any read-modify-write on a config global. The
//     pre-existing AddToPermanentBlacklist did its read-modify-write
//     unlocked, which races on concurrent admin requests. Phase 1
//     refactors that path onto this lock; new helpers acquire it
//     too. Admin writes are infrequent enough that contention is
//     not a real concern.
//
//   - atomicWriteFile: tmp + rename, the same pattern
//     config/IPBlacklist.go:writeIPSidecar uses for the sidecar.
//     Crash-safe on POSIX *and* Windows (bare os.WriteFile is not
//     crash-safe on Windows because it truncates before writing).
//     A partial write can never leave a half-rendered YAML that
//     would break a reload.
//
// Every admin write helper is expected to:
//
//   1. Validate input (no I/O before bad data is rejected).
//   2. ConfigMu.Lock() / defer ConfigMu.Unlock().
//   3. Mutate the in-memory config global.
//   4. Marshal.
//   5. SuppressWatcherFor(path) so fsnotify doesn't fire a restart.
//   6. atomicWriteFile(path, ...).
//   7. Trigger any cache refresh.
//
// Skipping step 5 results in a 3-second full server restart per
// admin action, which drops every WebSocket connection including
// the one that issued the request.

package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	cfgType "github.com/0ceanslim/grain/config/types"
	"github.com/0ceanslim/grain/server/utils"
	"github.com/0ceanslim/grain/server/utils/log"

	"gopkg.in/yaml.v3"
)

// triggerRestartImpl is wired at startup so grain_reloadconfig can
// kick a restart through the existing restart-channel loop without
// importing server (which would cycle). Default no-op so tests
// running the config package in isolation don't blow up.
var triggerRestartImpl func() = func() {
	log.Config().Warn("config: TriggerRestart called before hook wired; no-op")
}

// SetTriggerRestart installs the hook that pushes a value onto the
// restart channel. server/startup.go wires the real implementation
// once that channel exists.
func SetTriggerRestart(fn func()) { triggerRestartImpl = fn }

// TriggerRestart asks the server to restart through the existing
// loop in server/startup.go. The HTTP response to whoever called
// this has already returned by the time the restart fires —
// fsnotify-suppressed admin writes mean only an explicit call
// kicks the restart, which is the whole point of staging config
// updates.
func TriggerRestart() { triggerRestartImpl() }

// ConfigMu serializes admin writes across the whole config package.
// Public so write helpers in config/Blacklist.go, config/Whitelist.go,
// config/IPBlacklist.go and server/utils/loadRelayMetadata.go can all
// share one critical section.
var ConfigMu sync.Mutex

// AtomicWriteFile writes data to a temp file in the same directory
// as `path` and then renames it into place. Atomic on POSIX and
// Windows when the target is a regular file on a writable
// filesystem.
//
// Bind-mount fallback: when `path` is bind-mounted as an individual
// file (Docker, podman, Kubernetes ConfigMap projections), the host
// kernel refuses `rename` over it with EBUSY because the mount
// holds the inode. The same situation comes up when ops run grain
// behind systemd's PrivateTmp or similar overlays. Detecting this
// reliably is hard; the pragmatic fallback is "if rename fails for
// any reason, try a truncating in-place write instead". That loses
// atomicity in those environments — a crash mid-write can leave a
// partial file — but the alternative is admin writes failing
// outright, which is worse for the dashboard UX. Production
// deployments on a normal filesystem still get the atomic path.
//
// Exported so server/utils can install it as the relay-metadata
// write hook (see startup.go) without an import cycle. Callers
// inside this package also use the exported name.
//
// On failure the temp file is removed best-effort so we don't leave
// .tmp* litter; callers shouldn't rely on cleanup since the error
// is the more important signal.
// saveServerConfig marshals the supplied ServerConfig to config.yml.
// Suppresses the watcher so admin saves don't trigger an
// automatic restart — phase 2 of NIP-86 stages config changes; the
// dashboard hits grain_reloadconfig explicitly when the operator
// wants to apply pending changes.
//
// Caller MUST hold ConfigMu. Returns the marshaled bytes path on
// success (atomic write with bind-mount fallback handled by
// AtomicWriteFile).
func saveServerConfig(cfg cfgType.ServerConfig) error {
	cfg = withFileValues(cfg)
	// config.yml's blacklist: section holds only the IP fields; the rest
	// of the type lives in blacklist.yml.
	cfg.Blacklist = cfgType.BlacklistConfig{
		PermanentBlockedIPs:      cfg.Blacklist.PermanentBlockedIPs,
		IPMaxTempBans:            cfg.Blacklist.IPMaxTempBans,
		IPTempBanDuration:        cfg.Blacklist.IPTempBanDuration,
		IPRateViolationThreshold: cfg.Blacklist.IPRateViolationThreshold,
	}
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	path := ConfigPath("config.yml")
	SuppressWatcherFor(path)
	if err := AtomicWriteFile(path, data, 0644); err != nil {
		return fmt.Errorf("write config.yml: %w", err)
	}
	return nil
}

// UpdateRateLimitConfig stages a new rate-limit configuration: the
// supplied blob replaces the current cfg.RateLimit and config.yml
// is rewritten. Running rate limiters keep their buckets until the
// next reload (grain_reloadconfig); reads of cfg via GetConfig()
// see the new section immediately.
func UpdateRateLimitConfig(rl cfgType.RateLimitConfig) error {
	if err := ValidateRateLimit(rl); err != nil {
		return err
	}
	ConfigMu.Lock()
	defer ConfigMu.Unlock()
	c := GetConfig()
	if c == nil {
		return fmt.Errorf("config not loaded")
	}
	c.RateLimit = rl
	return saveServerConfig(*c)
}

// UpdateEventPurgeConfig stages a new event-purge configuration.
// Purge timers stay on the old schedule until reload.
func UpdateEventPurgeConfig(ep cfgType.EventPurgeConfig) error {
	if err := ValidateEventPurge(ep); err != nil {
		return err
	}
	ConfigMu.Lock()
	defer ConfigMu.Unlock()
	c := GetConfig()
	if c == nil {
		return fmt.Errorf("config not loaded")
	}
	c.EventPurge = ep
	return saveServerConfig(*c)
}

// UpdateLoggingConfig stages logging settings. The existing slog
// handlers keep writing to the old file/level until reload —
// rebuilding the logging tree mid-run is fiddly and not worth the
// complexity given reload exists.
func UpdateLoggingConfig(lg cfgType.LogConfig) error {
	ConfigMu.Lock()
	defer ConfigMu.Unlock()
	c := GetConfig()
	if c == nil {
		return fmt.Errorf("config not loaded")
	}
	c.Logging = lg
	return saveServerConfig(*c)
}

// UpdateAuthConfig stages auth settings (required flag, relay_url,
// relay_url_match mode). The validation that consults these reads
// from GetConfig().Auth on each AUTH event, so the in-memory swap
// makes new sessions see the new policy without restart. Existing
// authenticated WS connections retain their session, which matches
// operator intent (don't kick logged-in users for a policy tweak).
//
// Hard validation: when Required is true, RelayURL must be set —
// the NIP-42 challenge's `relay` tag is what clients echo back, and
// an empty URL means every signed AUTH event would be rejected. We
// reject the write here rather than wait for the post-reload AUTH
// flood that would lock every client out of a "public" relay.
func UpdateAuthConfig(au cfgType.AuthConfig) error {
	au.RelayURL = strings.TrimSpace(au.RelayURL)
	if au.Required && au.RelayURL == "" {
		return fmt.Errorf("relay_url must be set when AUTH is required")
	}
	ConfigMu.Lock()
	defer ConfigMu.Unlock()
	c := GetConfig()
	if c == nil {
		return fmt.Errorf("config not loaded")
	}
	c.Auth = au
	return saveServerConfig(*c)
}

// UpdateBackupRelayConfig stages the backup-relay forwarding
// settings. The backup-relay goroutine reads these at startup; a
// reload reinitializes it.
//
// Hard validation: when Enabled is true, URLs must be non-empty
// and every entry must be a WebSocket URL (ws:// or wss://).
// SendToBackupRelay does a websocket.Dial per URL and will log +
// return an error every event if any URL is malformed; we reject
// the write up-front so the operator finds out at save time, not
// in a flood of relay logs.
func UpdateBackupRelayConfig(br cfgType.BackupRelayConfig) error {
	cleaned := br.URLs[:0]
	for _, u := range br.URLs {
		u = strings.TrimSpace(u)
		if u == "" {
			continue
		}
		if !strings.HasPrefix(u, "ws://") && !strings.HasPrefix(u, "wss://") {
			return fmt.Errorf("each url must start with ws:// or wss:// (got %q)", u)
		}
		cleaned = append(cleaned, u)
	}
	br.URLs = cleaned
	if br.Enabled && len(br.URLs) == 0 {
		return fmt.Errorf("at least one url must be set when backup relay is enabled")
	}
	ConfigMu.Lock()
	defer ConfigMu.Unlock()
	c := GetConfig()
	if c == nil {
		return fmt.Errorf("config not loaded")
	}
	c.BackupRelay = br
	return saveServerConfig(*c)
}

// UpdateClientConfig stages the built-in Nostr client's connection settings +
// the client-tag policy (#80/#99). index_relays must be ws/wss; a blank
// client-tag name is filled with "grain" so it doesn't read as "unconfigured"
// (which the loader treats as default-on).
func UpdateClientConfig(cc cfgType.ClientConfig) error {
	cleaned := cc.IndexRelays[:0]
	for _, u := range cc.IndexRelays {
		u = strings.TrimSpace(u)
		if u == "" {
			continue
		}
		if !strings.HasPrefix(u, "ws://") && !strings.HasPrefix(u, "wss://") {
			return fmt.Errorf("each index relay must start with ws:// or wss:// (got %q)", u)
		}
		cleaned = append(cleaned, u)
	}
	cc.IndexRelays = cleaned
	if cc.ClientTag.Name == "" {
		cc.ClientTag.Name = "grain"
	}
	ConfigMu.Lock()
	defer ConfigMu.Unlock()
	c := GetConfig()
	if c == nil {
		return fmt.Errorf("config not loaded")
	}
	c.Client = cc
	return saveServerConfig(*c)
}

// UpdateResourceLimits stages CPU/memory caps. The runtime/debug
// hooks (GOMAXPROCS, soft memory limit) are applied at startup;
// reload reapplies them.
func UpdateResourceLimits(rl cfgType.ResourceLimits) error {
	ConfigMu.Lock()
	defer ConfigMu.Unlock()
	c := GetConfig()
	if c == nil {
		return fmt.Errorf("config not loaded")
	}
	c.ResourceLimits = rl
	return saveServerConfig(*c)
}

// UpdateEventTimeConstraints stages the min/max created_at window.
// The validator reads from GetConfig() per event, so this is
// effectively live.
//
// Rejects relative-time strings that won't parse. The validator
// silently falls back to a default when its time.ParseDuration call
// fails, so a typo like "now-5moo" would otherwise "save" but
// quietly behave as if unset — surprising for the operator. We
// validate here so the form shows the error before the bad value
// hits disk.
func UpdateEventTimeConstraints(etc cfgType.EventTimeConstraints) error {
	if err := validateRelativeTimeString(etc.MinCreatedAtString, "min_created_at_string"); err != nil {
		return err
	}
	if err := validateRelativeTimeString(etc.MaxCreatedAtString, "max_created_at_string"); err != nil {
		return err
	}
	ConfigMu.Lock()
	defer ConfigMu.Unlock()
	c := GetConfig()
	if c == nil {
		return fmt.Errorf("config not loaded")
	}
	c.EventTimeConstraints = etc
	return saveServerConfig(*c)
}

// validateRelativeTimeString returns an error if s is non-empty
// and not parseable by the validator. Empty is allowed (falls back
// to the numeric field or default). Non-empty must start with
// "now" and have a valid Go duration suffix (e.g. "now-5m",
// "now+30s"); anything else, the validator would silently ignore.
func validateRelativeTimeString(s, fieldName string) error {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	if !strings.HasPrefix(s, "now") {
		return fmt.Errorf("%s must be empty or start with \"now\" (got %q)", fieldName, s)
	}
	offset := strings.TrimPrefix(s, "now")
	if offset == "" {
		return nil // "now" alone is valid: zero offset
	}
	if _, err := time.ParseDuration(offset); err != nil {
		return fmt.Errorf("%s: invalid duration %q: %w", fieldName, offset, err)
	}
	return nil
}

// UpdateServerConfig stages the HTTP server block (timeouts,
// connection caps, max subscriptions). Timeouts on the running
// http.Server can't be changed in place; reload picks up new
// values.
func UpdateServerConfig(srv cfgType.ServerSettings) error {
	// Port must look like ":8181" or "host:8181". Catching this
	// at save time spares operators a confusing restart loop —
	// http.Server's ListenAndServe rejects bad addrs at startup,
	// and once that happens the relay won't come back without a
	// hand-edit to config.yml.
	srv.Port = strings.TrimSpace(srv.Port)
	if srv.Port == "" {
		return fmt.Errorf("port must be set (e.g. \":8181\")")
	}
	if err := ValidateListenAddr(srv.Port); err != nil {
		return fmt.Errorf("port: %w", err)
	}
	ConfigMu.Lock()
	defer ConfigMu.Unlock()
	c := GetConfig()
	if c == nil {
		return fmt.Errorf("config not loaded")
	}
	// trusted_proxies travels with the form: null means the default
	// ranges, [] means trust no proxy. A zero max_filters_per_req keeps
	// the current value.
	if _, perr := utils.ParseTrustedProxies(srv.TrustedProxies); perr != nil {
		return fmt.Errorf("trusted_proxies: %w", perr)
	}
	if srv.MaxFiltersPerReq == 0 {
		srv.MaxFiltersPerReq = c.Server.MaxFiltersPerReq
	}
	c.Server = srv
	return saveServerConfig(*c)
}

// AtomicWriteFile writes data to a temp file in the same directory
// as `path` and then renames it into place. Atomic on POSIX and
// Windows when the target is a regular file on a writable
// filesystem.
//
// Bind-mount fallback: when `path` is bind-mounted as an individual
// file (Docker, podman, Kubernetes ConfigMap projections), the host
// kernel refuses `rename` over it with EBUSY because the mount
// holds the inode. The pragmatic fallback is "if rename fails for
// any reason, try a truncating in-place write instead" — loses
// atomicity in those environments but admin writes still land.
//
// Exported so server/utils can install it as the relay-metadata
// write hook (see startup.go) without an import cycle.
func AtomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-"+filepath.Base(path)+"-")
	if err != nil {
		return fmt.Errorf("create tmp: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("write tmp: %w", err)
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("chmod tmp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return fmt.Errorf("close tmp: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		cleanup()
		// Bind-mount fallback. Write in place so the file
		// actually gets updated; non-atomic, but correct.
		if writeErr := os.WriteFile(path, data, perm); writeErr != nil {
			return fmt.Errorf("rename tmp into place: %v; in-place fallback also failed: %v", err, writeErr)
		}
		return nil
	}
	return nil
}

// UpdateUserSyncConfig stages user_sync. The syncer reads it at start,
// so it applies on the next reload.
func UpdateUserSyncConfig(us cfgType.UserSyncConfig) error {
	if us.PublicUsers == "" {
		us.PublicUsers = cfgType.UserSyncPublicNIP05
	}
	if err := ValidateUserSync(us); err != nil {
		return err
	}
	ConfigMu.Lock()
	defer ConfigMu.Unlock()
	c := GetConfig()
	if c == nil {
		return fmt.Errorf("config not loaded")
	}
	c.UserSync = us
	return saveServerConfig(*c)
}

// UpdateMetricsConfig stages the metrics block. The /metrics listener
// starts, moves or stops on the next reload.
func UpdateMetricsConfig(m cfgType.MetricsConfig) error {
	m.Listen = strings.TrimSpace(m.Listen)
	if m.Listen == "" {
		m.Listen = cfgType.DefaultMetricsListen
	}
	if err := ValidateListenAddr(m.Listen); err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	ConfigMu.Lock()
	defer ConfigMu.Unlock()
	c := GetConfig()
	if c == nil {
		return fmt.Errorf("config not loaded")
	}
	c.Metrics = m
	return saveServerConfig(*c)
}

// UpdateDatabaseConfig stages the database block. nostrdb opens with it,
// so every field applies on the next reload, and fulltext_kinds only
// affects events stored from then on. A path change points the relay at
// a different (possibly empty) database; nothing is moved.
func UpdateDatabaseConfig(db cfgType.DatabaseConfig) error {
	db.Path = strings.TrimSpace(db.Path)
	if db.Path == "" {
		return fmt.Errorf("path must be set (e.g. \"data\")")
	}
	if db.MapSizeMB < 64 {
		return fmt.Errorf("map_size_mb must be at least 64, got %d", db.MapSizeMB)
	}
	for _, k := range db.FulltextKinds {
		if k < 0 || k > 65535 {
			return fmt.Errorf("fulltext_kinds: %d is not a kind", k)
		}
	}
	if len(db.FulltextKinds) > 64 {
		return fmt.Errorf("fulltext_kinds lists %d kinds; at most 64", len(db.FulltextKinds))
	}
	ConfigMu.Lock()
	defer ConfigMu.Unlock()
	c := GetConfig()
	if c == nil {
		return fmt.Errorf("config not loaded")
	}
	c.Database = db
	return saveServerConfig(*c)
}
