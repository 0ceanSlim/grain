package config

// Who user sync covers on a relay whose whitelist is empty.
const (
	UserSyncPublicNIP05  = "nip05"  // authors who post here and have a valid NIP-05
	UserSyncPublicAnyone = "anyone" // every author who posts here
)

// UserSyncConfig pulls users' events from their outbox relays (the write
// relays in their kind 10002) with NIP-77, so the relay holds their history.
//
// Who is covered: with any pubkeys in the whitelist (direct, npub or domain),
// only those users. With an empty whitelist, authors who post here, gated by
// PublicUsers.
type UserSyncConfig struct {
	Enabled bool `yaml:"enabled" json:"enabled"`
	// PublicUsers applies when the whitelist is empty: "nip05" (default)
	// or "anyone".
	PublicUsers string `yaml:"public_users" json:"public_users"`
	// Push also sends a user's outbox relays the events of theirs this
	// relay has and those relays lack.
	Push bool `yaml:"push" json:"push"`
	// Kinds limits the sync to these kinds. Empty means every kind.
	Kinds []int `yaml:"kinds" json:"kinds"`
	// SinceDays limits the sync to the last N days. 0 means all history.
	SinceDays int `yaml:"since_days" json:"since_days"`
	// MaxEventsPerUser caps what one sync compares per user. A user with
	// more events than this can't be compared, only paged for new ones.
	MaxEventsPerUser int `yaml:"max_events_per_user" json:"max_events_per_user"`
	// IntervalHours is how often each user is synced again.
	IntervalHours int `yaml:"interval_hours" json:"interval_hours"`
}

// Defaults for zero values.
const (
	DefaultUserSyncMaxEvents     = 500000
	DefaultUserSyncIntervalHours = 6
)
