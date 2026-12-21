package server

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/0ceanslim/grain/client/connection"
	"github.com/0ceanslim/grain/client/core"
	"github.com/0ceanslim/grain/config"
	cfgType "github.com/0ceanslim/grain/config/types"
	"github.com/0ceanslim/grain/server/db/nostrdb"
	"github.com/0ceanslim/grain/server/handlers"
	"github.com/0ceanslim/grain/server/metrics"
	"github.com/0ceanslim/grain/server/negentropy"
	nostr "github.com/0ceanslim/grain/server/types"
	"github.com/0ceanslim/grain/server/usersync"
	"github.com/0ceanslim/grain/server/utils"
)

const syncFetchTimeout = 30 * time.Second

// startUserSync runs user sync (#47) for this server instance when it's
// enabled. Authors who post here become candidates on a relay with an
// empty whitelist.
func startUserSync(ctx context.Context, cfg *cfgType.ServerConfig, db *nostrdb.NDB) {
	if !cfg.UserSync.Enabled {
		return
	}
	s := usersync.New(usersync.Options{
		Config: cfg.UserSync,
		Whitelisted: func() []string {
			return config.GetPubkeyCache().GetWhitelistedPubkeys()
		},
		PurgeFloor: func(pk string) (time.Time, bool) {
			ep := cfg.EventPurge
			if !ep.Enabled || ep.KeepIntervalHours <= 0 {
				return time.Time{}, false
			}
			if ep.ExcludeWhitelisted && config.GetPubkeyCache().IsWhitelisted(pk) {
				return time.Time{}, false
			}
			return time.Now().Add(-time.Duration(ep.KeepIntervalHours) * time.Hour),
				!ep.PurgeByCategory["replaceable"]
		},
		SelfURL:     cfg.Auth.RelayURL,
		VerifyNIP05: utils.VerifyNIP05,
	}, syncRemote{}, syncLocal{db: db})

	prev := handlers.OnEventStored
	handlers.OnEventStored = func(evt nostr.Event) {
		if prev != nil {
			prev(evt)
		}
		s.Seen(evt.PubKey)
	}
	go s.Run(ctx)
}

// syncRemote reaches users' relays through the shared client pool.
type syncRemote struct{}

func (syncRemote) OutboxRelays(pk string) []string {
	cc := connection.GetCoreClient()
	if cc == nil {
		return nil
	}
	if ur := cc.ResolveRelays(pk); ur != nil {
		return ur.Outbox
	}
	return nil
}

type negSession struct{ *core.NegSession }

func (n negSession) Replies() <-chan core.NegReply { return n.NegSession.Replies }

func (syncRemote) NegOpen(relay string, f nostr.Filter, msg string) (usersync.NegSession, error) {
	cc := connection.GetCoreClient()
	if cc == nil {
		return nil, errors.New("client not running")
	}
	s, err := cc.NegOpen(relay, f, msg)
	if err != nil {
		return nil, err
	}
	return negSession{s}, nil
}

func (syncRemote) Fetch(ctx context.Context, relay string, f nostr.Filter) []*nostr.Event {
	cc := connection.GetCoreClient()
	if cc == nil {
		return nil
	}
	return cc.QueryEvents(ctx, f, []string{relay}, core.WithTimeout(syncFetchTimeout))
}

func (syncRemote) Publish(ctx context.Context, relay string, evt *nostr.Event) error {
	cc := connection.GetCoreClient()
	if cc == nil {
		return errors.New("client not running")
	}
	res, err := cc.PublishEvent(ctx, evt, []string{relay})
	if err != nil {
		return err
	}
	for _, r := range res {
		if r.Success && r.Accepted {
			metrics.SyncPushed()
			return nil
		}
		if r.Reason != "" {
			return errors.New(r.Reason)
		}
		if r.Error != nil {
			return r.Error
		}
	}
	return fmt.Errorf("not accepted by %s", relay)
}

// Profile prefers the stored kind 0, then asks the index relays.
func (syncRemote) Profile(ctx context.Context, pk string) *nostr.Event {
	if db := nostrdb.GetDB(); db != nil {
		one := 1
		evs, err := db.Query([]nostr.Filter{{Authors: []string{pk}, Kinds: []int{0}, Limit: &one}}, 1)
		if err == nil && len(evs) > 0 {
			return &evs[0]
		}
	}
	cc := connection.GetCoreClient()
	if cc == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, syncFetchTimeout)
	defer cancel()
	p, err := cc.GetUserProfile(ctx, pk, nil)
	if err != nil {
		return nil
	}
	return p
}

// syncLocal is this relay's nostrdb.
type syncLocal struct{ db *nostrdb.NDB }

func (l syncLocal) Items(f nostr.Filter, max int) ([]negentropy.Item, error) {
	// The relay itself is the reader: nothing is hidden from it.
	return l.db.NegentropyItems(f, max, time.Now().Unix(), nil, "")
}

func (l syncLocal) Events(ids []string) []nostr.Event {
	evs, err := l.db.Query([]nostr.Filter{{IDs: ids}}, len(ids))
	if err != nil {
		return nil
	}
	return evs
}

func (l syncLocal) Store(ctx context.Context, evt nostr.Event) error {
	err := handlers.StoreSynced(ctx, evt)
	if errors.Is(err, handlers.ErrSyncedDuplicate) {
		return usersync.ErrDuplicate
	}
	if err == nil {
		metrics.SyncPulled()
	}
	return err
}
