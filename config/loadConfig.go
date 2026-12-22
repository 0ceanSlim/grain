package config

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	cfgType "github.com/0ceanslim/grain/config/types"
	"github.com/0ceanslim/grain/server/utils/log"

	"gopkg.in/yaml.v3"
)

var (
	cfg           atomic.Pointer[cfgType.ServerConfig] // read while a restart swaps it
	whitelistCfg  *cfgType.WhitelistConfig
	blacklistCfg  *cfgType.BlacklistConfig
	once          sync.Once
	whitelistOnce sync.Once
	blacklistOnce sync.Once
	mu            sync.Mutex
	dataDir       string
)

// SetDataDir sets the resolved data directory path for the application.
func SetDataDir(dir string) { dataDir = dir }

// GetDataDir returns the resolved data directory path.
func GetDataDir() string { return dataDir }

// ConfigPath returns the full path for a file within the data directory.
func ConfigPath(filename string) string {
	return filepath.Join(dataDir, filename)
}

// GetConfig returns the server configuration.
func GetConfig() *cfgType.ServerConfig {
	return cfg.Load()
}

// GetWhitelistConfig returns the whitelist configuration.
func GetWhitelistConfig() *cfgType.WhitelistConfig {
	return whitelistCfg
}

// GetBlacklistConfig returns the blacklist configuration.
func GetBlacklistConfig() *cfgType.BlacklistConfig {
	return blacklistCfg
}

// SetConfigForTesting injects a server configuration without going
// through the YAML loader. Reserved for tests that need to exercise
// behavior gated on specific config values (e.g. auth.relay_url_match
// in the NIP-98 path) without writing a fixture file. Production code
// should never call this — there is no mutex held across the swap,
// so concurrent readers may observe the new value at any moment.
func SetConfigForTesting(c *cfgType.ServerConfig) { cfg.Store(c) }

// ResetConfig clears the existing server configuration.
func ResetConfig() {
	mu.Lock()
	defer mu.Unlock()
	log.Config().Debug("Resetting server configuration")
	cfg.Store(nil)
	once = sync.Once{}
}

// ResetWhitelistConfig clears the existing whitelist configuration.
func ResetWhitelistConfig() {
	mu.Lock()
	defer mu.Unlock()
	log.Config().Debug("Resetting whitelist configuration")
	whitelistCfg = nil
	whitelistOnce = sync.Once{}
}

// ResetBlacklistConfig clears the existing blacklist configuration.
func ResetBlacklistConfig() {
	mu.Lock()
	defer mu.Unlock()
	log.Config().Debug("Resetting blacklist configuration")
	blacklistCfg = nil
	blacklistOnce = sync.Once{}
}

// envOverride is one config value an environment variable replaced: the
// value config.yml holds and the one the environment put in its place.
type envOverride struct {
	Env, File, Value string
}

// envOverrides records the overrides applied at load, by config key, so
// admin saves write config.yml's own values back instead of the
// environment's, and the admin page can say which fields the environment
// controls.
var (
	envOverridesMu sync.Mutex
	envOverrides   = map[string]envOverride{}
)

// EnvOverrides returns the config keys set from the environment, mapped to
// the variable's name.
func EnvOverrides() map[string]string {
	envOverridesMu.Lock()
	defer envOverridesMu.Unlock()
	out := make(map[string]string, len(envOverrides))
	for k, o := range envOverrides {
		out[k] = o.Env
	}
	return out
}

// WithFileValues returns cfg as config.yml has it, for the admin forms:
// fields an environment variable overrides show the file's value.
func WithFileValues(cfg cfgType.ServerConfig) cfgType.ServerConfig { return withFileValues(cfg) }

// withFileValues returns cfg with every environment override that is still
// in place swapped back to config.yml's value, for writing to disk.
func withFileValues(cfg cfgType.ServerConfig) cfgType.ServerConfig {
	envOverridesMu.Lock()
	defer envOverridesMu.Unlock()
	restore := func(key string, field *string) {
		if o, ok := envOverrides[key]; ok && *field == o.Value {
			*field = o.File
		}
	}
	restore("database.path", &cfg.Database.Path)
	restore("server.port", &cfg.Server.Port)
	restore("logging.level", &cfg.Logging.Level)
	return cfg
}

// applyEnvironmentOverrides applies environment variable overrides to the config
func applyEnvironmentOverrides(config *cfgType.ServerConfig) {
	log.Config().Debug("Checking for environment variable overrides")
	envOverridesMu.Lock()
	defer envOverridesMu.Unlock()
	envOverrides = map[string]envOverride{}
	note := func(key, env, file, value string) {
		envOverrides[key] = envOverride{Env: env, File: file, Value: value}
	}

	// Database path override
	if dbPath := os.Getenv("NDB_PATH"); dbPath != "" {
		log.Config().Info("Overriding database path from environment variable",
			"original", config.Database.Path,
			"override", dbPath)
		note("database.path", "NDB_PATH", config.Database.Path, dbPath)
		config.Database.Path = dbPath
	}

	// Server port override
	if serverPort := os.Getenv("SERVER_PORT"); serverPort != "" {
		log.Config().Info("Overriding server port from environment variable",
			"original", config.Server.Port,
			"override", serverPort)
		note("server.port", "SERVER_PORT", config.Server.Port, ":"+serverPort)
		config.Server.Port = ":" + serverPort
	}

	// Log level override
	if logLevel := os.Getenv("LOG_LEVEL"); logLevel != "" {
		log.Config().Info("Overriding log level from environment variable",
			"original", config.Logging.Level,
			"override", logLevel)
		note("logging.level", "LOG_LEVEL", config.Logging.Level, logLevel)
		config.Logging.Level = logLevel
	}

	// Environment type override
	if grainEnv := os.Getenv("GRAIN_ENV"); grainEnv != "" {
		log.Config().Info("Environment set via GRAIN_ENV", "environment", grainEnv)
		// You can use this for environment-specific behavior if needed
	}
}

// Update your LoadConfig function to call this:
func LoadConfig(filename string) (*cfgType.ServerConfig, error) {
	data, err := os.ReadFile(filename)
	if err != nil {
		return nil, err
	}

	var config cfgType.ServerConfig
	err = yaml.Unmarshal(data, &config)
	if err != nil {
		return nil, err
	}

	// Auto-correct deprecated config shapes in memory so old configs keep
	// working without the operator hand-editing YAML. Saving any admin section
	// persists the corrected shape.
	normalizeLegacyConfig(&config)

	// Detect outdated config format (e.g., old mongodb section)
	if err := CheckAndMigrateConfig(filename); err != nil {
		fmt.Fprintf(os.Stderr, "WARNING: config migration check failed: %v\n", err)
	}

	// Validate config and apply defaults for missing fields
	warnings, validationErr := ValidateAndApplyDefaults(&config)
	if len(warnings) > 0 {
		fmt.Fprintln(os.Stderr, "Config validation — defaults applied:")
		for _, w := range warnings {
			fmt.Fprintf(os.Stderr, "  - %s\n", w)
		}
		fmt.Fprintln(os.Stderr, "")
	}
	if validationErr != nil {
		return nil, fmt.Errorf("config validation error: %w", validationErr)
	}

	// Apply environment variable overrides (after defaults, so env vars win)
	applyEnvironmentOverrides(&config)

	once.Do(func() {
		cfg.Store(&config)
		log.Config().Info("Server configuration loaded", "file", filename)
	})

	return cfg.Load(), nil
}

// normalizeLegacyConfig migrates deprecated config shapes on the in-memory
// struct so old configs keep working without the operator hand-editing YAML:
//   - backup_relay.url (the removed single-URL field) -> backup_relay.urls
//   - event_purge.purge_by_category "parameterized_replaceable" -> "addressable"
//     (the admin form + docs use "addressable"; the purger aliases both)
//
// It warns when it changes anything so the operator knows to re-save from /admin
// to persist the corrected shape to disk.
func normalizeLegacyConfig(c *cfgType.ServerConfig) {
	// Backup relay: fold the old single `url` into the `urls` list.
	if c.BackupRelay.URL != "" {
		if len(c.BackupRelay.URLs) == 0 {
			c.BackupRelay.URLs = []string{c.BackupRelay.URL}
		}
		c.BackupRelay.URL = ""
		log.Config().Warn("Migrated deprecated backup_relay.url into backup_relay.urls — open /admin and save the Backup Relay section to persist")
	}

	// Purge categories: canonicalize the addressable alias so the admin form
	// (which uses "addressable") mirrors the stored config.
	if m := c.EventPurge.PurgeByCategory; m != nil {
		if v, ok := m["parameterized_replaceable"]; ok {
			if _, has := m["addressable"]; !has {
				m["addressable"] = v
			}
			delete(m, "parameterized_replaceable")
			log.Config().Warn("Migrated event_purge.purge_by_category 'parameterized_replaceable' to 'addressable' — open /admin and save the Event Purge section to persist")
		}
	}
}

// LoadWhitelistConfig loads the whitelist configuration from whitelist.yml.
func LoadWhitelistConfig(filename string) (*cfgType.WhitelistConfig, error) {
	data, err := os.ReadFile(filename)
	if err != nil {
		return nil, err
	}

	var config cfgType.WhitelistConfig
	err = yaml.Unmarshal(data, &config)
	if err != nil {
		return nil, err
	}

	whitelistOnce.Do(func() {
		whitelistCfg = &config
		log.Config().Info("Whitelist configuration loaded", "file", filename)
	})

	return whitelistCfg, nil
}

// LoadBlacklistConfig loads the blacklist configuration from blacklist.yml.
func LoadBlacklistConfig(filename string) (*cfgType.BlacklistConfig, error) {
	data, err := os.ReadFile(filename)
	if err != nil {
		return nil, err
	}

	var config cfgType.BlacklistConfig
	err = yaml.Unmarshal(data, &config)
	if err != nil {
		return nil, err
	}

	blacklistOnce.Do(func() {
		blacklistCfg = &config
		log.Config().Info("Blacklist configuration loaded", "file", filename)
	})

	return blacklistCfg, nil
}
