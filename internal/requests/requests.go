// Package requests reads the platform's account requests
// (registry.account_request.v1, contracts registry/v1), while the relay
// holds the lease. The account registry asks a collector to keep the
// accounts clients watch in its hot tier (D-088: "checked hourly", alerts
// "within 60 minutes of posting"):
//   - ACTION_UPDATE with TIER_HOT: a listed channel is kept in tier A
//     (registry.Hot) until it is released, up to a cap;
//   - ACTION_UPDATE with TIER_UNSPECIFIED: it is released (registry.Release)
//     and the weekly tiers task decides again;
//   - a channel yts doesn't collect is passed over: nothing is added;
//   - every other action and tier is counted and passed over.
//
// The same request comes every day for every hot channel; a repeat changes
// nothing. Which accounts clients watch is confidential: nothing logged or
// measured names a channel, counts only.
package requests

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	registryv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/registry/v1"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/found"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/metrics"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/registry"
)

// Topic is the account registry's request topic, keyed by platform and
// account reference.
const Topic = "registry.account_request.v1"

// DefaultGroup is yts's consumer group on it.
const DefaultGroup = "yts-requests"

// DefaultMaxHot is how many channels may be hot at once.
const DefaultMaxHot = 300

// Platform is yts's platform code.
const Platform = "yt"

const prefix = Platform + ":account:"

// Consumer reads registry.account_request.v1.
type Consumer struct {
	Pool    *pgxpool.Pool
	MaxHot  int
	Log     *slog.Logger
	Metrics *metrics.Registry // nil: none
}

// Results of one record, besides registry's (hot, released, unchanged,
// unlisted, over_cap).
const (
	Ignored       registry.HotResult = "ignored"        // another action or tier: nothing to do yet
	OtherPlatform registry.HotResult = "other_platform" // not a YouTube account
	Invalid       registry.HotResult = "invalid"        // not a usable request, or no channel ID
)

// Process takes one record.
func (c *Consumer) Process(ctx context.Context, r *kgo.Record) (registry.HotResult, error) {
	var m registryv1.AccountRequest
	if len(r.Value) == 0 || proto.Unmarshal(r.Value, &m) != nil {
		return Invalid, nil
	}
	if m.GetPlatform() != Platform {
		return OtherPlatform, nil
	}
	hot := m.GetTier() == registryv1.Tier_TIER_HOT
	if m.GetAction() != registryv1.Action_ACTION_UPDATE || !hot && m.GetTier() != registryv1.Tier_TIER_UNSPECIFIED {
		return Ignored, nil
	}
	id, ok := strings.CutPrefix(m.GetAccount().GetId(), prefix)
	if !ok && m.GetAccount().GetId() == "" {
		id = m.GetAccount().GetNativeId()
	}
	if !found.IsChannelID(id) {
		return Invalid, nil
	}
	if hot {
		return registry.Hot(ctx, c.Pool, id, c.MaxHot)
	}
	return registry.Release(ctx, c.Pool, id)
}

// Consume reads until ctx ends or a request can't be kept (then it returns
// the error without committing, and the caller starts a new client, which
// reads from the last commit). Offsets are committed after each batch.
func (c *Consumer) Consume(ctx context.Context, cl *kgo.Client) error {
	for ctx.Err() == nil {
		fetches := cl.PollFetches(ctx)
		if ctx.Err() != nil {
			return nil
		}
		fetches.EachError(func(topic string, p int32, err error) {
			c.Log.Warn("reading the account requests", "topic", topic, "partition", p, "err", err)
		})
		var procErr error
		counts := map[registry.HotResult]int{}
		fetches.EachRecord(func(r *kgo.Record) {
			if procErr != nil {
				return
			}
			res, err := c.Process(ctx, r)
			if err != nil {
				procErr = fmt.Errorf("account requests: %w", err)
				return
			}
			counts[res]++
		})
		if procErr != nil {
			return procErr
		}
		total := 0
		for res, n := range counts {
			total += n
			if c.Metrics != nil {
				c.Metrics.Add("yt_account_requests_total", "Account requests read from registry.account_request.v1, by what was done with them",
					map[string]string{"result": string(res)}, float64(n))
			}
		}
		if total > counts[OtherPlatform] {
			c.Log.Info("account requests read", "hot", counts[registry.HotSet], "released", counts[registry.HotReleased],
				"unchanged", counts[registry.HotUnchanged], "unlisted", counts[registry.HotUnlisted],
				"over_cap", counts[registry.HotOverCap], "ignored", counts[Ignored], "invalid", counts[Invalid])
		}
		if err := cl.CommitUncommittedOffsets(ctx); err != nil && ctx.Err() == nil {
			return fmt.Errorf("account requests: committing: %w", err)
		}
	}
	return nil
}

// Run reads with clients from newClient until ctx ends, starting again 30
// seconds after a failure.
func (c *Consumer) Run(ctx context.Context, newClient func() (*kgo.Client, error)) {
	if c.Metrics != nil {
		c.Metrics.Set("yt_hot_channels_cap", "The most channels that may be kept in tier A for clients at once (yt_hot_channels)",
			nil, float64(c.MaxHot))
	}
	for ctx.Err() == nil {
		cl, err := newClient()
		if err == nil {
			err = c.Consume(ctx, cl)
			cl.Close()
		}
		if err != nil && ctx.Err() == nil {
			c.Log.Warn("reading the account requests failed; starting again", "err", err)
			select {
			case <-ctx.Done():
			case <-time.After(30 * time.Second):
			}
		}
	}
}
