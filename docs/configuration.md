# GRAIN Configuration Guide

Comprehensive documentation for configuring your GRAIN relay server.

## Table of Contents

- [GRAIN Configuration Guide](#grain-configuration-guide)
  - [Table of Contents](#table-of-contents)
  - [Overview](#overview)
    - [File Hierarchy](#file-hierarchy)
  - [Configuration Files](#configuration-files)
    - [File Creation](#file-creation)
  - [Server Configuration (`config.yml`)](#server-configuration-configyml)
    - [Logging Configuration](#logging-configuration)
      - [Log Levels](#log-levels)
      - [Structured vs Pretty Logging](#structured-vs-pretty-logging)
      - [Component Suppression](#component-suppression)
    - [Database Configuration](#database-configuration)
    - [Client Configuration](#client-configuration)
      - [Default Relays](#default-relays)
      - [Connection Management](#connection-management)
      - [Connection Pool Settings](#connection-pool-settings)
      - [Client Behavior](#client-behavior)
      - [Offline Operation](#offline-operation)
      - [Hot Reload Support](#hot-reload-support)
    - [Server Settings](#server-settings)
      - [Timeout Configuration](#timeout-configuration)
      - [Subscription Management](#subscription-management)
    - [Resource Limits](#resource-limits)
      - [CPU Management](#cpu-management)
      - [Memory Management](#memory-management)
    - [Metrics](#metrics)
    - [Authentication (NIP-42)](#authentication-nip-42)
      - [Authentication Flow](#authentication-flow)
      - [Use Cases](#use-cases)
    - [Backup Relay](#backup-relay)
      - [Backup Strategy](#backup-strategy)
    - [User Sync](#user-sync)
    - [Event Purging](#event-purging)
      - [Purge Categories](#purge-categories)
    - [Event Time Constraints](#event-time-constraints)
      - [Time Validation Options](#time-validation-options)
      - [Time Format Examples](#time-format-examples)
    - [Rate Limiting](#rate-limiting)
      - [Rate Limiting Layers](#rate-limiting-layers)
      - [Category-Specific Rate Limits](#category-specific-rate-limits)
      - [Kind-Specific Rate Limits](#kind-specific-rate-limits)
    - [Size Limiting](#size-limiting)
      - [Size Limit Guidelines](#size-limit-guidelines)
  - [Whitelist Configuration (`whitelist.yml`)](#whitelist-configuration-whitelistyml)
    - [Pubkey Whitelist](#pubkey-whitelist)
      - [Whitelist Behavior](#whitelist-behavior)
    - [Kind Whitelist](#kind-whitelist)
      - [Common Kind Combinations](#common-kind-combinations)
    - [Domain Whitelist](#domain-whitelist)
      - [Domain Verification Process](#domain-verification-process)
      - [Domain Compatibility Requirements](#domain-compatibility-requirements)
      - [Domain Whitelist Use Cases](#domain-whitelist-use-cases)
  - [Blacklist Configuration (`blacklist.yml`)](#blacklist-configuration-blacklistyml)
    - [Content Filtering](#content-filtering)
      - [Ban Escalation System](#ban-escalation-system)
      - [Word Filtering Strategy](#word-filtering-strategy)
    - [Permanent Blacklist](#permanent-blacklist)
    - [Mute List Integration](#mute-list-integration)
      - [Mute List Process](#mute-list-process)
      - [Mute List Limitations](#mute-list-limitations)
      - [Mute List Benefits](#mute-list-benefits)
  - [Relay Metadata (`relay_metadata.json`)](#relay-metadata-relay_metadatajson)
  - [Configuration Validation](#configuration-validation)
    - [Validation Rules](#validation-rules)
    - [Error Handling](#error-handling)
  - [Performance Tuning](#performance-tuning)
    - [High-Traffic Relays](#high-traffic-relays)
    - [Low-Resource Deployments](#low-resource-deployments)
    - [Private/Curated Relays](#privatecurated-relays)
  - [Security Considerations](#security-considerations)
    - [Access Control](#access-control)
    - [Content Moderation](#content-moderation)
    - [Data Protection](#data-protection)
  - [Troubleshooting](#troubleshooting)
    - [Database Connection Issues](#database-connection-issues)
    - [Rate Limiting Too Strict](#rate-limiting-too-strict)
    - [Configuration Reload Failures](#configuration-reload-failures)

---

## Overview

GRAIN uses a multi-file configuration system that supports hot-reload. This allows you to adjust relay behavior without restarting the server, making it ideal for production deployments.

### File Hierarchy

```
grain/
├── config.yml              # Main server configuration
├── whitelist.yml           # User and content allowlists
├── blacklist.yml           # User and content blocklists
└── relay_metadata.json     # Public relay information (NIP-11)
```

---

## Configuration Files

### File Creation

GRAIN automatically creates default configuration files on first run:

- **config.yml** - Created from `docs/examples/config.example.yml`
- **whitelist.yml** - Created from `docs/examples/whitelist.example.yml`
- **blacklist.yml** - Created from `docs/examples/blacklist.example.yml`
- **relay_metadata.json** - Created from `docs/examples/relay_metadata.example.json`

These are created from the example configs in the docs which are embedded into the binary now, so if the configs don't exist and grain tries to run it will create the example configs that are missing using the embedded example configs from the docs directory.

### Editing From the Admin Page

The owner's `/admin` page edits every section of these files. A save writes the file. When it takes effect depends on the section:

- **Now:** whitelist, blacklist, auth and event time constraints. The relay reads them on every event.
- **Partly now:** rate limits apply to new connections and the purge's rules to its next run. Their schedules and existing connections wait for Apply.
- **On Apply:** everything else. Apply restarts the relay. Sections saved since the last start show as pending, and stay pending across a page reload.

Whitelist and blacklist saves send the lists as they were when the page loaded, so the relay merges your edits with anything added elsewhere since (another tab, a NIP-86 call, a hand edit) instead of replacing it.

`NDB_PATH`, `SERVER_PORT` and `LOG_LEVEL` override `database.path`, `server.port` and `logging.level`. The admin page shows the file's value with a note, and a save keeps the file's value rather than writing the environment's into it.

---

## Server Configuration (`config.yml`)

The primary configuration file containing all server-level settings.

### Logging Configuration

Controls log output, rotation, and component filtering.

```yaml
logging:
  level: "info" # Log level: debug, info, warn, error
  file: "debug" # Log file base name
  max_log_size_mb: 10 # Maximum log file size before rotation
  structure: false # true = JSON logs, false = pretty logs
  check_interval_min: 10 # Log size check frequency
  backup_count: 2 # Number of backup files to keep
  suppress_components: # Component log suppression (INFO/DEBUG only)
    - "util" # Utility operations
    - "db-query" # Database query operations
    - "db-store" # Event storage operations
    - "relay-client" # Relay client connections
    - "close-handler" # Subscription close operations
```

#### Log Levels

| Level   | Description              | Use Case                     |
| ------- | ------------------------ | ---------------------------- |
| `debug` | Verbose debugging info   | Development, troubleshooting |
| `info`  | General operational info | Production monitoring        |
| `warn`  | Warning conditions       | Issue detection              |
| `error` | Error conditions only    | Minimal logging              |

#### Structured vs Pretty Logging

**Structured Logging (`structure: true`)**

- Output: JSON format for machine parsing
- File: `debug.json` (the `file` base name plus `.json`)
- Benefits: Searchable, parseable by log aggregators
- Use case: Production environments with log analysis tools

**Pretty Logging (`structure: false`)**

- Output: Human-readable format
- File: `debug.log` (the `file` base name plus `.log`)
- Benefits: Easy to read, better for development
- Use case: Development and simple deployments

#### Component Suppression

Available components for `suppress_components`:

| Component             | Purpose                       | Recommended for Suppression |
| --------------------- | ----------------------------- | --------------------------- |
| **Core Components**   |                               |                             |
| `startup`             | Startup operations            | ❌ Keep for debugging       |
| `config`              | Configuration loading         | ❌ Keep for hot-reload info |
| `util`                | Utility functions             | ✅ Low importance           |
| `log`                 | Logging system operations     | ✅ Meta-logging noise       |
| **Database**          |                               |                             |
| `db`                  | nostrdb lifecycle (open/close, duplicate checks) | ❌ Keep, low volume |
| `db-query`            | nostrdb reads (query, search, count) | ✅ Can be very verbose      |
| `db-store`            | nostrdb writes + deletes      | ✅ High frequency           |
| `db-purge`            | Event purging + expiration    | ❌ Keep for maintenance     |
| `user-sync`           | User sync runs (pull and push) | ❌ Keep, low volume        |
| **Event Processing**  |                               |                             |
| `event-handler`       | Event processing coordination | ❌ Keep for monitoring      |
| `event-validation`    | Event signature validation    | ❌ Keep for security        |
| **Message Handlers**  |                               |                             |
| `req-handler`         | REQ subscription handling     | ❌ Keep for monitoring      |
| `auth-handler`        | AUTH message handling         | ❌ Keep for security        |
| `close-handler`       | CLOSE subscription handling   | ✅ Routine operations       |
| **Relay Operations**  |                               |                             |
| `relay-client`        | Relay client connections      | ✅ Very verbose             |
| `relay-connection`    | Relay connection management   | ✅ Can be verbose           |
| `relay-api`           | Relay API operations          | ❌ Keep for API monitoring  |
| **Client Components** |                               |                             |
| `client-main`         | Client main operations        | ✅ Can be verbose           |
| `client-api`          | Client API operations         | ✅ Can be verbose           |
| `client-core`         | Client core functionality     | ✅ Can be verbose           |
| `client-tools`        | Client utility tools          | ✅ Low importance           |
| `client-data`         | Client data operations        | ✅ Can be verbose           |
| `client-connection`   | Client connection management  | ✅ Can be verbose           |
| `client-session`      | Client session management     | ✅ Can be verbose           |
| `client-cache`        | Client caching operations     | ✅ Can be verbose           |
**Note**: Suppression only affects INFO and DEBUG log levels. WARN and ERROR messages are always shown regardless of suppression settings.

### Database Configuration

GRAIN uses an embedded [nostrdb](https://github.com/damus-io/nostrdb) (LMDB-based) store — no external database service is required.

```yaml
database:
  path: "data"      # Directory for nostrdb data files, relative to the GRAIN data dir
  map_size_mb: 4096 # Maximum database size in MB (LMDB memory map; 4GB default)
  # fulltext_kinds: [0, 1, 30023] # Kinds indexed for NIP-50 search (this is the default)
```

The data directory is platform-native by default:

- **Linux**: `~/.grain/`
- **macOS**: `~/Library/Application Support/grain/`
- **Windows**: `%APPDATA%\grain\`

Override with the `--data-dir <path>` CLI flag or `GRAIN_DATA_DIR` environment variable.

`map_size_mb` sets the LMDB map size ceiling — it is a reservation of address space, not a pre-allocation on disk. Raise it before the database fills up; the process must restart to pick up a new value. Migrating from a v0.4.x MongoDB deployment? Use the `--import` CLI flag to bulk-load legacy exports into nostrdb.

`fulltext_kinds` lists the event kinds whose `content` is tokenized into the NIP-50 search index. The default covers profile metadata (0), text notes (1) and long-form articles (30023); relays hosting apps with their own kinds can add them here (up to 64). The index is written just after each event is stored, in batches, so a new event becomes searchable within about 100 ms of its `OK`. A change to the list only affects events stored after the next restart — earlier events of a newly added kind stay unsearchable, and removing a kind leaves its existing rows in place. An explicit empty list (`fulltext_kinds: []`) disables the text index; `search` filters then return nothing.

### Client Configuration

Built-in Nostr client settings for the web interface and relay connections.

```yaml
client:
  index_relays:
    - "wss://profiles.nostr1.com"
    - "wss://directory.yabu.me"
    - "wss://user.kindpag.es"
    - "wss://indexer.coracle.social"
    - "wss://purplepag.es"
  connection_timeout: 10
  read_timeout: 30
  write_timeout: 10
  max_connections: 10
  retry_attempts: 3
  retry_delay: 2
  keep_alive: true
  user_agent: "grain-client/1.0"
```

#### Index Relays

**Index Relays (`index_relays`)**

- Purpose: Seed/discovery relays the client library connects to first. Used to resolve a user's NIP-65 mailbox list and profile metadata when no per-user relay set is known. As outbox-model routing lands ([#56](https://github.com/0ceanSlim/grain/issues/56)), these become the bootstrap layer per-user mailbox/inbox sets are resolved through, rather than the relay set used for every operation.
- Default: A curated set of indexer relays (`profiles.nostr1.com`, `directory.yabu.me`, `user.kindpag.es`, `indexer.coracle.social`, `purplepag.es`) chosen for the indexer-relay role: hosting metadata and relay lists for the broad Nostr population.
- Behavior: The client library connects on startup (asynchronously — startup never blocks on outbound network) and queries them when discovering an unknown user's mailboxes.
- Tuning: Add/remove based on which indexers cover the users your relay interacts with. Only relays that aggregate cross-user metadata (kind:0, kind:10002) belong here — for general-purpose relays, use a different mechanism.

#### Connection Management

**Connection Timeout (`connection_timeout`)**

- Purpose: Maximum time to establish WebSocket connection to relay
- Default: 10 seconds
- Units: Seconds
- Tuning: Lower for faster failure detection, higher for slow networks

**Read Timeout (`read_timeout`)**

- Purpose: Maximum time to wait for relay responses
- Default: 30 seconds
- Units: Seconds
- Impact: Affects subscription and event fetching performance

**Write Timeout (`write_timeout`)**

- Purpose: Maximum time to send messages to relays
- Default: 10 seconds
- Units: Seconds
- Tuning: Lower for congestion detection, higher for unreliable connections

#### Connection Pool Settings

**Max Connections (`max_connections`)**

- Purpose: Limit simultaneous relay connections per client session
- Default: 10
- Behavior: Prevents resource exhaustion from too many connections
- Tuning: Higher for power users, lower for resource-constrained deployments

**Retry Attempts (`retry_attempts`)**

- Purpose: Number of connection retry attempts for failed relays
- Default: 3
- Behavior: 0 = no retries, higher values = more persistent connections
- Impact: Affects startup time when relays are unreachable

**Retry Delay (`retry_delay`)**

- Purpose: Delay between connection retry attempts
- Default: 2 seconds
- Units: Seconds
- Tuning: Balance between quick recovery and avoiding spam

#### Client Behavior

**Keep Alive (`keep_alive`)**

- Purpose: Maintain persistent WebSocket connections
- Default: true
- Benefits: Better performance, faster message delivery
- Trade-off: Uses more server resources but improves user experience

**User Agent (`user_agent`)**

- Purpose: Identifies GRAIN clients to relay operators
- Default: "grain-client/1.0"
- Usage: Helps with debugging and relay analytics
- Customization: Include version or deployment information

#### Offline Operation

The client configuration supports **offline and localhost operation**:

- **Graceful Degradation**: If external relays are unreachable during startup, GRAIN continues to operate
- **Local Relay Support**: Configure GRAIN's web client to use its own relay for complete offline operation:

```yaml
client:
  index_relays:
    - "ws://localhost:8181" # Connect to your own GRAIN relay
    - "wss://purplepag.es" # Fallback indexer relay
```

- **Self-Contained**: Events published to the web client are stored locally and accessible immediately
- **Network Independent**: Full Nostr functionality without external relay dependencies
- **Automatic Recovery**: External connections re-establish when network becomes available

#### Hot Reload Support

Client configuration supports **hot reload** like other GRAIN settings:

- **Runtime Changes**: Modify `config.yml` without restarting GRAIN
- **Connection Updates**: New relay lists take effect for new client sessions
- **Timeout Adjustments**: Connection and timeout changes apply to new connections
- **Immediate Effect**: No server restart required for configuration changes

### Server Settings

Core server behavior and connection handling.

```yaml
server:
  port: ":8181" # Listen port
  read_timeout: 60 # WebSocket read timeout (seconds)
  write_timeout: 20 # WebSocket write timeout (seconds)
  idle_timeout: 120 # Dead connection timeout (seconds)
  max_subscriptions_per_client: 10 # Maximum concurrent subscriptions
  implicit_req_limit: 500 # Default REQ limit when none specified
  max_filters_per_req: 32 # Filter objects allowed in one REQ or COUNT
  # trusted_proxies: ["127.0.0.0/8", "::1/128", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "fc00::/7"]
```

#### Timeout Configuration

**Read Timeout (`read_timeout`)**

- Purpose: Maximum time to read an HTTP request, the websocket upgrade included
- Default: 60 seconds
- It doesn't limit how long a websocket client can stay quiet. A client that subscribes and waits is fine.

**Write Timeout (`write_timeout`)**

- Purpose: Maximum time to send a message to client
- Default: 20 seconds
- Tuning: Lower for network congestion detection, higher for slow clients

**Idle Timeout (`idle_timeout`)**

- Purpose: Close websocket connections whose client is gone
- Default: 120 seconds (also used when set to 0)
- The relay pings any client it hasn't heard from in a while, every quarter of `idle_timeout` (at most every 30 seconds). Browsers and websocket libraries answer pings on their own, and anything a client sends, pongs included, counts. So a client that subscribes and waits stays connected as long as it likes. Only a client that has vanished, or never answers pings, reaches the timeout.
- The pings also keep a reverse proxy in front of grain from closing quiet connections. nginx closes one that's silent for 60 seconds by default, Cloudflare after 100.
- It doesn't close live clients that hold a connection without saying anything. `max_connections` and the per-IP limits cover that.

#### Subscription Management

**Max Subscriptions Per Client (`max_subscriptions_per_client`)**

- Purpose: Prevent resource exhaustion from too many subscriptions
- Default: 10
- Behavior: Oldest subscription dropped when limit exceeded

**Implicit REQ Limit (`implicit_req_limit`)**

- Purpose: Default limit applied when client doesn't specify one
- Default: 500
- Impact: Affects initial query response size
- This is also the most events one filter returns (NIP-11 `max_limit`): a filter asking for more is clamped to it. Each filter in a REQ gets its own limit, search filters included, so one REQ returns at most `max_filters_per_req` times this

**Max Filters Per REQ (`max_filters_per_req`)**

- Purpose: Cap the filter objects in one REQ or COUNT. A subscription holds its whole filter list, and every new event is matched against each filter
- Default: 32
- Behavior: A REQ or COUNT with more is refused with `CLOSED` (`invalid: too many filters`)

#### Client Addresses Behind a Proxy

**Trusted Proxies (`trusted_proxies`)**

- Purpose: Say which peers' `X-Forwarded-For`, `X-Forwarded-Host` and `X-Forwarded-Proto` headers grain believes. The IP block list and the per-IP connection limit key on the client address, and NIP-98 checks a signed request against the URL the client saw, so these headers from anyone else are ignored
- Default (unset): loopback and private ranges (`127.0.0.0/8`, `::1/128`, `10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`, `fc00::/7`). That covers a reverse proxy on the same host, in Docker, or on a platform's private network (Fly.io)
- Values: CIDRs or single addresses. An empty list (`[]`) trusts no proxy and always uses the TCP peer
- Behavior: when the peer is trusted, grain walks `X-Forwarded-For` from the right and uses the first address that isn't a trusted proxy. If your proxy connects from a public address (a CDN, a separate load balancer), add its ranges here, or every client will share the proxy's address

### Resource Limits

System resource constraints and memory management.

```yaml
resource_limits:
  cpu_cores: 2 # CPU core limit
  memory_mb: 1024 # RAM limit (MB)
  heap_size_mb: 512 # Go heap limit (MB)
```

#### CPU Management

**CPU Cores (`cpu_cores`)**

- Purpose: Limit CPU usage via `GOMAXPROCS`
- Default: System CPU count
- Tuning: Set based on available hardware and other services

#### Memory Management

**Heap Size Limit (`heap_size_mb`)**

This is the one that protects the relay. It sets Go's soft memory limit, so the collector works harder as the heap nears it. It also turns on the memory gate: while the live heap is at 90% of the limit or more, new connections get a NOTICE ("server is low on memory, try again later") and are closed. Clients already connected are kept. Refusals are counted under `memory` in the traffic panel and in `/metrics`, and logged once a minute at most.

- Default: unset, no limit and no gate
- Tuning: about half of what the container or host can give grain, leaving room for stacks, C memory and LMDB's map
- A `GOMEMLIMIT` in the environment works too; `heap_size_mb` wins when both are set

**Memory Warning (`memory_mb`)**

- Purpose: logs a warning, at most once a minute, while the Go heap is past this many MB
- It doesn't limit anything. Use your container's memory limit for a hard cap.

**Send queue cap**

Each client's queue of messages waiting to be sent holds at most 1 MB (and 1,024 messages). A client that reads slower than the relay writes has its subscription results dropped past that, with a NOTICE, instead of piling up in memory. This is built in, not configurable.

In a load test (768 MB container, `heap_size_mb: 256`, 8 KB events, `REQ limit 500`), 1,000 clients that never read used to get the relay killed for memory within 3 seconds. With the queue cap 1,000 such clients peaked at 358 MB. With the gate as well, 3,000 held at 213 MB, with 2,430 refused.

#### What grain uses

Measured on v0.9.0 with the bench's perf config, relay on 2 cores:

| State | `docker stats` | Anonymous (heap, stacks, C) |
| --- | --- | --- |
| Fresh start, empty database | 11 MB | 7 MB |
| 1,000 idle connections | 68 MB | 56 MB |
| After 1M events stored and queried | 158 MB | 56 MB |

An idle connection costs about 46 KB: 24 KB of heap (most of it the websocket library's read and write buffers) and two goroutine stacks. Past that, memory is mostly LMDB's map of `data.mdb`. Those are file pages the kernel shares and can drop under pressure, and they grow with how much of the database is being read, not with `heap_size_mb`.

### Metrics

grain counts what it does: events accepted, duplicates and rejected (by the reason at the start of the OK message), REQs, COUNTs, NIP-77 sessions, connections opened and refused (by reason), purged events and user sync traffic. The admin page's Operations section charts them. Prometheus can scrape them too.

```yaml
metrics:
  enabled: false # serve Prometheus metrics at http://<listen>/metrics
  listen: "127.0.0.1:9187" # its own address, never the relay's port
```

**Traffic history**

The admin charts read a history kept in `metrics.json` in the data directory. It is rolled up so it stays small:

- Minutes: the last hour, in memory only
- Hours: 30 days
- Days: forever, about 330 bytes each, so roughly 120 KB a year

The hours take a fixed 200 KB or so. The file is written every 5 minutes and on shutdown. Delete it to start the history over. Times are UTC.

**Prometheus endpoint**

Off by default. When on, `/metrics` is served on `listen` and nowhere else. The default address only answers on the machine itself; to scrape from elsewhere, listen on a private address or put it behind something that checks who's asking. There is no auth on it.

Counters are named `grain_*_total`; levels include `grain_connections`, `grain_heap_bytes`, `grain_db_used_bytes` and `grain_db_events`. `grain_build_info` carries the version and commit as labels.

Changes to `metrics` apply on Apply, like the rest of `config.yml`. The NIP-86 method `grain_stats_history` returns the history as JSON (`{"resolution": "minute" | "hour" | "day"}`).

### Authentication (NIP-42)

Optional client authentication using Nostr's NIP-42 standard.

```yaml
auth:
  required: false # If true, clients MUST authenticate to read or write
  relay_url: "wss://relay.example.com/" # MUST match the URL clients connect to
```

AUTH challenges are always sent on connection regardless of `required`. Setting `required: true` enforces authentication for `EVENT` and `REQ`, and is reflected in NIP-11's `limitation.auth_required`.

#### Authentication Flow

When `required: true`, clients must authenticate before publishing events or making subscriptions:

1. Client connects to relay
2. Relay sends `AUTH` challenge
3. Client signs authentication event (kind 22242)
4. Relay verifies signature and challenge
5. Client is authenticated for session duration

#### Use Cases

- **Private relays** - Restrict access to known users
- **Paid relays** - Verify subscription status
- **Moderated communities** - Control posting privileges

### Backup Relay

Forward events to a backup relay for redundancy.

```yaml
backup_relay:
  enabled: false # Enable backup forwarding
  url: "wss://backup-relay.com" # Backup relay WebSocket URL
```

#### Backup Strategy

- **Asynchronous** - Doesn't block main event processing
- **Best effort** - Failures don't affect primary operation
- **Event forwarding** - All successfully stored events are forwarded

### User Sync

Keeps users' history on this relay by pulling their events from their outbox relays (the write relays in their kind 10002 list) with NIP-77 negentropy. Relays without NIP-77 get a plain REQ instead. Off by default.

```yaml
user_sync:
  enabled: false
  public_users: nip05 # Empty whitelist only: "nip05" or "anyone"
  push: false # Also send outbox relays the user's events they lack
  kinds: [] # Only these kinds. Empty means every kind.
  since_days: 0 # Only the last N days. 0 means all history.
  max_events_per_user: 500000 # Cap on what one sync compares per user
  interval_hours: 6 # How often each user is synced again
```

**Who syncs.** If the whitelist holds any pubkeys (pubkeys, npubs or domain members), only those users sync, whether or not the whitelist is enforced. The whitelist doubles as the list of users this relay looks after. With an empty whitelist, authors who post here sync: those with a valid NIP-05 by default, or anyone with `public_users: anyone`. Anyone means any author can make the relay fetch and store their history, so use it with care. Public relays track at most 10,000 such authors.

**When.** A new user syncs within a minute of being added or first posting, then every `interval_hours`.

**What.** Synced events go through the same checks as a client's events (signature, time constraints, blacklist, size limits), then are stored. With event purge on, events older than its keep interval aren't fetched, so sync and purge don't fight. Profiles and relay lists are still fetched when the purge keeps replaceable events.

**Push.** With `push: true` the relay also sends a user's outbox relays the events of theirs it has and they lack. It paces itself and backs off when a relay rate-limits it.

### Event Purging

Automatic cleanup of old events to manage database size.

```yaml
event_purge:
  enabled: false # Enable automatic purging
  disable_at_startup: true # Skip purge on startup
  keep_interval_hours: 24 # Hours to keep events
  purge_interval_minutes: 240 # Purge check frequency
  purge_by_category: # Category-specific rules
    regular: true # Purge kind 1, 4-44, 1000-9999
    replaceable: false # Keep kind 0, 3, 10000-19999
    addressable: false # Keep kind 30000-39999
    deprecated: true # Purge deprecated kinds
  purge_by_kind_enabled: false # Enable kind-specific purging
  kinds_to_purge: [1, 2, 1000] # Specific kinds to purge
  exclude_whitelisted: true # Never purge whitelisted users, domain members included
  retention_clock: received # Count age from receipt ("received") or created_at
  late_arrival_minutes: 10 # How late an event must arrive to be aged from receipt
```

#### Retention Clock

`keep_interval_hours` counts from when the relay **received** an event by
default. Clients often publish events days after writing them (republished
profiles, contact lists, relay lists, backfills); counted from `created_at`,
such an event would already be past the window and gone at the next purge.

Grain records the arrival time of any event received more than
`late_arrival_minutes` after its `created_at`, in `arrivals.log` next to the
database, and ages it from then. Events that arrive sooner are aged from
`created_at`, so they can be purged at most that many minutes early. The
first arrival counts; receiving a stored event again doesn't restart its
clock. Recording starts when purging is enabled, so events stored before
then are aged from `created_at`.

Set `retention_clock: created_at` to age every event from its own
timestamp, the behavior before 0.8.

#### Purge Categories

**Regular Events**

- Kinds: 1, 4-44, 1000-9999
- Content: Posts, DMs, reactions, most social content
- Recommendation: Enable purging for storage management

**Replaceable Events**

- Kinds: 0, 3, 10000-19999
- Content: Profiles, contact lists, metadata
- Recommendation: Keep (only newest version stored anyway)

**Addressable Events**

- Kinds: 30000-39999
- Content: Long-form posts, lists, custom content
- Recommendation: Keep (often important content)

**Deprecated Events**

- Kinds: 2 and other deprecated event types
- Recommendation: Enable purging

### Event Time Constraints

Validation of event timestamps to prevent abuse.

```yaml
event_time_constraints:
  min_created_at: 1577836800 # Minimum timestamp (Unix)
  min_created_at_string: "now-5m" # Relative minimum time
  max_created_at: 0 # Maximum timestamp (0 = now)
  max_created_at_string: "now+5m" # Relative maximum time
```

#### Time Validation Options

**Absolute Timestamps**

```yaml
min_created_at: 1577836800 # January 1, 2020
max_created_at: 1735689600 # January 1, 2025
```

**Relative Timestamps**

```yaml
min_created_at_string: "now-24h" # 24 hours ago
max_created_at_string: "now+1h" # 1 hour in future
```

#### Time Format Examples

| Format    | Description      | Example                  |
| --------- | ---------------- | ------------------------ |
| `now-5m`  | 5 minutes ago    | Current time - 5 minutes |
| `now+1h`  | 1 hour in future | Current time + 1 hour    |
| `now-24h` | 24 hours ago     | Current time - 24 hours  |
| `now-7d`  | 7 days ago       | Current time - 7 days    |

### Rate Limiting

Multi-layer rate limiting to prevent abuse and ensure fair usage.

```yaml
rate_limit:
  ws_limit: 50 # WebSocket messages/second
  ws_burst: 100 # WebSocket burst allowance
  event_limit: 10 # Events/second
  event_burst: 20 # Event burst allowance
  req_limit: 5 # REQ queries/second
  req_burst: 15 # REQ burst allowance
  max_event_size: 524288 # Maximum event size (bytes)
```

#### Rate Limiting Layers

**WebSocket Layer (`ws_limit`, `ws_burst`)**

- Scope: All WebSocket messages (EVENT, REQ, CLOSE)
- Purpose: Prevent message flooding
- Tuning: High limits for active relays, lower for private relays

**Event Layer (`event_limit`, `event_burst`)**

- Scope: EVENT messages only
- Purpose: Prevent event spam
- Tuning: Based on expected publishing rate

**REQ Layer (`req_limit`, `req_burst`)**

- Scope: REQ (subscription) messages
- Purpose: Prevent query abuse
- Tuning: Lower limits (queries are expensive)

#### Category-Specific Rate Limits

```yaml
rate_limit:
  category_limits:
    regular: # Kind 1, 4-44, 1000-9999
      limit: 8 # Events/second
      burst: 16 # Burst allowance
    replaceable: # Kind 0, 3, 10000-19999
      limit: 2 # Events/second
      burst: 5 # Burst allowance
    ephemeral: # Kind 20000-29999
      limit: 50 # Events/second
      burst: 100 # Burst allowance
    addressable: # Kind 30000-39999
      limit: 3 # Events/second
      burst: 8 # Burst allowance
```

#### Kind-Specific Rate Limits

```yaml
rate_limit:
  kind_limits:
    - kind: 0 # Profile updates
      limit: 1 # Events/second
      burst: 2 # Burst allowance
    - kind: 1 # Text notes
      limit: 5 # Events/second
      burst: 12 # Burst allowance
```

> **Note**:this can be used to effectively blacklist by event kind by setting the rate limit to 0

### Size Limiting

Control event sizes to prevent abuse and manage memory usage.

```yaml
rate_limit:
  max_event_size: 524288 # Global size limit (512KB)
  kind_size_limits:
    - kind: 0 # User metadata
      max_size: 8192 # 8KB limit
    - kind: 1 # Text notes
      max_size: 4096 # 4KB limit
    - kind: 3 # Follow lists
      max_size: 65536 # 64KB limit
    - kind: 7 # Reactions
      max_size: 512 # 512B limit
```

#### Size Limit Guidelines

| Event Kind             | Typical Size | Recommended Limit | Purpose                            |
| ---------------------- | ------------ | ----------------- | ---------------------------------- |
| Kind 0 (Profile)       | 1-2KB        | 8KB               | Allow rich profiles with images    |
| Kind 1 (Text Note)     | 100-500B     | 4KB               | Prevent spam, allow normal posts   |
| Kind 3 (Follow List)   | 10-20KB      | 64KB              | Support large follow lists (1000+) |
| Kind 7 (Reaction)      | 50-100B      | 512B              | Reactions should be minimal        |
| Kind 30023 (Long-form) | 5-50KB       | 100KB             | Allow substantial articles         |

---

## Whitelist Configuration (`whitelist.yml`)

Control which users, content types, and domains are allowed.

### Pubkey Whitelist

Allow specific users by their public keys or npubs.

```yaml
pubkey_whitelist:
  enabled: false # Enable pubkey filtering
  pubkeys: # Hex public keys
    - "3bf0c63fcb93463407af97a5e5ee64fa883d107ef9e558472c4eb9aaaefa459d"
    - "fa984bd7dbb282f07e16e7ae87b26a2a7b9b90b7246a44771f0cf5ae58018f52"
  npubs: # Bech32 encoded public keys
    - "npub180cvv07tjdrrgpa0j7j7tmnyl2yr6yr7l8j4s3evf6u64th6gkwsyjh6w6"
    - "npub1l2vgasny2md9sqha5fdha44269hss6xqn3mrhzp34l5dtu0cqq4sl4jvr0"
  cache_refresh_minutes: 60 # Cache refresh frequency
```

#### Whitelist Behavior

**When Enabled (`enabled: true`)**

- Only specified pubkeys can publish events
- All other pubkeys are rejected
- Useful for private or curated relays

**When Disabled (`enabled: false`)**

- All pubkeys are allowed (unless blacklisted)
- Whitelist is cached but not enforced
- Used for sync and purge operations

### Kind Whitelist

Allow only specific event types.

```yaml
kind_whitelist:
  enabled: false # Enable kind filtering
  kinds: # Allowed event kinds
    - "0" # User metadata
    - "1" # Text notes
    - "3" # Contact lists
    - "7" # Reactions
    - "10002" # Relay lists
```

#### Common Kind Combinations

**Social Media Relay**

```yaml
kinds: ["0", "1", "3", "7", "9735"] # Profiles, posts, follows, reactions, zaps
```

**Metadata Only**

```yaml
kinds: ["0", "3", "10002"] # Profiles, contacts, relay lists
```

**Full Protocol Support**

```yaml
kinds: [] # Empty = allow all kinds
```

### Domain Whitelist

Allow users who have verified at a domain via [NIP-05](https://github.com/nostr-protocol/nips/blob/master/05.md).

```yaml
domain_whitelist:
  enabled: false # Enable domain filtering
  domains: # Allowed domains
    - "example.com"
    - "nostr.example.org"
    - "verified-users.net"
  cache_refresh_minutes: 120 # Cache refresh frequency
```

#### Domain Verification Process

1. GRAIN fetches `https://domain.com/.well-known/nostr.json`
2. Extracts pubkeys from the `names` object
3. Allows events from those pubkeys
4. Refreshes cache periodically

#### Domain Compatibility Requirements

**Compatible Domains**

- Domains that serve the complete `nostr.json` file with all user mappings
- Static file serving with full `names` object
- Dynamic servers that return complete user lists

**Incompatible Domains**

- Domains that only respond to query-based requests (`?name=localpart`)
- Services like `primal.net` that require specific user lookups
- Providers that don't expose their full user directory

**Note**: The domain whitelist only works with domains that serve their entire `nostr.json` file. Domains that only serve individual user lookups via query parameters cannot be whitelisted in bulk, as GRAIN cannot enumerate all valid users at those domains.

#### Domain Whitelist Use Cases

- **Corporate relays** - Only company domain holders
- **Verified communities** - Users with established identities
- **Quality control** - Filter for serious users with domains
- **Curated networks** - Known domain operators with full NIP-05 exposure

---

## Blacklist Configuration (`blacklist.yml`)

Block users and content based on various criteria.

### Content Filtering

Block events containing specific words or phrases.

```yaml
enabled: true # Enable blacklist system
permanent_ban_words: # Words triggering permanent bans
  - "spam-word"
  - "abusive-content"
temp_ban_words: # Words triggering temporary bans
  - "crypto"
  - "airdrop"
  - "web3"
max_temp_bans: 3 # Temp bans before permanent ban
temp_ban_duration: 3600 # Temp ban duration (seconds)
```

#### Ban Escalation System

1. **On offense** - Temporary ban (duration: `temp_ban_duration`)
2. **Subsequent offenses** - Temporary ban count incremented +
3. **Max violations** - Permanent ban after `max_temp_bans` violations

#### Word Filtering Strategy

**Permanent Ban Words**

- Clearly abusive content
- Illegal content
- Severe policy violations

**Temporary Ban Words**

- Spam-prone content
- Off-topic content
- Mild policy violations

### Permanent Blacklist

Explicitly banned users and npubs.

```yaml
permanent_blacklist_pubkeys: # Hex public keys
  - "abcd1234567890abcd1234567890abcd1234567890abcd1234567890abcd1234"
permanent_blacklist_npubs: # Bech32 encoded keys
  - "npub1abcd1234567890abcd1234567890abcd1234567890abcd1234567890abcd"
```

### Mute List Integration

Import blacklists from Nostr [NIP-51](https://github.com/nostr-protocol/nips/blob/master/51.md) mute list events authored by trusted moderators.

```yaml
mutelist_authors: # Pubkeys of mute list authors
  - "3fe0ab6cbdb7ee27148202249e3fb3b89423c6f6cda6ef43ea5057c3d93088e4"
mutelist_cache_refresh_minutes: 30 # Refresh frequency
```

#### Mute List Process

For each configured author:

1. GRAIN looks up the author's NIP-65 relay list (kind:10002) via its configured default client relays.
2. It connects to the author's outbox relays (write + both). If the author has no reachable NIP-65 list, GRAIN falls back to its own configured default client relays.
3. It subscribes for two mute list kinds from that author:
   - **kind:10000** — the standard replaceable Mute list.
   - **kind:30000** with `d:"mute"` — the addressable Categorized people list under the "mute" category. Other `d` values (e.g. `"family"`) are ignored.
4. For each `(kind, d-tag)`, only the latest event by `created_at` contributes (NIP-01 replaceable/addressable semantics).
5. Public `p` tags from the winning events are merged into the blacklist pubkey cache.
6. The cache refreshes every `mutelist_cache_refresh_minutes`.

#### Mute List Limitations

- **Public entries only.** Per NIP-51, mute list events carry public entries in the tag array and private entries in the NIP-44 (or NIP-04 fallback) encrypted `.content` field. GRAIN does not hold the author's private key, so it cannot decrypt `.content` — only public `p` tags are applied. Most Nostr clients mute privately by default, so `mutelist_authors` will often yield fewer pubkeys than the admin expects; a warning is logged at each refresh when the configured authors produce zero public entries.
- **No kind-scoped muting.** Both consulted kinds contribute blanket pubkey blacklist entries. If you need to drop a specific kind entirely (e.g. reactions only), use `rate_limit.kind_limits` with a rate of 0 for that kind instead.
- **NIP-51 kind:30007** (Kind mute sets — per-kind muting) is intentionally not consulted; the same effect is achievable via the kind-limit rate control above.

#### Mute List Benefits

- **Community moderation** - Leverage trusted moderators' mute lists
- **Distributed blocking** - Share block lists across relays
- **Reduced maintenance** - Automatic updates from trusted sources

---

## Relay Metadata (`relay_metadata.json`)

GRAIN provides a NIP-11 compliant template constructed from default example configuration values by default.

For detailed NIP-11 configuration options and field specifications, refer to [NIP-11 documentation](https://github.com/nostr-protocol/nips/blob/master/11.md) and adjust the configuration to your relay's specific requirements.

### Branding grain's own web pages

The relay's web pages follow the same file, read live (an `/admin` change shows on the next page load):

| Setting (admin "Relay information") | Key | Used for |
| --- | --- | --- |
| Name | `name` (NIP-11) | Browser tab title; the header text when no logo is set (else "🌾 grain") |
| Favicon | `icon` (NIP-11) | Browser tab icon on every page, the installed-app (PWA) icon and name, and what nostr clients show. Square, 512px or larger. Unset: grain's icons |
| Logo | `logo` (grain only) | The header image, shown alone at the header's text height. Unset: the name |
| Logo for light themes | `logo_light` (grain only) | Optional: replaces the Logo while a light theme is active; needs a Logo |
| Banner | `banner` (NIP-11) | Shown whole above the relay description on the home page |

`logo` and `logo_light` are not NIP-11 fields: they are stored here but never served in the NIP-11 document. They are written with the grain NIP-86 methods `grain_changerelaylogo` and `grain_changerelaylogolight` (owner-only, like `changerelayicon`).

The image fields are served exactly as set, as before (`changerelayicon`, `changerelaybanner`, `grain_changerelaylogo` and `grain_changerelaylogolight` store the URL you give them). grain can also keep its own copy of an image, so visitors never load it from an outside host and it survives the source going away: in the admin form, use "Upload to relay", or Save a URL from another host (pasted, or filled in by "Upload to Blossom"; grain fetches it once). If grain can't keep a copy (an SVG, a failed fetch), the form saves the URL as given, so an SVG on Blossom or any other host still works. Both use the owner-only NIP-86 method `grain_storebrandingimage` (`[slot, source]`, source a `data:` upload or an http(s) URL). It checks the image by content (PNG, JPEG, WebP, GIF or ICO; at most 700 KiB and 8192 px a side; SVG is refused because it can carry script), writes it to `<data dir>/branding/<slot>-<hash>.<ext>`, and points the field at the relay-relative path `/branding/<file>`, which the plain methods also accept, so one stored image can sit in several fields. A stored image is deleted once no image field points at it. The NIP-11 document serves such a path absolute, on `auth.relay_url`'s origin or else the request's (set `auth.relay_url` when the relay sits behind a proxy that does not pass `X-Forwarded-Proto`). Fetches are http(s) only, to public addresses only (checked at connection time), 8 s at most. Nothing is fetched or rewritten unless the owner asks for it.

---

## Configuration Validation

Validate all configuration changes before applying them.

### Validation Rules

**YAML Syntax**

- Valid YAML structure
- Proper indentation and formatting
- No duplicate keys

**Value Validation**

- Numeric ranges (e.g., timeouts > 0)
- Valid URLs and network addresses
- Proper hex keys and npub formats

**Logical Consistency**

- Rate limits less than burst limits
- Time constraints make sense
- File paths are accessible

### Error Handling

**Invalid Configuration**

```
2024-01-15 10:30:15 [ERROR] [config] Invalid configuration detected
  file=config.yml error="rate_limit.ws_limit must be positive"
  action="keeping previous configuration"
```

**Successful Reload**

```
2024-01-15 10:30:15 [INFO] [config] Configuration reloaded successfully
  file=config.yml changes=["logging.level", "rate_limit.event_limit"]
```

---

## Performance Tuning

Optimize GRAIN for your specific use case and hardware.

### High-Traffic Relays

**Increased Limits**

```yaml
server:
  max_subscriptions_per_client: 50
  implicit_req_limit: 1000

rate_limit:
  ws_limit: 200
  ws_burst: 500
  event_limit: 50
  event_burst: 100

resource_limits:
  cpu_cores: 8
  memory_mb: 4096
  heap_size_mb: 3200
```

**Aggressive Caching**

```yaml
pubkey_whitelist:
  cache_refresh_minutes: 30 # Less frequent refresh

domain_whitelist:
  cache_refresh_minutes: 60 # Domain verification caching
```

### Low-Resource Deployments

**Conservative Limits**

```yaml
server:
  max_subscriptions_per_client: 5
  implicit_req_limit: 100

rate_limit:
  ws_limit: 10
  ws_burst: 20
  event_limit: 2
  event_burst: 5

resource_limits:
  cpu_cores: 1
  memory_mb: 512
  heap_size_mb: 400
```

**Aggressive Purging**

```yaml
event_purge:
  enabled: true
  keep_interval_hours: 12 # Keep only 12 hours
  purge_interval_minutes: 60 # Hourly purging
```

### Private/Curated Relays

**Strict Access Control**

```yaml
# whitelist.yml
pubkey_whitelist:
  enabled: true # Only whitelisted users

# config.yml
auth:
  required: true # Require authentication for EVENT/REQ

rate_limit:
  ws_limit: 100 # Higher limits for trusted users
  event_limit: 20
```

---

## Security Considerations

Configuration best practices for secure relay operation.

### Access Control

**Authentication**

- Enable NIP-42 authentication for private relays
- Use whitelist mode for curated communities
- Implement domain verification for verified users

**Network Security**

- Use HTTPS/WSS in production
- Configure proper CORS headers
- Implement rate limiting to prevent abuse

### Content Moderation

**Blacklist Strategy**

- Start with common spam words in `temp_ban_words`
- Add severe violations to `permanent_ban_words`
- Use mute list integration for community moderation

**Size Limits**

- Set reasonable event size limits
- Prevent large event spam
- Configure per-kind limits for different content types

### Data Protection

**Event Purging**

- Configure appropriate retention periods
- Exclude important user data from purging
- Consider legal requirements for data retention

**Backup Strategy**

- Use backup relay for redundancy
- Regular database backups
- Configuration file versioning

---

## Troubleshooting

Common configuration issues and solutions.

### Database Issues

**Problem**: nostrdb fails to open or writes are rejected with "map full"

```
[ERROR] [db-store] failed to open nostrdb: MDB_MAP_FULL
```

**Solutions**:

1. Confirm the data directory exists and is writable by the GRAIN process (`--data-dir` or `GRAIN_DATA_DIR`)
2. Check free disk space on the volume holding the data directory
3. Raise `database.map_size_mb` in `config.yml` if the store is approaching the configured ceiling, then restart GRAIN
4. If the database appears corrupt after a crash, back up the `data/` directory before attempting recovery

### Rate Limiting Too Strict

**Problem**: Legitimate clients being rate limited

```
[WARN] [relay-client] WebSocket rate limit exceeded client_id=c1234
```

**Solutions**:

1. Increase `ws_limit` and `ws_burst` in `config.yml`
2. Adjust `event_limit` for publishing clients
3. Monitor client behavior patterns
4. Consider different limits for authenticated users

### Configuration Reload Failures

**Problem**: Configuration changes not taking effect

```
[ERROR] [config] Invalid configuration detected file=config.yml
```

**Solutions**:

1. Validate YAML syntax with online validator
2. Check for proper indentation and structure
3. Verify numeric values are in valid ranges
4. Review error logs for specific validation failures

[def]: #grain-configuration-guide
