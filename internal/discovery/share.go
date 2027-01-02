package discovery

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/iraq"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/registry"
)

// How a channel from abroad comes to be collected in full, and how it goes
// back (the owner's 10%, D-076: "a foreign channel is collected in full once
// at least 10% of its recent videos relate to Iraq; below that it stays as
// now"). MentionToCore goes by the feed's 15 latest uploads at every check.
// That is a new draw of 15 every few days: of a channel with 3 videos in 100
// about Iraq, two fall into the same 15 sooner or later, and nothing brought
// it back. With ShareOn it is measured over a month of uploads instead, for
// both ways (Shares).

// ShareMode is what the daily measure does.
type ShareMode string

// The modes.
const (
	ShareOff   ShareMode = "off"   // no measure
	ShareCount ShareMode = "count" // measured and kept (channel_shares); nothing moves by it
	ShareOn    ShareMode = "on"    // channels move by it, up and back
)

// ParseShareMode reads a mode.
func ParseShareMode(s string) (ShareMode, error) {
	switch m := ShareMode(s); m {
	case ShareOff, ShareCount, ShareOn:
		return m, nil
	}
	return "", fmt.Errorf("%q is not off, count or on", s)
}

const (
	shareWindow  = 28 * 24 * time.Hour // the uploads measured
	shareUploads = 30                  // fewer say too little: the latest 15 decide, as without the measure
	shareLowFor  = 7 * 24 * time.Hour  // under the bar for so long, a channel goes back
	shareStays   = 28 * 24 * time.Hour // one that went back stays at least so long
	shareBackDay = 20                  // most channels that go back in a day, the lowest share first
)

// ErrSharesImplausible: more than half of the channels measured would go
// back. Then something is wrong with the keywords, not with the channels.
var ErrSharesImplausible = errors.New("discovery: more than half of the channels from abroad that are collected in full would go back to " +
	"\"only what matches\"; none did: check the keywords first")

// SharesResult says what a run of Shares found and did, in numbers.
type SharesResult struct {
	Full, Matching int // channels from abroad measured: collected in full, and only what matches
	Low            int // of the full ones, under the bar
	Due            int // of them, long enough to go back
	OwnWords       int // of the full ones, over the bar only through yts's own suggested words
	Ready          int // of the others, over the bar: they can move up
	Up, Back       int // moved (ShareOn)

	// The owner's lists and channels set by hand, collected in full and from
	// abroad: only counted, for the owner. None of them ever moves by this.
	Chosen, ChosenLow, ChosenOwnWords int
}

// share is one channel's measure.
type share struct {
	id, kind, country, own     string
	checked                    []string
	chosen                     bool // in full by the owner's list or by hand: never goes back
	lowSince, backAt           *time.Time
	uploads, matching, without int
}

func (s share) under(matching int) bool { return matching*100 < CoreSharePct*s.uploads }

// Shares measures, once a day, how much of a channel from abroad is about
// Iraq: of its uploads of the last 28 days, 30 at least. Clients' channels
// are never measured, and of those somebody added or set by hand only how
// many are under the bar is counted.
//
// With ShareOn, one of which only what matches is collected moves up at 10%,
// as MentionToCore's may (the owner's lists that were imported as
// discovery's too), but not within 28 days after it went back. One collected
// in full goes back when it stayed under 10% for a week; never one of the
// owner's lists, and never one whose own page ties it to Iraq. What is stored
// stays.
func Shares(ctx context.Context, pool *pgxpool.Pool, mode ShareMode, now time.Time) (SharesResult, error) {
	var res SharesResult
	if mode != ShareCount && mode != ShareOn {
		return res, nil
	}
	all, err := measure(ctx, pool, now)
	if err != nil {
		return res, err
	}
	all = slices.DeleteFunc(all, func(s share) bool {
		if !s.chosen {
			return false
		}
		res.Chosen++
		switch {
		case s.under(s.matching):
			res.ChosenLow++
		case s.under(s.without):
			res.ChosenOwnWords++
		}
		return true
	})
	var up, due []share
	for i, s := range all {
		low := s.under(s.matching)
		if s.kind == registry.Mention {
			res.Matching++
			if !low {
				res.Ready++
				if s.backAt == nil || now.Sub(*s.backAt) >= shareStays {
					up = append(up, s)
				}
			}
			continue
		}
		res.Full++
		switch {
		case !low:
			all[i].lowSince = nil
			if s.under(s.without) {
				res.OwnWords++
			}
			continue
		case s.lowSince == nil:
			all[i].lowSince = &now
		case now.Sub(*s.lowSince) >= shareLowFor:
			due = append(due, s)
		}
		res.Low++
	}
	res.Due = len(due)
	if err := keepShares(ctx, pool, all, now); err != nil || mode != ShareOn {
		return res, err
	}
	for _, s := range up {
		moved, err := moveUp(ctx, pool, s.id, now)
		if err != nil {
			return res, err
		}
		if moved {
			res.Up++
			if _, err := pool.Exec(ctx, `UPDATE channel_shares SET up_at = $2 WHERE channel_id = $1`, s.id, now); err != nil {
				return res, err
			}
		}
	}
	if res.Due > shareBackDay && res.Due*2 > res.Full {
		return res, ErrSharesImplausible
	}
	slices.SortFunc(due, func(a, b share) int {
		return cmp.Or(cmp.Compare(a.matching*b.uploads, b.matching*a.uploads), cmp.Compare(a.id, b.id))
	})
	for _, s := range due[:min(len(due), shareBackDay)] {
		moved := false
		err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			var err error
			if moved, err = registry.OnlyMatching(ctx, tx, s.id); err != nil || !moved {
				return err
			}
			_, err = tx.Exec(ctx, `UPDATE channel_shares SET back_at = $2, low_since = NULL WHERE channel_id = $1`, s.id, now)
			return err
		})
		if err != nil {
			return res, err
		}
		if moved {
			res.Back++
		}
	}
	return res, nil
}

// measure reads the shares of the channels with enough uploads: those that
// can move by them, and the chosen ones in full. A video of a channel
// collected in full counts once its page was read: before, only its title is
// known. Of the others every upload counts, as only the matching ones are
// ever read.
func measure(ctx context.Context, q db.Querier, now time.Time) ([]share, error) {
	rows, err := q.Query(ctx, `WITH own AS MATERIALIZED (
			SELECT COALESCE(array_agg('kw-' || id), '{}') AS ids FROM keywords WHERE source = 'suggestion')
		SELECT c.id, c.kind, COALESCE(c.country, ''), concat_ws(E'\n', c.title, c.description, c.keywords),
			COALESCE(k.relevance_rules, '{}'), c.kind = 'core' AND (c.added_by <> 'discovery' OR c.tier_manual OR k.list_kind IS NOT NULL
				OR EXISTS (SELECT 1 FROM channel_inputs i WHERE i.channel_id = c.id)),
			s.low_since, s.back_at, v.uploads, v.matching, v.without
		FROM own CROSS JOIN channels c LEFT JOIN candidates k ON k.channel_id = c.id LEFT JOIN channel_shares s ON s.channel_id = c.id
		CROSS JOIN LATERAL (SELECT count(*) AS uploads, count(*) FILTER (WHERE v.relevant) AS matching,
				count(*) FILTER (WHERE v.relevant AND NOT v.matched_keywords <@ own.ids) AS without
			FROM videos v WHERE v.channel_id = c.id AND v.published_at > $1 AND v.published_at <= $2
				AND (c.kind = 'mention' OR v.last_checked IS NOT NULL)) v
		WHERE c.status = 'listed' AND (c.kind = 'core' OR c.added_by = 'discovery' AND NOT c.tier_manual)
			AND NOT EXISTS (SELECT 1 FROM hot_channels h WHERE h.channel_id = c.id) AND v.uploads >= $3`, now.Add(-shareWindow), now, shareUploads)
	if err != nil {
		return nil, err
	}
	all, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (share, error) {
		var s share
		err := r.Scan(&s.id, &s.kind, &s.country, &s.own, &s.checked, &s.chosen, &s.lowSince, &s.backAt, &s.uploads, &s.matching, &s.without)
		return s, err
	})
	return slices.DeleteFunc(all, func(s share) bool {
		return s.kind == registry.Core && iraq.OwnPage(s.country, s.own, s.checked)
	}), err
}

// keepShares stores the measures. A channel that isn't measured any more
// (too few uploads, unlisted, set by hand) starts anew when it is again.
func keepShares(ctx context.Context, pool *pgxpool.Pool, all []share, now time.Time) error {
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		var b pgx.Batch
		for _, s := range all {
			b.Queue(`INSERT INTO channel_shares (channel_id, measured_at, uploads, matching, other_words, low_since)
				VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT (channel_id) DO UPDATE SET measured_at = EXCLUDED.measured_at,
					uploads = EXCLUDED.uploads, matching = EXCLUDED.matching, other_words = EXCLUDED.other_words, low_since = EXCLUDED.low_since`,
				s.id, now, s.uploads, s.matching, s.without, s.lowSince)
		}
		b.Queue(`UPDATE channel_shares SET low_since = NULL WHERE measured_at < $1 AND low_since IS NOT NULL`, now)
		return tx.SendBatch(ctx, &b).Close()
	})
}

// monthDecides says whether the month's uploads decide about a channel and
// not the feed's latest 15: there are enough of them, or it went back not
// long ago.
func monthDecides(ctx context.Context, q db.Querier, channelID string, now time.Time) (bool, error) {
	var yes bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM channel_shares WHERE channel_id = $1 AND back_at > $2)
		OR (SELECT count(*) FROM videos WHERE channel_id = $1 AND published_at > $3 AND published_at <= $4) >= $5`,
		channelID, now.Add(-shareStays), now.Add(-shareWindow), now, shareUploads).Scan(&yes)
	return yes, err
}
