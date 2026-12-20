package utils

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/0ceanslim/grain/server/branding"
	"github.com/0ceanslim/grain/server/utils/log"
)

// LimitationProvider is set by higher-level packages (server startup) to
// overlay the config-derived NIP-11 limitation fields onto the served
// document — without introducing an import cycle into config. It mutates the
// passed limitation in place, overriding only the fields backed by live config
// (message/content/subscription/limit caps, auth_required, restricted_writes)
// and leaving anything not config-derived (e.g. created_at bounds set in
// relay_metadata.json) untouched.
var LimitationProvider func(*RelayLimitation)

// PublicBaseProvider, set by server startup, returns the relay's public web
// origin for a request ("https://relay.example"). The NIP-11 handler uses it
// to make a relay-relative icon / banner (grain's own stored copies, kept as
// "/branding/<file>") absolute, since clients load them from another origin.
// Nil: relative values are served as they are.
var PublicBaseProvider func(*http.Request) string

type RelayMetadata struct {
	Name           string          `json:"name"`
	Description    string          `json:"description"`
	Banner         string          `json:"banner"`
	Icon           string          `json:"icon"`
	Pubkey         string          `json:"pubkey"`
	Contact        string          `json:"contact"`
	SupportedNIPs  []int           `json:"supported_nips"`
	Software       string          `json:"software"`
	Version        string          `json:"version"`
	PrivacyPolicy  string          `json:"privacy_policy"`
	TermsOfService string          `json:"terms_of_service"`
	Limitation     RelayLimitation `json:"limitation"`
	RelayCountries []string        `json:"relay_countries"`
	LanguageTags   []string        `json:"language_tags"`
	Tags           []string        `json:"tags"`
	PostingPolicy  string          `json:"posting_policy"`
	// Logo is grain's own header image for its web pages (e.g. a wordmark),
	// set via the grain_changerelaylogo NIP-86 method. Not a NIP-11 field:
	// it lives in relay_metadata.json beside the identity fields the /admin
	// form edits, but RelayInfoHandler never emits it.
	Logo string `json:"logo,omitempty"`
	// LogoLight is the optional Logo variant for light themes (set via
	// grain_changerelaylogolight). Same rules: grain web pages only, never
	// in the NIP-11 document.
	LogoLight string `json:"logo_light,omitempty"`
}

// RelayLimitation is the NIP-11 limitation block. As of the config-derived
// rework it is computed at serve time from live config (via LimitationProvider)
// rather than served from relay_metadata.json — so the doc always advertises
// what the relay actually enforces. The numeric caps use omitempty so an unset
// (0) value is dropped rather than advertised as a misleading "0".
type RelayLimitation struct {
	MaxMessageLength    int    `json:"max_message_length,omitempty"`
	MaxContentLength    int    `json:"max_content_length,omitempty"`
	MaxSubscriptions    int    `json:"max_subscriptions,omitempty"`
	MaxLimit            int    `json:"max_limit,omitempty"`
	AuthRequired        bool   `json:"auth_required"`
	PaymentRequired     bool   `json:"payment_required"`
	RestrictedWrites    bool   `json:"restricted_writes"`
	CreatedAtLowerLimit *int64 `json:"created_at_lower_limit,omitempty"`
	CreatedAtUpperLimit *int64 `json:"created_at_upper_limit,omitempty"`
}

var relayMetadata RelayMetadata

// metadataMu guards the in-memory relayMetadata struct. Readers take an
// RLock; the full-struct reload in LoadRelayMetadata and the in-memory
// owner override take a write lock. NIP-86 changerelay* writes reload the
// struct concurrently with page renders (the header/title branding reader)
// and NIP-11 reads that copy it out, so the shared global needs a guard.
// Distinct from ownerClaimMu, which serializes the first-run claim's
// check-then-write: the two are always taken ownerClaimMu -> metadataMu,
// never the reverse, so they cannot deadlock.
var metadataMu sync.RWMutex

// Version is set at startup from the main package's build-time ldflags
// (via server.SetVersionInfo -> utils.SetVersion). When non-empty, it
// overrides whatever `version` field is in relay_metadata.json so the
// NIP-11 info document always reflects the running binary.
var buildVersion string

// SetVersion records the build-time version string. Called from
// server.SetVersionInfo during startup; kept in this leaf package to
// avoid a server -> server/utils import cycle.
func SetVersion(v string) {
	buildVersion = v
}

// SupportedNIPs are the NIPs this relay implements on the relay side. The
// NIP-11 document always advertises this list, whatever relay_metadata.json
// says: client-side NIPs (reactions, bech32 ids, signers) need nothing from
// a relay, and claiming them misleads clients and relay monitors.
var SupportedNIPs = []int{1, 9, 11, 40, 42, 45, 50, 70, 77, 86}

func LoadRelayMetadataJSON() error {
	return LoadRelayMetadata("relay_metadata.json")
}

// GetRelayOwnerPubkey returns the relay owner's hex pubkey from
// relay_metadata.json. This is the pubkey allowed to authenticate
// against admin/management HTTP endpoints via NIP-98.
//
// Note: returns the GRAIN_OWNER_PUBKEY owner when one is set, else the
// raw on-disk value, which may be the all-zeros sentinel from the
// example metadata. Use IsRelayUnowned() when
// you want to know whether ownership has been claimed.
func GetRelayOwnerPubkey() string {
	if owner := envOwner(); owner != "" {
		return owner
	}
	metadataMu.RLock()
	defer metadataMu.RUnlock()
	return relayMetadata.Pubkey
}

// GetRelayMetadataCopy returns a value copy of the parsed
// relay_metadata.json so callers can read fields (name, description,
// icon, contact, …) without sharing internal state. The admin
// dashboard's ops section uses this to pre-fill the relay-identity
// edit form; tests use it to assert post-update state.
func GetRelayMetadataCopy() RelayMetadata {
	metadataMu.RLock()
	defer metadataMu.RUnlock()
	return relayMetadata
}

// allZerosPubkey is the sentinel the example relay_metadata.json
// ships with — a 32-byte all-zeros key, which isn't a valid secp256k1
// point and can never be signed against, making it a safe "no owner"
// marker that's also valid JSON-schema-wise for the pubkey field.
const allZerosPubkey = "0000000000000000000000000000000000000000000000000000000000000000"

// IsRelayUnowned reports whether the relay has no owner claimed yet.
// True when the pubkey field is empty OR set to the all-zeros sentinel
// the example ships with. Used by /setup and /admin gates so a fresh
// deployment routes operators to /setup regardless of which form the
// example used.
func IsRelayUnowned() bool {
	return isRelayUnownedLocked()
}

// isRelayUnownedLocked is the same predicate without taking
// ownerClaimMu. SetRelayOwner already holds that mutex and would
// deadlock if it re-entered through the exported helper. It still takes
// the metadataMu RLock to read the pubkey (a different lock), which is
// safe: the only caller holding ownerClaimMu takes them in the
// ownerClaimMu -> metadataMu order the write paths use.
func isRelayUnownedLocked() bool {
	p := GetRelayOwnerPubkey()
	return p == "" || p == allZerosPubkey
}

// RelayMetadataWritePath is the on-disk path for the relay metadata
// JSON. Settable via SetRelayMetadataWritePath at startup so writes
// land in the same file the loader picked up (the loader currently
// hard-codes "relay_metadata.json" too, but funneling through a
// shared variable keeps the read and write halves in sync if we
// ever move it).
var relayMetadataWritePath = "relay_metadata.json"

// SetRelayMetadataWritePath records the resolved absolute path of
// the metadata file. Called from startup once the data dir is
// known. UpdateRelayMetadata uses this path so the watcher
// suppression key matches what fsnotify monitors.
func SetRelayMetadataWritePath(p string) { relayMetadataWritePath = p }

// ownerClaimMu serializes the first-run owner-claim path so two
// concurrent /setup POSTs can't both succeed. The mutex covers the
// (peek empty, write disk, reload in-memory) sequence; once an owner
// is set, subsequent SetRelayOwner calls return ErrOwnerAlreadySet
// under this same lock so the check + write is single-winner.
var ownerClaimMu sync.Mutex

// ownerOverride holds the GRAIN_OWNER_PUBKEY owner set by
// OverrideRelayOwnerInMemory. LoadRelayMetadata re-applies it over the
// on-disk pubkey, and the owner getters read it first, so a metadata
// reload never leaves the env-declared owner unset, even briefly.
var ownerOverride atomic.Pointer[string]

// envOwner returns the GRAIN_OWNER_PUBKEY owner, or "" when none is set.
func envOwner() string {
	if owner := ownerOverride.Load(); owner != nil {
		return *owner
	}
	return ""
}

// metadataWriteMu serializes every read-modify-write of relay_metadata.json
// (the changerelay* field writes, UpdateRelayMetadata, the owner claim, and
// grain's branding-image stores), so two writers cannot
// each read the old file and drop the other's change. Lock order:
// ownerClaimMu -> metadataWriteMu -> metadataMu.
var metadataWriteMu sync.Mutex

// ErrOwnerAlreadySet is returned by SetRelayOwner when the on-disk
// metadata already names an owner. Callers (the /setup POST handler)
// translate this to a 409 so the page can show the "already claimed"
// state without conflating it with a real write failure.
var ErrOwnerAlreadySet = errors.New("relay owner is already set")

// SetRelayOwner persists the relay owner pubkey to relay_metadata.json
// and reloads the in-memory copy. Intended for one-time first-run
// provisioning from the /setup flow; runtime owner rotation would go
// through a future NIP-86 method, not this path.
//
// Accepts lowercased hex only — callers (the /setup handler) normalize
// first. Returns ErrOwnerAlreadySet without writing if the on-disk
// owner is non-empty, so the first POST through this function wins
// and the second sees a clean "already claimed" signal.
//
// Same atomic-write + watcher-suppression pipeline UpdateRelayMetadata
// uses, plus the package-level ownerClaimMu guarding the
// check+write atomicity.
func SetRelayOwner(pubkey string) error {
	ownerClaimMu.Lock()
	defer ownerClaimMu.Unlock()

	// Re-check against in-memory state under the lock so a parallel
	// caller that already wrote can't slip through here. We trust
	// the in-memory copy because LoadRelayMetadata at the end of the
	// previous successful call updates it before releasing the lock.
	if !isRelayUnownedLocked() {
		return ErrOwnerAlreadySet
	}
	metadataWriteMu.Lock()
	defer metadataWriteMu.Unlock()

	raw, err := os.ReadFile(relayMetadataWritePath)
	if err != nil {
		return fmt.Errorf("read relay metadata: %w", err)
	}
	var patched map[string]any
	if err := json.Unmarshal(raw, &patched); err != nil {
		return fmt.Errorf("parse relay metadata: %w", err)
	}
	patched["pubkey"] = pubkey

	out, err := json.MarshalIndent(patched, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal relay metadata: %w", err)
	}
	if err := suppressAndWrite(relayMetadataWritePath, out, 0644); err != nil {
		return err
	}
	if err := LoadRelayMetadata(relayMetadataWritePath); err != nil {
		// Disk has the new owner; in-memory hasn't reloaded. That's
		// recoverable (next NIP-11 read or process restart picks it
		// up) but surface the error so the handler can surface it
		// too — operator should investigate before treating the
		// claim as fully complete.
		return fmt.Errorf("relay owner written but reload failed: %w", err)
	}
	return nil
}

// OverrideRelayOwnerInMemory sets relayMetadata.Pubkey without
// touching disk. Used by the env-var bootstrap path
// (GRAIN_OWNER_PUBKEY) so the override is re-applied on every
// startup and the on-disk file stays clean — operators who unset
// the env var don't silently inherit a stale baked-in owner.
//
// Accepts lowercased hex only; the env-var parser normalizes first.
// Holds ownerClaimMu so a /setup POST racing startup can't write a
// claim that gets overwritten in memory a moment later.
//
// The override is remembered (ownerOverride) and re-applied by every
// LoadRelayMetadata, so it survives the in-memory reload that each
// NIP-86 changerelay* write does. Without that, the first metadata
// write reloads the on-disk (empty) pubkey and locks the env-declared
// owner out of every admin call until a restart.
func OverrideRelayOwnerInMemory(pubkey string) {
	ownerClaimMu.Lock()
	defer ownerClaimMu.Unlock()
	ownerOverride.Store(&pubkey)
	metadataMu.Lock()
	relayMetadata.Pubkey = pubkey
	metadataMu.Unlock()
}

// SetRelayMetadataField writes a single top-level field to
// relay_metadata.json and reloads the in-memory copy. Used by the
// generic NIP-86 changerelay* handlers — same atomic write +
// watcher suppression pipeline as UpdateRelayMetadata but without
// the per-field pointer-arg ceremony, so new metadata fields
// (contact, posting_policy, etc.) can be added by extending the
// handler's allow-list rather than the function signature.
//
// The field name is the JSON key as it lives on disk. Caller is
// responsible for validation (empty / URL / etc.) — this helper
// just persists.
func SetRelayMetadataField(field, value string) error {
	metadataWriteMu.Lock()
	defer metadataWriteMu.Unlock()
	raw, err := os.ReadFile(relayMetadataWritePath)
	if err != nil {
		return fmt.Errorf("read relay metadata: %w", err)
	}
	var patched map[string]any
	if err := json.Unmarshal(raw, &patched); err != nil {
		return fmt.Errorf("parse relay metadata: %w", err)
	}
	patched[field] = value

	out, err := json.MarshalIndent(patched, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal relay metadata: %w", err)
	}
	if err := suppressAndWrite(relayMetadataWritePath, out, 0644); err != nil {
		return err
	}
	if err := LoadRelayMetadata(relayMetadataWritePath); err != nil {
		log.Util().Warn("Failed to reload relay metadata after field write",
			"field", field, "error", err)
	}
	return nil
}

// SetRelayMetadataArrayField writes a single top-level array field to
// relay_metadata.json and reloads the in-memory copy. The multi-value sibling
// of SetRelayMetadataField, used by the NIP-86 changerelay{languagetags,
// countries,tags} handlers so operators can edit relay_countries /
// language_tags / tags from the admin dashboard. A nil/empty slice clears the
// field. Same atomic-write + watcher-suppression pipeline; caller validates.
func SetRelayMetadataArrayField(field string, values []string) error {
	metadataWriteMu.Lock()
	defer metadataWriteMu.Unlock()
	raw, err := os.ReadFile(relayMetadataWritePath)
	if err != nil {
		return fmt.Errorf("read relay metadata: %w", err)
	}
	var patched map[string]any
	if err := json.Unmarshal(raw, &patched); err != nil {
		return fmt.Errorf("parse relay metadata: %w", err)
	}
	if len(values) == 0 {
		patched[field] = []string{}
	} else {
		patched[field] = values
	}

	out, err := json.MarshalIndent(patched, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal relay metadata: %w", err)
	}
	if err := suppressAndWrite(relayMetadataWritePath, out, 0644); err != nil {
		return err
	}
	if err := LoadRelayMetadata(relayMetadataWritePath); err != nil {
		log.Util().Warn("Failed to reload relay metadata after array-field write",
			"field", field, "error", err)
	}
	return nil
}

// UpdateRelayMetadata applies non-nil patches to relay_metadata.json
// and reloads the in-memory copy so NIP-11 responses + the owner
// check see the new values immediately.
//
// JSON is read into a map[string]any rather than the typed
// RelayMetadata struct so unknown fields (custom NIP-11 extensions
// an operator may have added) round-trip cleanly. Marshaling
// through the typed struct would silently drop them.
//
// Used by NIP-86 changerelayname / changerelaydescription /
// changerelayicon — each passes exactly one non-nil patch. Pointer
// args so the dispatcher can express "don't touch this field" by
// passing nil.
//
// Atomic write + watcher suppression are handled here so callers don't
// have to remember. The in-memory reload at the end goes through
// LoadRelayMetadata, which swaps relayMetadata under metadataMu, so
// readers never observe a torn struct. The read-modify-write of the
// on-disk file is serialized with every other metadata write by
// metadataWriteMu.
func UpdateRelayMetadata(name, description, icon, banner *string) error {
	metadataWriteMu.Lock()
	defer metadataWriteMu.Unlock()
	raw, err := os.ReadFile(relayMetadataWritePath)
	if err != nil {
		return fmt.Errorf("read relay metadata: %w", err)
	}
	var patched map[string]any
	if err := json.Unmarshal(raw, &patched); err != nil {
		return fmt.Errorf("parse relay metadata: %w", err)
	}
	if name != nil {
		patched["name"] = *name
	}
	if description != nil {
		patched["description"] = *description
	}
	if icon != nil {
		patched["icon"] = *icon
	}
	if banner != nil {
		patched["banner"] = *banner
	}

	out, err := json.MarshalIndent(patched, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal relay metadata: %w", err)
	}

	if err := suppressAndWrite(relayMetadataWritePath, out, 0644); err != nil {
		return err
	}

	// Reload the in-memory struct so the next NIP-11 response, owner
	// check, etc. reflect the change.
	if err := LoadRelayMetadata(relayMetadataWritePath); err != nil {
		log.Util().Warn("Failed to reload relay metadata after write", "error", err)
		// Don't fail the whole call — the file is written; subsequent
		// reads will pick up the new state eventually.
	}
	return nil
}

// WatcherSuppressor and FileWriter live in the config package; rather
// than importing it (cyclic risk via the metadata loader's reverse
// deps) the suppress + write step is funneled through a small
// package-level hook the startup code wires up. config.WatchConfigFile
// uses config.SuppressWatcherFor and config.atomicWriteFile; we
// duplicate the tiny atomic write helper here to keep server/utils
// independent.
type adminWriter func(path string, data []byte, perm os.FileMode) error
type watcherSuppressor func(path string)

var (
	writeImpl    adminWriter       = defaultAtomicWriteFile
	suppressImpl watcherSuppressor = func(string) {}
)

// SetAdminWriteHooks lets server startup wire the write + suppression
// implementations from the config package, avoiding an import cycle
// while still keeping a single source of truth for the watcher key.
func SetAdminWriteHooks(write adminWriter, suppress watcherSuppressor) {
	if write != nil {
		writeImpl = write
	}
	if suppress != nil {
		suppressImpl = suppress
	}
}

func suppressAndWrite(path string, data []byte, perm os.FileMode) error {
	suppressImpl(path)
	return writeImpl(path, data, perm)
}

// defaultAtomicWriteFile mirrors config.atomicWriteFile for the case
// where SetAdminWriteHooks hasn't been called (tests, anything that
// uses the metadata loader standalone). Same tmp+rename pattern.
func defaultAtomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-"+filepath.Base(path)+"-")
	if err != nil {
		return fmt.Errorf("create tmp: %w", err)
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return fmt.Errorf("write tmp: %w", err)
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return fmt.Errorf("chmod tmp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("close tmp: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("rename: %w", err)
	}
	return nil
}

func LoadRelayMetadata(filename string) error {
	log.Util().Info("Loading relay metadata", "file", filename)

	data, err := os.ReadFile(filename)
	if err != nil {
		log.Util().Error("Failed to read relay metadata file",
			"file", filename,
			"error", err)
		return err
	}

	// Unmarshal into a local first, then swap under the write lock, so a
	// concurrent reader (NIP-11 serve, admin pre-fill, header branding)
	// never sees a half-populated struct mid-decode.
	var parsed RelayMetadata
	err = json.Unmarshal(data, &parsed)
	if err != nil {
		log.Util().Error("Failed to parse relay metadata JSON",
			"file", filename,
			"error", err)
		return err
	}

	if owner := envOwner(); owner != "" {
		parsed.Pubkey = owner
	}
	metadataMu.Lock()
	relayMetadata = parsed
	metadataMu.Unlock()

	log.Util().Info("Relay metadata loaded successfully",
		"relay_name", parsed.Name,
		"version", parsed.Version,
		"nips_count", len(parsed.SupportedNIPs))

	// Log supported NIPs for debugging
	if len(parsed.SupportedNIPs) > 0 {
		log.Util().Debug("Supported NIPs", "nips", parsed.SupportedNIPs)
	}

	return nil
}

func RelayInfoHandler(w http.ResponseWriter, r *http.Request) {
	clientIP := GetClientIP(r)

	if r.Header.Get("Accept") != "application/nostr+json" {
		log.Util().Warn("Invalid Accept header for relay info request",
			"client_ip", clientIP,
			"accept", r.Header.Get("Accept"),
			"path", r.URL.Path)
		http.Error(w, "Unsupported Media Type", http.StatusUnsupportedMediaType)
		return
	}

	log.Util().Debug("Serving relay info",
		"client_ip", clientIP,
		"user_agent", r.UserAgent())

	w.Header().Set("Content-Type", "application/nostr+json")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
	w.Header().Set("Access-Control-Allow-Methods", "GET")
	// The relay root ("/") serves both this NIP-11 document and the HTML
	// app shell, distinguished only by Accept. Vary: Accept stops a shared
	// cache from returning one representation for the other. no-cache keeps
	// the dynamic fields (owner pubkey for the claim banner, auth_required)
	// fresh so the dashboard never reads a stale "unowned" document.
	w.Header().Set("Vary", "Accept")
	w.Header().Set("Cache-Control", "no-cache")

	// Override the version field with the build-time version so the NIP-11
	// info document always matches the running binary, regardless of what
	// the on-disk relay_metadata.json says.
	response := GetRelayMetadataCopy()
	if buildVersion != "" {
		response.Version = buildVersion
	}
	response.SupportedNIPs = append([]int(nil), SupportedNIPs...)

	// Overlay the config-derived limitation fields so the doc reflects what
	// the relay actually enforces, not the (often stale/zero) values on disk.
	if LimitationProvider != nil {
		LimitationProvider(&response.Limitation)
	}
	// logo / logo_light are grain's web-page settings, not NIP-11: keep
	// them off the wire.
	response.Logo = ""
	response.LogoLight = ""
	// A relay-relative icon / banner is made absolute for clients.
	if PublicBaseProvider != nil {
		base := strings.TrimRight(PublicBaseProvider(r), "/")
		response.Icon = branding.Absolute(response.Icon, base)
		response.Banner = branding.Absolute(response.Banner, base)
	}

	err := json.NewEncoder(w).Encode(response)
	if err != nil {
		log.Util().Error("Failed to encode relay metadata",
			"client_ip", clientIP,
			"error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	log.Util().Info("Relay info served successfully",
		"client_ip", clientIP,
		"relay_name", response.Name,
		"version", response.Version)
}
