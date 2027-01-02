package discovery

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/iraq"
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
//     over the day, and pauses while there is no room for more: the work
//     already taken on is late or doesn't fit, or the channels followed
//     before are still being read for the first time.

// MaxChecksPerDay is the most checks a day PaceChecks takes: about 2,500
// requests an hour.
const MaxChecksPerDay = 20000

// DefaultFollowMin is the least follow score that is followed.
const DefaultFollowMin = 0.5

// DefaultOwnerShare is the share of the followed channels that comes from
// the owner's own lists while any of them wait (the owner's choice, 26
// December: at least half). Without a share of their own, better new finds
// would arrive every day and keep passing the lists' lower channels.
const DefaultOwnerShare = 0.5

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

// Follow also pauses while more than firstLoad jobs of the first load wait:
// the first readings of the past videos and comments of the channels it
// followed before. They run in spare time (P3), so they are never late, and
// channels that come in faster than they are read stay empty for longer and
// longer. On 29 December the first 66 channels brought 627 past videos each,
// and about 3,000 such jobs an hour got done: firstLoad is a few hours of
// them. A channel whose backfill hasn't run counts as backfillLoad, as its
// videos aren't known yet.
const (
	firstLoad    = 10000
	backfillLoad = 600
)

// planAge is how old the capacity plans may be that Follow goes by. The
// planner runs every hour.
const planAge = 3 * time.Hour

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
	// Owner is what Follow's places so far leave to the owner's lists: at 1
	// the next place is theirs.
	Owner float64 `json:"owner,omitempty"`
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
// before: the owner's own lists, then analysis's order (high first, low
// last), the best at the first look over the official API (look), and those
// found most often first. It returns how many it moved. Checks
// that wait at P1 count against an hour's worth, so they never pile up there
// while P0 and P1 are full. A check whose next turn is in the future goes
// back to P3: its next run is a repeat, in spare time. 0 changes nothing.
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
				ORDER BY s.kind <> 'handin', c.status <> 'new', c.list_kind IS NULL, s.tier_rank,
					COALESCE(c.look_score, `+lookUnknown+`) DESC, c.hits DESC NULLS LAST, c.first_found, s.entity_id LIMIT $1)`, n, now)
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
	Followed  int
	FromLists int  // of them, from the owner's lists
	Late      int  // jobs at P0 to P2 overdue by more than lateAfter
	FirstLoad int  // jobs of the first load of channels followed before
	Stretched bool // the last two plans slowed refreshes down: the work doesn't fit
	Paused    bool // one of the three is too much: nothing was followed
}

// Plan is what Follow is to do.
type Plan struct {
	PerDay     int     // channels a day; 0: none
	Least      float64 // the least follow score of a new find; the owner's lists have none
	OwnerShare float64 // of the places, for the owner's lists (Enlist), 0 to 1
	// KeywordsLast: new finds that only keywords tie to Iraq come after all
	// that something else does too (otherSignals), whatever their scores.
	KeywordsLast bool
}

// otherSignals (SQL, for candidates k): the check found more than keywords:
// the country, an Iraqi phone number, the dialect or Kurdish writing. A
// keyword can be a word that is as usual elsewhere.
const otherSignals = `k.relevance_rules && ARRAY['` + iraq.RuleRegion + `', '` + iraq.RulePhone + `', '` + iraq.RuleDialect + `', '` + iraq.RuleKurdish + `']`

// Follow lists the best channels that wait in the ranking, o.PerDay of them
// a day: the owner's lists get their share of the places, best first, and
// new finds the others. A side with nobody ready leaves its places to the
// other. A channel somebody unlisted stays unlisted. PerDay 0 follows none;
// what would pause it is counted all the same.
func Follow(ctx context.Context, pool *pgxpool.Pool, sup *privacy.Suppressor, o Plan, now time.Time) (Following, error) {
	var f Following
	var err error
	if f.Late, err = late(ctx, pool, now); err != nil {
		return f, err
	}
	if f.FirstLoad, err = firstLoadWaiting(ctx, pool); err != nil {
		return f, err
	}
	if f.Stretched, err = stretched(ctx, pool, now); err != nil {
		return f, err
	}
	f.Paused = f.Late > lateJobs || f.FirstLoad > firstLoad || f.Stretched
	if o.PerDay <= 0 {
		return f, nil
	}
	var p pace
	if err := p.load(ctx, pool, followPaceKey, o.PerDay, now); err != nil {
		return f, err
	}
	for err == nil && int(p.Carry) > 0 && !f.Paused {
		var owners, ok bool
		if owners, ok, err = followNext(ctx, pool, sup, p.Owner+o.OwnerShare >= 1-1e-9, o, now); err != nil || !ok {
			break
		}
		f.Followed++
		p.Carry--
		p.Owner += o.OwnerShare
		if owners {
			f.FromLists++
			p.Owner = math.Max(0, p.Owner-1)
		} else {
			p.Owner = math.Min(1, p.Owner) // at most one place is made up for
		}
	}
	// What was followed before an error still counts.
	return f, errors.Join(err, db.SetSetting(ctx, pool, followPaceKey, p))
}

// followNext follows the best waiting channel of one side of the ranking
// (the owner's lists first, or the new finds), or of the other when nobody
// waits there. It reports which side it came from, and false when nobody
// waits at all.
func followNext(ctx context.Context, pool *pgxpool.Pool, sup *privacy.Suppressor, ownersFirst bool, o Plan, now time.Time) (owners, ok bool, err error) {
	for _, owners := range []bool{ownersFirst, !ownersFirst} {
		side, order := `k.list_kind IS NULL AND k.follow_score >= $1::real`, ``
		if o.KeywordsLast {
			order = `COALESCE(` + otherSignals + `, false) DESC, `
		}
		if owners {
			order = ``
			side = `k.list_kind IS NOT NULL AND $1::real IS NOT NULL`
		}
		for {
			var id string
			err := pool.QueryRow(ctx, `SELECT k.channel_id FROM candidates k WHERE k.status = 'checked' AND `+side+`
				AND NOT EXISTS (SELECT 1 FROM channels c WHERE c.id = k.channel_id AND c.status <> 'listed')
				ORDER BY `+order+`k.follow_score DESC, k.hits DESC, k.channel_id LIMIT 1`, o.Least).Scan(&id)
			if errors.Is(err, pgx.ErrNoRows) {
				break
			}
			if err != nil {
				return owners, false, err
			}
			// Not followed: it was listed meanwhile or erased, and has left the
			// ranking. The next one takes the place.
			if ok, err := follow(ctx, pool, sup, id, now); ok || err != nil {
				return owners, ok, err
			}
		}
	}
	return false, false, nil
}

// follow lists one channel of the ranking, with its event, in one
// transaction. It reports false for one that was listed meanwhile, erased,
// or no longer waits.
func follow(ctx context.Context, pool *pgxpool.Pool, sup *privacy.Suppressor, id string, now time.Time) (bool, error) {
	ev := outbox.New(ctx, now)
	followed := false
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		var kind, tier, why, by string
		var relevance, score *float64
		var listed bool
		err := tx.QueryRow(ctx, `SELECT follow_kind, follow_tier, COALESCE(NULLIF(list_reason, ''), decision, ''),
				COALESCE(list_added_by, 'discovery'), relevance_score, channel_score,
				EXISTS (SELECT 1 FROM channels c WHERE c.id = channel_id AND c.status = 'listed')
			FROM candidates WHERE channel_id = $1 AND status = 'checked' FOR UPDATE`, id).
			Scan(&kind, &tier, &why, &by, &relevance, &score, &listed)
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
			AddedBy: by, Reason: why})
		if errors.Is(err, registry.ErrSuppressed) {
			_, err := tx.Exec(ctx, `DELETE FROM candidates WHERE channel_id = $1`, id)
			return err
		}
		if err != nil {
			return err
		}
		// A channel the owner chose counts as fully relevant (ScoreChannel) and
		// is never crawled last: it carries no score of the Iraq filter.
		if _, err := tx.Exec(ctx, `UPDATE channels SET relevance_score = $2, score = CASE WHEN kind = 'core' THEN $3::real END
			WHERE id = $1 AND added_by = 'discovery'`, id, relevance, score); err != nil {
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

// firstLoadWaiting counts the jobs of the first load of the channels Follow
// listed: those of their past videos that never ran, and backfillLoad for
// each backfill. New uploads (P0, their comments P1) aren't part of it. A job
// that failed waits for its next try, not for its turn, and doesn't count.
func firstLoadWaiting(ctx context.Context, q db.Querier) (int, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT COALESCE(sum(CASE WHEN s.kind = $1 THEN $2::int ELSE 1 END), 0)
		FROM candidates k JOIN schedule s ON s.channel_id = k.channel_id
		WHERE k.followed_at IS NOT NULL AND s.kind IN ($1, $3, $4) AND s.priority = $5
			AND s.last_ok IS NULL AND s.failures = 0 AND s.dead_at IS NULL`,
		queue.KindBackfill, backfillLoad, queue.KindVideo, queue.KindComments, queue.P3).Scan(&n)
	return n, err
}

// stretched says whether the capacity planner's last two runs both slowed
// the refreshes of tiers C, D and M down (above the least that is set on
// purpose): the schedule then asks for more than the IPs make, and every
// channel more slows all of them. One plan alone can be a busy hour.
func stretched(ctx context.Context, q db.Querier, now time.Time) (bool, error) {
	var s bool
	// The stretch is kept in hundredths, hence the 0.01.
	err := q.QueryRow(ctx, `SELECT count(*) = 2 AND bool_and(stretch > GREATEST(1, COALESCE((detail->>'min_stretch')::float8, 1)) + 0.01)
		FROM (SELECT stretch, detail FROM capacity_reports WHERE at > $1 AND at <= $2 ORDER BY at DESC LIMIT 2) p`,
		now.Add(-planAge), now).Scan(&s)
	return s, err
}

// SourceImport is the candidates' source for channels of a list the owner
// imported into the ranking.
const SourceImport = "import"

// ErrUnlisted: somebody took the channel off the list.
var ErrUnlisted = errors.New("discovery: this channel was unlisted; import it without -ranked to list it again")

// Enlist puts a channel of the owner's own list into the ranking: it gets
// the usual check, waits, and Follow lists it in its turn, whatever its
// score, as the list has it. A channel already listed stays as it is.
func Enlist(ctx context.Context, pool *pgxpool.Pool, sup *privacy.Suppressor, channelID string, in registry.Input, now time.Time) error {
	if !isChannelID(channelID) {
		return fmt.Errorf("discovery: %q is not a channel ID", channelID)
	}
	if sup != nil && sup.Suppressed(privacy.Channel, channelID) {
		return registry.ErrSuppressed
	}
	var status string
	err := pool.QueryRow(ctx, `SELECT status FROM channels WHERE id = $1`, channelID).Scan(&status)
	switch {
	case err == nil && status == "listed":
		return nil
	case err == nil:
		return ErrUnlisted
	case !errors.Is(err, pgx.ErrNoRows):
		return err
	}
	ev := outbox.New(ctx, now)
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		// One checked before is checked again now: the list may keep what the
		// check turned down.
		if _, err := tx.Exec(ctx, `INSERT INTO candidates (channel_id, first_found, last_found, sources, list_kind, list_added_by, list_reason)
			VALUES ($1, $2, $2, ARRAY[$3::text], $4, $5, NULLIF($6, ''))
			ON CONFLICT (channel_id) DO UPDATE SET list_kind = EXCLUDED.list_kind, list_added_by = EXCLUDED.list_added_by,
				list_reason = EXCLUDED.list_reason, status = 'new',
				sources = CASE WHEN $3 = ANY(candidates.sources) THEN candidates.sources ELSE array_append(candidates.sources, $3::text) END`,
			channelID, now, SourceImport, in.Kind, in.AddedBy, in.Reason); err != nil {
			return err
		}
		if err := queue.Put(ctx, tx, queue.KindCandidate, channelID, channelID, queue.P3, now); err != nil {
			return err
		}
		_, err := ev.Content(ctx, tx, outbox.Candidates, channelID)
		return err
	})
}
