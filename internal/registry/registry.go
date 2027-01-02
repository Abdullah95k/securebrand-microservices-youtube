// Package registry is the channel list (plan §8.2): which channels are
// collected, as core or mention channels, in which tier. Adding a channel
// schedules its jobs; unlisting removes them (its stored data is kept,
// D26). A channel on the suppression list (erased) cannot be added again
// unless an admin lifts the suppression with a reason.
package registry

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/policy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/privacy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
)

// ErrSuppressed: the channel was erased.
var ErrSuppressed = errors.New("registry: this channel was erased and is on the suppression list; " +
	"lift the suppression first (with a reason) if it really must come back")

// Kinds of listed channels.
const (
	Core    = "core"
	Mention = "mention"
)

// Who added a channel. A mention channel added by discovery moves to core
// once enough of its uploads relate to Iraq (discovery.MentionToCore); the
// others stay as they were added.
const (
	ByAdmin     = "admin"
	BySeed      = "seed"
	ByDiscovery = "discovery"
)

// Input is a channel to add, as you would type it.
type Input struct {
	Input   string // @handle, channel URL or UC… ID
	Kind    string // Core or Mention
	Tier    policy.Tier
	AddedBy string // ByAdmin when empty
	Reason  string
	// Ranked: AddInput's channel isn't listed once it is resolved; it waits
	// in discovery's ranking (discovery.Enlist). List itself ignores it.
	Ranked bool
}

func (in *Input) check() error {
	in.Input = strings.TrimSpace(in.Input)
	if in.Input == "" {
		return errors.New("registry: empty channel")
	}
	if in.Kind == "" {
		in.Kind = Core
	}
	if in.Kind != Core && in.Kind != Mention {
		return fmt.Errorf("registry: kind %q is not core or mention", in.Kind)
	}
	if in.Tier == "" {
		in.Tier = policy.C
		if in.Kind == Mention {
			in.Tier = policy.M
		}
	}
	if !in.Tier.Valid() {
		return fmt.Errorf("registry: tier %q", in.Tier)
	}
	if in.Kind == Mention && in.Tier != policy.M || in.Kind == Core && in.Tier == policy.M {
		return errors.New("registry: mention channels are tier M, and only they are")
	}
	switch in.AddedBy {
	case "":
		in.AddedBy = ByAdmin
	case ByAdmin, BySeed, ByDiscovery:
	default:
		return fmt.Errorf("registry: added by %q is not %s, %s or %s", in.AddedBy, ByAdmin, BySeed, ByDiscovery)
	}
	return nil
}

// AddInput records the input and queues a job that resolves it to a
// channel ID and lists the channel (Ranked: puts it into the ranking).
func AddInput(ctx context.Context, q db.Querier, in Input) error {
	if err := in.check(); err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `INSERT INTO channel_inputs (input, kind, tier, added_by, reason, ranked) VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (input) DO UPDATE SET kind = EXCLUDED.kind, tier = EXCLUDED.tier, added_by = EXCLUDED.added_by,
			reason = EXCLUDED.reason, ranked = EXCLUDED.ranked, error = NULL`,
		in.Input, in.Kind, string(in.Tier), in.AddedBy, in.Reason, in.Ranked); err != nil {
		return err
	}
	return queue.Now(ctx, q, queue.KindResolve, in.Input, "", queue.P0)
}

// PendingInput is what the resolve job needs.
func PendingInput(ctx context.Context, q db.Querier, input string) (Input, error) {
	in := Input{Input: input}
	var tier string
	var reason *string
	err := q.QueryRow(ctx, `SELECT kind, tier, added_by, reason, ranked FROM channel_inputs WHERE input = $1`, input).
		Scan(&in.Kind, &tier, &in.AddedBy, &reason, &in.Ranked)
	if reason != nil {
		in.Reason = *reason
	}
	in.Tier = policy.Tier(tier)
	return in, err
}

// InputResolved records the outcome of a resolve job.
func InputResolved(ctx context.Context, q db.Querier, input, channelID string, cause error) error {
	if cause != nil {
		_, err := q.Exec(ctx, `UPDATE channel_inputs SET error = left($2, 300) WHERE input = $1`, input, cause.Error())
		return err
	}
	_, err := q.Exec(ctx, `UPDATE channel_inputs SET channel_id = $2, resolved_at = now(), error = NULL WHERE input = $1`, input, channelID)
	return err
}

// List puts a resolved channel on the list and schedules its jobs. It is
// also how discovery adds channels. A channel already listed gets the new
// kind and tier, and keeps who added it; but one listed as core stays as it
// is when the input says mention (the owner, 23 December: an import must not
// take a channel out of full collection; Set does, by hand).
func List(ctx context.Context, q db.Querier, sup *privacy.Suppressor, channelID string, in Input) error {
	if err := in.check(); err != nil {
		return err
	}
	if !strings.HasPrefix(channelID, "UC") {
		return fmt.Errorf("registry: %q is not a channel ID", channelID)
	}
	if sup != nil && sup.Suppressed(privacy.Channel, channelID) {
		return ErrSuppressed
	}
	var handle *string
	if strings.HasPrefix(in.Input, "@") {
		handle = &in.Input
	}
	// A hot channel (Hot) stays core, in tier A; the new kind and tier are
	// what it goes back to, and the same rule holds there.
	var kind, tier string
	if err := q.QueryRow(ctx, `WITH hot AS (UPDATE hot_channels SET
				tier = CASE WHEN kind = 'core' AND $3::text = 'mention' THEN tier ELSE $4::text END,
				kind = CASE WHEN kind = 'core' THEN 'core' ELSE $3::text END
			WHERE channel_id = $1 RETURNING 1)
		INSERT INTO channels (id, handle, kind, tier, status, added_by, added_reason)
		VALUES ($1, $2, CASE WHEN EXISTS (SELECT 1 FROM hot) THEN 'core' ELSE $3::text END,
			CASE WHEN EXISTS (SELECT 1 FROM hot) THEN 'A' ELSE $4::text END, 'listed', $5, $6)
		ON CONFLICT (id) DO UPDATE SET status = 'listed', handle = COALESCE(channels.handle, EXCLUDED.handle),
			kind = CASE WHEN `+keepsCore+` THEN channels.kind ELSE EXCLUDED.kind END,
			tier = CASE WHEN `+keepsCore+` THEN channels.tier ELSE EXCLUDED.tier END,
			added_reason = CASE WHEN `+keepsCore+` THEN channels.added_reason
				ELSE COALESCE(EXCLUDED.added_reason, channels.added_reason) END
		RETURNING kind, tier`,
		channelID, handle, in.Kind, string(in.Tier), in.AddedBy, nullIfEmpty(in.Reason)).Scan(&kind, &tier); err != nil {
		return err
	}
	return schedule(ctx, q, channelID, kind, policy.Tier(tier))
}

// keepsCore (in List's upsert): the channel is collected in full, and the
// input would make it a mention channel.
const keepsCore = `channels.status = 'listed' AND channels.kind = 'core' AND EXCLUDED.kind = 'mention'`

func nullIfEmpty(s string) *string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return &s
}

// schedule makes sure a listed channel has its recurring jobs. New rows
// start now (backfill before regular tab checks); existing rows keep their
// times. Feed and tab checks find new uploads, so they run at P0 with the
// new videos they find (the owner, D-052, 11 November: at P2 they waited
// hours behind refreshes).
func schedule(ctx context.Context, q db.Querier, channelID, kind string, tier policy.Tier) error {
	type job struct {
		kind string
		prio int
		due  time.Time
	}
	now := time.Now()
	jobs := []job{
		{queue.KindChannel, queue.P2, now},
		{queue.KindRSS, queue.P0, now},
		{queue.KindPosts, queue.P2, now},
		{queue.KindPlaylists, queue.P3, now},
	}
	if kind == Core {
		var done *time.Time
		if err := q.QueryRow(ctx, `SELECT backfill_done_at FROM channels WHERE id = $1`, channelID).Scan(&done); err != nil {
			return err
		}
		if done == nil {
			jobs = append(jobs, job{queue.KindBackfill, queue.P3, now})
		}
		jobs = append(jobs, job{queue.KindTabs, queue.P0, now.Add(policy.TabCheck(tier))})
	} else {
		// Mention channels have no tab checks or backfill.
		for _, k := range []string{queue.KindTabs, queue.KindBackfill} {
			if err := queue.Remove(ctx, q, k, channelID); err != nil {
				return err
			}
		}
	}
	for _, j := range jobs {
		if _, err := queue.Ensure(ctx, q, j.kind, channelID, channelID, j.prio, j.due); err != nil {
			return err
		}
	}
	return nil
}

// Channel is one row of the list.
type Channel struct {
	ID          string
	Handle      string
	Title       string
	Kind        string
	Tier        policy.Tier
	Status      string
	AddedBy     string
	FirstSeen   time.Time
	LastChecked *time.Time
	Score       *float64 // the channel score (core channels; package discovery)
}

// Channels returns the channels with the given status ("" = all), largest
// tiers first.
func Channels(ctx context.Context, q db.Querier, status string) ([]Channel, error) {
	rows, err := q.Query(ctx, `SELECT id, COALESCE(handle, ''), COALESCE(title, ''), kind, tier, status, added_by, first_seen, last_checked, score
		FROM channels WHERE ($1 = '' OR status = $1) ORDER BY tier, id`, status)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Channel, error) {
		var c Channel
		var tier string
		err := r.Scan(&c.ID, &c.Handle, &c.Title, &c.Kind, &tier, &c.Status, &c.AddedBy, &c.FirstSeen, &c.LastChecked, &c.Score)
		c.Tier = policy.Tier(tier)
		return c, err
	})
}

// Get returns one channel.
func Get(ctx context.Context, q db.Querier, id string) (Channel, error) {
	all, err := q.Query(ctx, `SELECT id, COALESCE(handle, ''), COALESCE(title, ''), kind, tier, status, added_by, first_seen, last_checked, score
		FROM channels WHERE id = $1`, id)
	if err != nil {
		return Channel{}, err
	}
	return pgx.CollectExactlyOneRow(all, func(r pgx.CollectableRow) (Channel, error) {
		var c Channel
		var tier string
		err := r.Scan(&c.ID, &c.Handle, &c.Title, &c.Kind, &tier, &c.Status, &c.AddedBy, &c.FirstSeen, &c.LastChecked, &c.Score)
		c.Tier = policy.Tier(tier)
		return c, err
	})
}

// Set changes a listed channel's kind and tier by hand and adjusts its
// jobs. A hot channel (Hot) stays in tier A and takes them once released.
func Set(ctx context.Context, q db.Querier, id, kind string, tier policy.Tier) error {
	in := Input{Input: id, Kind: kind, Tier: tier}
	if err := in.check(); err != nil {
		return err
	}
	var nowKind, nowTier string
	err := q.QueryRow(ctx, `WITH hot AS (UPDATE hot_channels SET kind = $2::text, tier = $3::text WHERE channel_id = $1 RETURNING 1)
		UPDATE channels SET kind = CASE WHEN EXISTS (SELECT 1 FROM hot) THEN 'core' ELSE $2::text END,
			tier = CASE WHEN EXISTS (SELECT 1 FROM hot) THEN 'A' ELSE $3::text END, tier_manual = true
		WHERE id = $1 AND status = 'listed' RETURNING kind, tier`,
		id, in.Kind, string(in.Tier)).Scan(&nowKind, &nowTier)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("registry: %s is not a listed channel", id)
	}
	if err != nil {
		return err
	}
	return schedule(ctx, q, id, nowKind, policy.Tier(nowTier))
}

// OnlyMatching takes a channel that discovery found out of full collection:
// from now on only what matches the keywords is collected of it, as for a
// channel admitted that way (discovery.Shares decides it). What is stored
// stays. Its tab checks go, and so do the checks of its videos and posts that
// don't match; a stream that is running or about to start ends by its own.
// Should the channel move up again, its past uploads are read again, for
// what was missed meanwhile. One that the owner added, that was set by hand
// or that is hot stays as it is. It reports whether the channel changed.
func OnlyMatching(ctx context.Context, q db.Querier, id string) (bool, error) {
	tag, err := q.Exec(ctx, `UPDATE channels SET kind = 'mention', tier = 'M', score = NULL, backfill_until = NULL, backfill_done_at = NULL
		WHERE id = $1 AND status = 'listed' AND kind = 'core' AND added_by = 'discovery' AND NOT tier_manual
			AND NOT EXISTS (SELECT 1 FROM hot_channels WHERE channel_id = $1)`, id)
	if err != nil || tag.RowsAffected() == 0 {
		return false, err
	}
	if _, err := q.Exec(ctx, `DELETE FROM schedule s WHERE s.channel_id = $1 AND (
			s.kind IN ($2, $3, $4) AND EXISTS (SELECT 1 FROM videos v WHERE v.id = s.entity_id AND NOT v.relevant
				AND COALESCE(v.live_status, 'none') NOT IN ('live', 'upcoming'))
			OR s.kind = $5 AND EXISTS (SELECT 1 FROM posts p WHERE p.id = s.entity_id AND NOT p.relevant))`,
		id, queue.KindVideo, queue.KindComments, queue.KindSweep, queue.KindPostComments); err != nil {
		return false, err
	}
	return true, schedule(ctx, q, id, Mention, policy.M)
}

// Unlist stops collecting a channel. Its data stays (D26); its jobs go, and
// it is no longer hot.
func Unlist(ctx context.Context, q db.Querier, id, reason string) error {
	tag, err := q.Exec(ctx, `WITH hot AS (DELETE FROM hot_channels WHERE channel_id = $1 RETURNING kind, tier)
		UPDATE channels SET status = 'dormant', added_reason = COALESCE(NULLIF($2, ''), added_reason),
			kind = COALESCE((SELECT kind FROM hot), kind), tier = COALESCE((SELECT tier FROM hot), tier)
		WHERE id = $1 AND status = 'listed'`, id, reason)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("registry: %s is not a listed channel", id)
	}
	_, err = queue.RemoveChannel(ctx, q, id)
	return err
}

// Rearm gives every listed channel any recurring job it is missing (for
// example after a restore). It returns how many jobs it added.
func Rearm(ctx context.Context, q db.Querier) (int, error) {
	chans, err := Channels(ctx, q, "listed")
	if err != nil {
		return 0, err
	}
	var before, after int
	if err := q.QueryRow(ctx, `SELECT count(*) FROM schedule`).Scan(&before); err != nil {
		return 0, err
	}
	for _, c := range chans {
		if err := schedule(ctx, q, c.ID, c.Kind, c.Tier); err != nil {
			return 0, err
		}
	}
	if err := q.QueryRow(ctx, `SELECT count(*) FROM schedule`).Scan(&after); err != nil {
		return 0, err
	}
	return after - before, nil
}
