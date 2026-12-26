package discovery

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/outbox"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/policy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/privacy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/registry"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/worker"
)

// The ranking (the owner, 26 December: "make sure that the list is an
// overall ranking not ranked per each day and pick the top from that list").
// Three steps, each with its own setting:
//
//   - PaceChecks brings a set number of candidate checks a day to the front
//     of the queue, the most promising first. Without it they wait behind
//     all older work of tiers A and B.
//   - The check (Runner.Ranked) stores what it decided and lists nothing: an
//     accepted channel waits, with its place in the ranking.
//   - Follow lists the best of all that wait, a set number a day, spread
//     over the day, and pauses while the work already taken on is late.

// MaxChecksPerDay is the most checks a day PaceChecks takes: about 2,500
// requests an hour.
const MaxChecksPerDay = 20000

// DefaultFollowMin is the least follow score that is followed.
const DefaultFollowMin = 0.5

// rankedAgain is how often a waiting channel is checked again, in spare
// time, so that its place is never much older than that.
const rankedAgain = 30 * 24 * time.Hour

// Follow pauses while more than lateJobs jobs at P0 to P2 are overdue by
// more than lateAfter. A few always are: one channel's jobs run a few at a
// time.
const (
	lateAfter = 30 * time.Minute
	lateJobs  = 100
)

// FollowScore is an accepted channel's place in the ranking, 0 to 1: its
// channel score times its relevance to Iraq. The channel score alone is
// mostly size, so a huge channel that shows Iraq now and then would come
// before a middle-sized Iraqi one.
func (s Score) FollowScore() float64 { return s.Total * s.Relevance }

// atMostC is the tier of a channel the ranking lists: C at most. Tiers A
// and B cost many times more, and moving a channel up is a decision of its
// own (ytcollect channels set, or a client watching it).
func atMostC(t policy.Tier) policy.Tier {
	if t == policy.A || t == policy.B {
		return policy.C
	}
	return t
}

// followedByRanking (SQL, for channels c): the ranking listed it.
const followedByRanking = `EXISTS (SELECT 1 FROM candidates k WHERE k.channel_id = c.id AND k.followed_at IS NOT NULL)`

// pace spreads perDay over the day: a run may do what has built up since
// the last one, at most an hour's worth (at least one), so that a pause is
// never made up for in one go.
type pace struct {
	At    time.Time `json:"at"`
	Carry float64   `json:"carry"`
}

func hourly(perDay int) float64 { return math.Max(1, float64(perDay)/24) }

// load reads the pace kept under key and adds what built up until now.
func (p *pace) load(ctx context.Context, q db.Querier, key string, perDay int, now time.Time) error {
	ok, err := db.GetSetting(ctx, q, key, p)
	if err != nil {
		return err
	}
	if !ok {
		p.Carry = 1 // the first run starts with one
	} else if d := now.Sub(p.At); d > 0 {
		p.Carry += float64(perDay) * d.Hours() / 24
	}
	p.At, p.Carry = now, math.Min(p.Carry, hourly(perDay))
	return nil
}

// Settings keys of the two paces.
const (
	checksPaceKey = "discovery/checks_pace"
	followPaceKey = "discovery/follow_pace"
)

// PaceChecks moves the next candidate checks to P1, perDay of them a day:
// handles and addresses that still have to be resolved to a channel (job
// handin, a few dozen a day), then new candidates before ones checked
// before, in analysis's order (high first, low last), those found most often
// first. It returns how many it moved. Checks that wait at P1 count against an hour's worth, so they
// never pile up there while P0 and P1 are full. A check whose next turn is
// in the future goes back to P3: its next run is a repeat, in spare time.
// 0 changes nothing.
func PaceChecks(ctx context.Context, pool *pgxpool.Pool, perDay int, now time.Time) (int, error) {
	if perDay <= 0 {
		return 0, nil
	}
	moved := 0
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE schedule SET priority = 3 WHERE kind IN ('candidate', 'handin') AND priority < 3 AND due_at > $1
			AND (lease_until IS NULL OR lease_until < $1)`, now); err != nil {
			return err
		}
		var waiting int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM schedule WHERE kind IN ('candidate', 'handin') AND priority < 3 AND dead_at IS NULL`).
			Scan(&waiting); err != nil {
			return err
		}
		var p pace
		if err := p.load(ctx, tx, checksPaceKey, perDay, now); err != nil {
			return err
		}
		if n := min(int(p.Carry), int(math.Ceil(hourly(perDay)))-waiting); n > 0 {
			tag, err := tx.Exec(ctx, `UPDATE schedule SET priority = 1 WHERE (kind, entity_id) IN (
				SELECT s.kind, s.entity_id FROM schedule s
				LEFT JOIN candidates c ON s.kind = 'candidate' AND c.channel_id = s.entity_id
				WHERE s.kind IN ('candidate', 'handin') AND s.priority = 3 AND s.due_at <= $2 AND s.dead_at IS NULL
				  AND (s.lease_until IS NULL OR s.lease_until < $2)
				ORDER BY s.kind <> 'handin', c.status <> 'new', s.tier_rank, c.hits DESC NULLS LAST, c.first_found, s.entity_id LIMIT $1)`, n, now)
			if err != nil {
				return err
			}
			moved = int(tag.RowsAffected())
			p.Carry -= float64(moved)
		}
		return db.SetSetting(ctx, tx, checksPaceKey, p)
	})
	if err != nil {
		return 0, err
	}
	return moved, nil
}

// wait stores what a check found of a channel it accepts, and leaves the
// channel waiting in the ranking. One that Follow listed during the check
// stays listed.
func (r *Runner) wait(ctx context.Context, id string, d Decision, sc Score, title string, subs int64) (time.Time, error) {
	err := r.decide(ctx, id, `UPDATE candidates SET status = 'checked', checked_at = now(), decision = $2, follow_kind = $3,
			follow_tier = $4, channel_score = $5, follow_score = $6, title = NULLIF($7, ''), subscribers = NULLIF($8::bigint, 0)
		WHERE channel_id = $1 AND status <> 'listed'`,
		id, d.Kind+": "+d.Why, d.Kind, string(atMostC(d.Tier)), sc.Total, sc.FollowScore(), title, subs)
	return r.now().Add(rankedAgain), err
}

// Following is what a run of Follow did.
type Following struct {
	Followed int
	Late     int  // jobs at P0 to P2 overdue by more than lateAfter
	Paused   bool // too many are late: nothing was followed
}

// Follow lists the best channels that wait in the ranking, perDay of them a
// day, with a follow score of least or more. A channel somebody unlisted
// stays unlisted. perDay 0 follows none; Late is counted all the same.
func Follow(ctx context.Context, pool *pgxpool.Pool, sup *privacy.Suppressor, perDay int, least float64, now time.Time) (Following, error) {
	var f Following
	var err error
	if f.Late, err = late(ctx, pool, now); err != nil {
		return f, err
	}
	f.Paused = f.Late > lateJobs
	if perDay <= 0 {
		return f, nil
	}
	var p pace
	if err := p.load(ctx, pool, followPaceKey, perDay, now); err != nil {
		return f, err
	}
	if n := int(p.Carry); n > 0 && !f.Paused {
		rows, err := pool.Query(ctx, `SELECT k.channel_id FROM candidates k
			WHERE k.status = 'checked' AND k.follow_score >= $2::real
			  AND NOT EXISTS (SELECT 1 FROM channels c WHERE c.id = k.channel_id AND c.status <> 'listed')
			ORDER BY k.follow_score DESC, k.hits DESC, k.channel_id LIMIT $1`, n, least)
		if err != nil {
			return f, err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return f, err
		}
		for _, id := range ids {
			ok, ferr := follow(ctx, pool, sup, id, now)
			if ferr != nil {
				err = ferr // what was followed before it still counts
				break
			}
			if ok {
				f.Followed++
				p.Carry--
			}
		}
		if err != nil {
			return f, errors.Join(err, db.SetSetting(ctx, pool, followPaceKey, p))
		}
	}
	return f, db.SetSetting(ctx, pool, followPaceKey, p)
}

// follow lists one channel of the ranking, with its event, in one
// transaction. It reports false for one that was listed meanwhile, erased,
// or no longer waits.
func follow(ctx context.Context, pool *pgxpool.Pool, sup *privacy.Suppressor, id string, now time.Time) (bool, error) {
	ev := outbox.New(ctx, now)
	followed := false
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		var kind, tier, why string
		var relevance, score *float64
		var listed bool
		err := tx.QueryRow(ctx, `SELECT follow_kind, follow_tier, COALESCE(decision, ''), relevance_score, channel_score,
				EXISTS (SELECT 1 FROM channels c WHERE c.id = channel_id AND c.status = 'listed')
			FROM candidates WHERE channel_id = $1 AND status = 'checked' FOR UPDATE`, id).
			Scan(&kind, &tier, &why, &relevance, &score, &listed)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if listed { // by somebody else, whose kind and tier stay
			if _, err := tx.Exec(ctx, listedElsewhere, id); err != nil {
				return err
			}
			_, err := ev.Content(ctx, tx, outbox.Candidates, id)
			return err
		}
		err = registry.List(ctx, tx, sup, id, registry.Input{Input: id, Kind: kind, Tier: policy.Tier(tier),
			AddedBy: registry.ByDiscovery, Reason: why})
		if errors.Is(err, registry.ErrSuppressed) {
			_, err := tx.Exec(ctx, `DELETE FROM candidates WHERE channel_id = $1`, id)
			return err
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE channels SET relevance_score = $2, score = CASE WHEN kind = 'core' THEN $3::real END
			WHERE id = $1`, id, relevance, score); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE candidates SET status = 'listed', followed_at = $2 WHERE channel_id = $1`, id, now); err != nil {
			return err
		}
		if err := queue.Remove(ctx, tx, queue.KindCandidate, id); err != nil {
			return err
		}
		followed = true
		_, err = ev.Content(ctx, tx, outbox.Candidates, id)
		return err
	})
	return followed && err == nil, err
}

// listedElsewhere marks a candidate whose channel was listed without
// discovery. One that waited in the ranking loses its decision: the event
// then says "already listed", not "added".
const listedElsewhere = `UPDATE candidates SET decision = CASE WHEN status = 'checked' THEN NULL ELSE decision END,
	status = 'listed', checked_at = now() WHERE channel_id = $1`

// late counts the jobs at P0 to P2 that are overdue by more than lateAfter,
// without the kinds whose jobs may wait on purpose: images, commenters'
// profiles, candidate checks (with their handles) and kinds switched off.
func late(ctx context.Context, q db.Querier, now time.Time) (int, error) {
	off, err := worker.LoadSwitches(ctx, q)
	if err != nil {
		return 0, err
	}
	skip := []string{queue.KindMedia, queue.KindEnrich, queue.KindCandidate, queue.KindHandIn}
	for k, v := range off {
		if v {
			skip = append(skip, k)
		}
	}
	var n int
	err = q.QueryRow(ctx, `SELECT count(*) FROM schedule WHERE priority <= 2 AND due_at < $1 AND dead_at IS NULL
		AND (lease_until IS NULL OR lease_until < $2) AND NOT kind = ANY($3)`, now.Add(-lateAfter), now, skip).Scan(&n)
	return n, err
}
