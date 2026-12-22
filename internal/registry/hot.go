package registry

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/policy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
)

// HotResult says what Hot or Release did.
type HotResult string

const (
	HotSet       HotResult = "hot"       // now in tier A, and kept there
	HotReleased  HotResult = "released"  // back to its own kind and tier
	HotUnchanged HotResult = "unchanged" // already so
	HotUnlisted  HotResult = "unlisted"  // not a listed channel: nothing is added
	HotOverCap   HotResult = "over_cap"  // as many hot channels as allowed: left as it was
)

// Hot keeps a listed channel in tier A, as a core channel, until Release:
// the weekly tiers task, a list import and "channels set" then only change
// what it goes back to. At most max listed channels are hot. Nothing it
// returns or logs names the channel: which accounts clients watch is
// confidential.
func Hot(ctx context.Context, pool *pgxpool.Pool, channelID string, max int) (HotResult, error) {
	res := HotUnchanged
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		var kind, tier, status string
		var hot bool
		err := tx.QueryRow(ctx, `SELECT kind, tier, status, EXISTS (SELECT 1 FROM hot_channels h WHERE h.channel_id = c.id)
			FROM channels c WHERE id = $1 FOR UPDATE`, channelID).Scan(&kind, &tier, &status, &hot)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && status != "listed" {
			res = HotUnlisted
			return nil
		}
		if err != nil {
			return err
		}
		if hot && kind == Core && tier == string(policy.A) {
			return nil
		}
		if !hot {
			var n int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM hot_channels h JOIN channels c ON c.id = h.channel_id
				WHERE c.status = 'listed'`).Scan(&n); err != nil {
				return err
			}
			if n >= max {
				res = HotOverCap
				return nil
			}
			if _, err := tx.Exec(ctx, `INSERT INTO hot_channels (channel_id, kind, tier) VALUES ($1, $2, $3)`,
				channelID, kind, tier); err != nil {
				return err
			}
		}
		res = HotSet
		if _, err := tx.Exec(ctx, `UPDATE channels SET kind = $2, tier = $3 WHERE id = $1`, channelID, Core, string(policy.A)); err != nil {
			return err
		}
		if err := schedule(ctx, tx, channelID, Core, policy.A); err != nil {
			return err
		}
		// Its waiting jobs were due at its old tier's intervals (a week or
		// more for tiers C and D): the feed is read now, the rest within a
		// hot channel's intervals. Posts are detection here, so P0 (D-052).
		now := time.Now()
		for _, j := range []struct {
			kind string
			prio int
			due  time.Time
		}{
			{queue.KindRSS, queue.P0, now},
			{queue.KindTabs, queue.P0, now.Add(policy.HotTabCheck)},
			{queue.KindChannel, queue.P2, now.Add(policy.ChannelSnapshot(policy.A))},
			{queue.KindPosts, queue.P0, now.Add(policy.HotPosts)},
		} {
			if err := queue.Put(ctx, tx, j.kind, channelID, channelID, j.prio, j.due); err != nil {
				return err
			}
		}
		return hotComments(ctx, tx, channelID, now)
	})
	if err != nil {
		return "", err
	}
	return res, nil
}

// hotComments moves the waiting comment scans of a newly hot channel's
// young videos and posts up to a hot channel's intervals.
func hotComments(ctx context.Context, q db.Querier, channelID string, now time.Time) error {
	rows, err := q.Query(ctx, `SELECT s.kind, v.id, COALESCE(v.published_at, v.first_seen)
		FROM videos v JOIN schedule s ON s.kind = $2 AND s.entity_id = v.id
		WHERE v.channel_id = $1 AND COALESCE(v.published_at, v.first_seen) > $4
		UNION ALL
		SELECT s.kind, p.id, COALESCE(p.published_at, p.first_seen)
		FROM posts p JOIN schedule s ON s.kind = $3 AND s.entity_id = p.id
		WHERE p.channel_id = $1 AND COALESCE(p.published_at, p.first_seen) > $4`,
		channelID, queue.KindComments, queue.KindPostComments, now.Add(-policy.HotCommentsFor))
	if err != nil {
		return err
	}
	type scan struct {
		kind, id  string
		published time.Time
	}
	var young []scan
	for rows.Next() {
		var x scan
		if err := rows.Scan(&x.kind, &x.id, &x.published); err != nil {
			rows.Close()
			return err
		}
		young = append(young, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, x := range young {
		if err := queue.Put(ctx, q, x.kind, x.id, channelID, queue.P1, now.Add(policy.HotCommentScan(now.Sub(x.published)))); err != nil {
			return err
		}
	}
	return nil
}

// Release ends Hot: the channel goes back to its own kind and tier, and the
// weekly tiers task decides again.
func Release(ctx context.Context, pool *pgxpool.Pool, channelID string) (HotResult, error) {
	res := HotUnchanged
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		var status string
		err := tx.QueryRow(ctx, `SELECT status FROM channels WHERE id = $1 FOR UPDATE`, channelID).Scan(&status)
		if errors.Is(err, pgx.ErrNoRows) {
			res = HotUnlisted
			return nil
		}
		if err != nil {
			return err
		}
		if status != "listed" {
			res = HotUnlisted
		}
		var kind, tier string
		err = tx.QueryRow(ctx, `DELETE FROM hot_channels WHERE channel_id = $1 RETURNING kind, tier`, channelID).Scan(&kind, &tier)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE channels SET kind = $2, tier = $3 WHERE id = $1`, channelID, kind, tier); err != nil {
			return err
		}
		if status != "listed" {
			return nil
		}
		res = HotReleased
		return schedule(ctx, tx, channelID, kind, policy.Tier(tier))
	})
	if err != nil {
		return "", err
	}
	return res, nil
}
