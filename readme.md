# GRAIN 🌾

[![Go Version](https://img.shields.io/github/go-mod/go-version/0ceanslim/grain)](https://golang.org/)
[![GitHub release](https://img.shields.io/github/v/release/0ceanslim/grain)](https://github.com/0ceanslim/grain/releases)
[![Go Reference](https://pkg.go.dev/badge/github.com/0ceanslim/grain.svg)](https://pkg.go.dev/github.com/0ceanslim/grain)
[![GitHub downloads](https://img.shields.io/github/downloads/0ceanslim/grain/total)](https://github.com/0ceanslim/grain/releases)
[![GitHub stars](https://img.shields.io/github/stars/0ceanslim/grain?style=social)](https://github.com/0ceanslim/grain/stargazers)

## Go Relay Architecture for Implementing Nostr

GRAIN is a Nostr relay for operators who want fine-grained control over what they store and who they serve. It's one binary with the database, web interface and admin page built in. It's also a Go client library for building Nostr apps.

![The GRAIN dashboard, with a live event stream, storage and the top event kinds](docs/images/dashboard.webp)

New to Nostr? Start with the [protocol's README](https://github.com/nostr-protocol/nostr#readme).

## Why GRAIN?

### 🛠️ Run it from the browser

Claim the relay with your Nostr key on first run and everything after that is on the admin page. Whitelist, blacklist, rate limits, retention, relay info and the rest of the config are all there. Every admin request is signed by your key, so there's no admin password.

GRAIN keeps a small history of its traffic and charts it. You can see what it accepted, what it rejected and why.

![Traffic on the admin page, with events accepted and rejected per hour](docs/images/traffic.webp)

If you already run Prometheus, turn on `/metrics`. It listens on its own address and never on the relay port.

### 🚧 Decide what gets in

- Whitelist by pubkey, by kind, or by domain. A domain whitelist lets in everyone in its `.well-known/nostr.json`
- Ban words outright, or give temporary bans that turn permanent after enough offenses
- Import bans from Nostr mute lists (kind 10000)
- Rate limit connections, events and queries, with separate limits per kind
- Purge old events by age and kind, and keep your whitelisted users' events forever

### 🔄 Keep your users' history

GRAIN speaks [NIP-77](https://github.com/nostr-protocol/nips/blob/master/77.md), so clients and other relays can sync with it without downloading what they already have. Turn on user sync and it pulls your users' events from the relays they write to.

![User sync settings on the admin page](docs/images/user-sync.webp)

### 🔒 Private messages stay private

Gift wraps ([NIP-17](https://github.com/nostr-protocol/nips/blob/master/17.md)) are only served to the person they're addressed to, after they authenticate. Nobody else can fetch, count or sync them. This is always on.

### ⚡ Fast and small

GRAIN stores events in [my fork of nostrdb](https://github.com/0ceanSlim/nostrdb), embedded in the binary, so there's no database to install.

[Upstream nostrdb](https://github.com/damus-io/nostrdb) can't delete an event from a live database. The fork can, and a relay needs that. Deleted and purged events are actually gone, and a new profile or follow list replaces the old one.

Measured on v0.9.0:

| Test | Result |
| --- | --- |
| First event of a 50-note query, 10,000 notes stored | 0.13 ms |
| Counting 200,000 notes | 24 ms |
| Memory with 1,000 idle connections | 68 MB |

A public [relay bench](https://0ceanslim.github.io/nostr-relay-bench/) runs GRAIN and other relays through the same tests every week.

### 📦 Your data moves with you

`grain --export` writes every event as JSON lines while the relay keeps running, and `grain --import` reads them back. [Backup, moving and upgrading](docs/installation.md#backup-moving-and-upgrading) has the steps.

### Supported NIPs

| NIP | What it does |
| --- | --- |
| [01](https://github.com/nostr-protocol/nips/blob/master/01.md) | Events, filters and subscriptions |
| [09](https://github.com/nostr-protocol/nips/blob/master/09.md) | Deletion requests |
| [11](https://github.com/nostr-protocol/nips/blob/master/11.md) | Relay information |
| [40](https://github.com/nostr-protocol/nips/blob/master/40.md) | Expiring events |
| [42](https://github.com/nostr-protocol/nips/blob/master/42.md) | Client authentication |
| [45](https://github.com/nostr-protocol/nips/blob/master/45.md) | Counts |
| [50](https://github.com/nostr-protocol/nips/blob/master/50.md) | Full-text search |
| [70](https://github.com/nostr-protocol/nips/blob/master/70.md) | Protected events |
| [77](https://github.com/nostr-protocol/nips/blob/master/77.md) | Negentropy sync |
| [86](https://github.com/nostr-protocol/nips/blob/master/86.md) | Relay management API |

## Web Interface

The dashboard is also a working Nostr client, built on the Go library below. Sign in with a browser extension, Amber, a bunker or an encrypted key. You can search, open profiles and events, edit your own profile and manage your relay lists. It installs as an app on your phone.

It comes in seven themes.

![Six of the themes: Grain, Dark, Light, Midnight, Solar and Candy](docs/images/themes.webp)

## Installation

### Quick Start

1. **Download the latest release** for your system from the [releases page](https://github.com/0ceanslim/grain/releases). There are builds for Linux and macOS on x86_64 and ARM64, and Windows on x86_64
2. **Run it** with `./grain` (Linux and macOS) or `grain.exe` (Windows)
3. **Open** `http://localhost:8181` and claim the relay with your Nostr key

The first run creates the config files and database in your data directory:

- **Linux**: `~/.grain/`
- **macOS**: `~/Library/Application Support/grain/`
- **Windows**: `%APPDATA%\grain\`

Use `--data-dir <path>` or the `GRAIN_DATA_DIR` environment variable to put it somewhere else.

### Other ways to install

- <img src="https://www.docker.com/app/uploads/2024/02/cropped-docker-logo-favicon-32x32.png" width="20"/> **[Docker](docs/docker/readme.md)**
- <img src="https://go.dev/images/favicon-gopher.svg" width="16"/> **[From source](docs/installation.md#method-2-building-from-source)** with Go 1.23+ and a C compiler
- **[As a service](docs/installation.md#service-installation)** with systemd, launchd or NSSM

## Configuration

Everything can be edited on the admin page or in four files:

- `config.yml` - Server, database, limits, retention, sync and metrics
- `whitelist.yml` - Allowed users, domains and kinds
- `blacklist.yml` - Banned words and pubkeys, and how bans escalate
- `relay_metadata.json` - Public relay information ([NIP-11](https://github.com/nostr-protocol/nips/blob/master/11.md))

GRAIN picks up edits to these files without a manual restart, except the database's maximum size.

**📖 Every option is in the [Configuration Documentation](docs/configuration.md)**

## 🌾 Wheat Relay Status
[![Wheat Status](https://img.shields.io/badge/dynamic/yaml?url=https%3A%2F%2Fraw.githubusercontent.com%2F0ceanSlim%2Fupptime%2FHEAD%2Fhistory%2Fwheat.yml&query=%24.status&label=Status&logo=statuspage)](https://0ceanSlim.github.io/upptime/history/wheat)
[![24h Uptime](https://img.shields.io/endpoint?url=https%3A%2F%2Fraw.githubusercontent.com%2F0ceanSlim%2Fupptime%2FHEAD%2Fapi%2Fwheat%2Fuptime-day.json)](https://0ceanSlim.github.io/upptime/history/wheat)
[![Overall Uptime](https://img.shields.io/endpoint?url=https%3A%2F%2Fraw.githubusercontent.com%2F0ceanSlim%2Fupptime%2FHEAD%2Fapi%2Fwheat%2Fuptime.json)](https://0ceanSlim.github.io/upptime/history/wheat)
[![Response Time](https://img.shields.io/endpoint?url=https%3A%2F%2Fraw.githubusercontent.com%2F0ceanSlim%2Fupptime%2FHEAD%2Fapi%2Fwheat%2Fresponse-time.json)](https://0ceanSlim.github.io/upptime/history/wheat)

**Development Relay**: `wss://wheat.oslim.dev`

[📊 **View Detailed Status & Historical Data**](https://0ceanSlim.github.io/upptime/history/wheat)

[**wheat.oslim.dev**](https://wheat.oslim.dev) is my own relay and where I test GRAIN. It often runs unreleased versions, so expect a bug now and then.

Anyone can read from it and write to it. Events from users who aren't whitelisted get deleted periodically. You can get whitelisted by paying for an [oslim.dev](https://oslim.dev/nostr-verified) [NIP-05](https://github.com/nostr-protocol/nips/blob/master/05.md).

*Status monitoring powered by [Upptime](https://github.com/upptime/upptime)*

## Using GRAIN as a Go Library

The client library finds the right relays for you. It reads from the relays an author writes to, and publishes to yours and to the inboxes of anyone you mention.

```go
package main

import (
	"context"
	"fmt"
	"time"

	"github.com/0ceanslim/grain/client/core"
	nostr "github.com/0ceanslim/grain/server/types"
)

func main() {
	// The client owns a shared, outbox-routed relay pool.
	client := core.NewClient(core.DefaultConfig())
	ctx := context.Background()

	// Read-only: fetch a user's notes from THEIR outbox relays, no signer needed.
	author := "author-pubkey-hex"
	notes := client.NewUserContext(author).FetchNotes(ctx, author, core.WithLimit(20))
	fmt.Printf("fetched %d notes\n", len(notes))

	// Publishing: attach a signer. The outbox model routes the event to your write
	// relays (and any mentioned recipient's inbox), no relay list needed.
	signer, _ := core.NewEventSigner("your-private-key-hex")
	uc := client.NewUserContext(signer.PublicKey(), core.WithSigner(signer))

	note := &nostr.Event{Kind: 1, Content: "Hello Nostr!", CreatedAt: time.Now().Unix()}
	results, _ := uc.SignAndPublish(ctx, note)
	fmt.Printf("published to %d relays\n", len(results))
}
```

**📖 The [Client Library Guide](docs/client-library-guide.md) covers connections, subscriptions, signing, AUTH and media servers.**

## 📚 Documentation

Everything is in **[`docs/`](docs/readme.md)**:

- **Operators**: [installation](docs/installation.md) · [configuration](docs/configuration.md) · [Docker](docs/docker/readme.md)
- **Library developers**: [client library guide](docs/client-library-guide.md) · [HTTP API](docs/api.md)
- **Contributors**: [development](docs/development/readme.md) · [testing](tests/readme.md)

Every running relay also serves its own API docs at `/api/docs`. Here's [wheat's](https://wheat.oslim.dev/api/docs).

## Contributing

I welcome contributions, bug reports and feature requests. Start with the [development guide](docs/development/readme.md), [open an issue](https://github.com/0ceanslim/grain/issues), or look at the [roadmap](ROADMAP.md) to see what's next.

## License

MIT. See the [LICENSE](license) file.

---

made with 💦 by [OceanSlim](https://njump.me/npub1zmc6qyqdfnllhnzzxr5wpepfpnzcf8q6m3jdveflmgruqvd3qa9sjv7f60)

_Reliable infrastructure for the decentralized web._
