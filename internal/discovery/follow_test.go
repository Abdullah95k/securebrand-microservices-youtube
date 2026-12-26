package discovery_test

import (
	"context"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db/dbtest"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/discovery"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/policy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/privacy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/registry"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/worker"
)

func do(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

// With the ranking on, a check lists nothing: what it accepts waits, with
// its place in the ranking, and only Follow lists it, in tier C at most and
// for good.
func TestRankedCheckWaitsUntilFollowed(t *testing.T) {
	pool, r := rig(t)
	ctx := context.Background()
	r.Ranked = true
	for _, id := range []string{chCore, chMent, chNone} {
		do(t, pool, `INSERT INTO candidates (channel_id, sources) VALUES ($1, '{web_search}')`, id)
		do(t, pool, `INSERT INTO schedule (kind, entity_id, channel_id, priority, due_at) VALUES ('candidate', $1, $1, 1, now())`, id)
	}
	check := func(id string) time.Time {
		t.Helper()
		next, err := r.Handlers()[queue.KindCandidate](ctx, queue.Job{Kind: queue.KindCandidate, EntityID: id})
		if err != nil {
			t.Fatal(err)
		}
		return next
	}
	for _, id := range []string{chCore, chMent} {
		if d := time.Until(check(id)); d < 29*24*time.Hour || d > 31*24*time.Hour {
			t.Errorf("a waiting channel is checked again in %v; want 30 days", d)
		}
	}
	check(chNone)
	if n := count(t, pool, `SELECT count(*) FROM channels WHERE id <> $1`, listed); n != 0 {
		t.Fatalf("the checks listed %d channels; they must only rank them", n)
	}
	// 250K subscribers and Iraqi: tier B by its score, C in the ranking.
	if n := count(t, pool, `SELECT count(*) FROM candidates WHERE channel_id = $1 AND status = 'checked' AND checked_at IS NOT NULL
		AND follow_kind = 'core' AND follow_tier = 'C' AND channel_score >= 0.72 AND abs(follow_score - channel_score) < 0.001
		AND title = 'Daily' AND subscribers = 250000 AND decision = 'core: country is Iraq'`, chCore); n != 1 {
		t.Error("the Iraqi channel waits as core, tier C, with its scores, title and size")
	}
	// 2M subscribers and one Basra video in five: the higher channel score,
	// but less about Iraq, so it comes after the Iraqi one.
	if n := count(t, pool, `SELECT count(*) FROM candidates m, candidates c WHERE m.channel_id = $1 AND c.channel_id = $2
		AND m.status = 'checked' AND m.follow_score < c.follow_score AND m.follow_score < m.channel_score * 0.9`, chMent, chCore); n != 1 {
		t.Error("the bigger channel that shows Iraq now and then must rank below the Iraqi one")
	}
	if n := count(t, pool, `SELECT count(*) FROM candidates WHERE channel_id = $1 AND status = 'no_match' AND follow_score IS NULL`, chNone); n != 1 {
		t.Error("a channel that isn't about Iraq is not in the ranking")
	}
	// The event tells the platform about the check, not about the ranking.
	if n := count(t, pool, `SELECT count(*) FROM event_outbox WHERE kind = 'candidate' AND entity_id = $1
		AND payload->>'status' = 'checked' AND payload ? 'relevance_score' AND NOT payload ?| ARRAY['title', 'subscribers', 'follow_score',
			'channel_score', 'follow_kind', 'follow_tier']`, chCore); n != 1 {
		t.Error("one event for the waiting candidate, without the ranking's columns")
	}

	now := time.Now()
	if f, err := discovery.Follow(ctx, pool, r.Sup, 0, 0.5, now); err != nil || f.Followed != 0 {
		t.Fatalf("followed %d a day of 0 (err %v)", f.Followed, err)
	}
	if f, err := discovery.Follow(ctx, pool, r.Sup, 24, 0.5, now); err != nil || f.Followed != 1 {
		t.Fatalf("followed %d (err %v); the first run takes one", f.Followed, err)
	}
	if n := count(t, pool, `SELECT count(*) FROM channels WHERE id = $1 AND status = 'listed' AND kind = 'core' AND tier = 'C'
		AND added_by = 'discovery' AND added_reason = 'core: country is Iraq' AND score >= 0.72 AND relevance_score >= 0.5`, chCore); n != 1 {
		t.Error("the best channel is listed as core in tier C, with its scores")
	}
	if n := count(t, pool, `SELECT count(*) FROM candidates WHERE channel_id = $1 AND status = 'listed' AND followed_at IS NOT NULL`, chCore); n != 1 {
		t.Error("the candidate says when it was followed")
	}
	if n := count(t, pool, `SELECT count(*) FROM event_outbox WHERE kind = 'candidate' AND entity_id = $1 AND payload->>'status' = 'listed'
		AND payload->>'followed_at' IS NOT NULL AND payload->'channel'->>'kind' = 'core'`, chCore); n != 1 {
		t.Error("following it sends its event")
	}
	if n := count(t, pool, `SELECT count(*) FROM schedule WHERE entity_id = $1 AND kind = 'candidate'`, chCore); n != 0 {
		t.Error("a followed channel needs no further check")
	}
	if n := count(t, pool, `SELECT count(*) FROM schedule WHERE entity_id = $1 AND kind IN ('rss', 'tabs', 'backfill', 'channel')`, chCore); n != 4 {
		t.Errorf("the followed channel has %d of its 4 main jobs", n)
	}
	// A check that ran while the channel was followed changes nothing: here
	// the channel's row comes only after the check looked for it.
	do(t, pool, `UPDATE channels SET status = 'dormant' WHERE id = $1`, chCore)
	check(chCore)
	do(t, pool, `UPDATE channels SET status = 'listed' WHERE id = $1`, chCore)
	if n := count(t, pool, `SELECT count(*) FROM candidates WHERE channel_id = $1 AND status = 'listed' AND followed_at IS NOT NULL`, chCore); n != 1 {
		t.Error("a check that ends after its channel was followed put it back into the ranking")
	}
	// Neither the weekly recompute nor a move to core lifts it above C.
	do(t, pool, `UPDATE channels SET subscribers_min = 5000000 WHERE id = $1`, chCore)
	if _, err := discovery.RecomputeTiers(ctx, pool, now); err != nil {
		t.Fatal(err)
	}
	if n := count(t, pool, `SELECT count(*) FROM channels WHERE id = $1 AND tier = 'C'`, chCore); n != 1 {
		t.Error("the weekly recompute moved a ranked channel above tier C")
	}
	do(t, pool, `UPDATE channels SET kind = 'mention', tier = 'M' WHERE id = $1`, chCore)
	if moved, err := discovery.MentionToCore(ctx, pool, chCore, 5, 15, now); err != nil || !moved {
		t.Fatalf("moved %v (err %v)", moved, err)
	}
	if n := count(t, pool, `SELECT count(*) FROM channels WHERE id = $1 AND kind = 'core' AND tier = 'C'`, chCore); n != 1 {
		t.Error("a ranked mention channel that moves to core starts in tier C at most")
	}
	// By hand it can go up.
	if err := registry.Set(ctx, pool, chCore, registry.Core, policy.A); err != nil {
		t.Fatal(err)
	}
	if _, err := discovery.RecomputeTiers(ctx, pool, now); err != nil {
		t.Fatal(err)
	}
	if n := count(t, pool, `SELECT count(*) FROM channels WHERE id = $1 AND tier = 'A'`, chCore); n != 1 {
		t.Error("a tier set by hand stays")
	}
}

// waiting puts a checked channel into the ranking.
func waiting(t *testing.T, pool *pgxpool.Pool, id string, score float64, checked time.Time) {
	t.Helper()
	do(t, pool, `INSERT INTO candidates (channel_id, sources, status, checked_at, decision, relevance_score, channel_score, follow_score,
			follow_kind, follow_tier)
		VALUES ($1, '{web_search}', 'checked', $3, 'core: country is Iraq', 0.5, $2, $2, 'core', 'C')`, id, score, checked)
	do(t, pool, `INSERT INTO schedule (kind, entity_id, channel_id, priority, due_at) VALUES ('candidate', $1, $1, 3, $2)`, id, checked.Add(30*24*time.Hour))
}

// Follow takes the best of all that wait, whatever day they were checked
// on, spread over the day, and none under the minimum.
func TestFollowOneOverallRanking(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	now := time.Now()
	k, _ := privacy.NewKeyer([]byte("test-secret-0123456789abcdef-0123456789"))
	sup := privacy.NewSuppressor(k)
	old, today := now.Add(-20*24*time.Hour), now.Add(-time.Hour)
	ids := map[string]string{}
	for _, c := range []struct {
		name  string
		score float64
		at    time.Time
	}{
		{"second", 0.90, old}, {"first", 0.95, today}, {"third", 0.85, today}, {"fourth", 0.80, old}, {"edge", 0.60, old},
		{"under", 0.59, today}, {"unlisted", 0.99, today}, {"imported", 0.98, today}, {"erased", 0.97, today},
	} {
		ids[c.name] = "UCfake0000000000" + fmt.Sprintf("%08x", len(ids)+1)
		waiting(t, pool, ids[c.name], c.score, c.at)
	}
	// Somebody unlisted one, and imported another in tier A.
	for _, n := range []string{"unlisted", "imported"} {
		if err := registry.List(ctx, pool, nil, ids[n], registry.Input{Input: ids[n], Kind: registry.Core, Tier: policy.A}); err != nil {
			t.Fatal(err)
		}
	}
	if err := registry.Unlist(ctx, pool, ids["unlisted"], "by hand"); err != nil {
		t.Fatal(err)
	}
	if err := sup.Add(ctx, pool, privacy.Channel, ids["erased"], "erasure request", nil); err != nil {
		t.Fatal(err)
	}
	run := func(at time.Time, perDay, want int) {
		t.Helper()
		f, err := discovery.Follow(ctx, pool, sup, perDay, 0.6, at)
		if err != nil || f.Followed != want || f.Paused {
			t.Fatalf("followed %d, paused %v (err %v); want %d", f.Followed, f.Paused, err, want)
		}
	}
	isListed := func(names ...string) {
		t.Helper()
		for _, n := range names {
			if count(t, pool, `SELECT count(*) FROM channels c JOIN candidates k ON k.channel_id = c.id
				WHERE c.id = $1 AND c.status = 'listed' AND c.tier = 'C' AND k.followed_at IS NOT NULL`, ids[n]) != 1 {
				t.Errorf("%q isn't followed yet", n)
			}
		}
		if n := count(t, pool, `SELECT count(*) FROM candidates WHERE followed_at IS NOT NULL`); n != len(names) {
			t.Errorf("%d channels followed; want %d (%v)", n, len(names), names)
		}
	}
	// 48 a day is 2 an hour. The first two places go to the imported and the
	// erased channel, which aren't followed and don't count.
	run(now, 48, 0)
	run(now.Add(time.Second), 48, 0)
	run(now.Add(2*time.Second), 48, 1)
	isListed("first")
	if n := count(t, pool, `SELECT count(*) FROM channels WHERE id = $1 AND tier = 'A' AND added_by = 'admin'`, ids["imported"]); n != 1 {
		t.Error("a channel imported meanwhile keeps its tier")
	}
	if n := count(t, pool, `SELECT count(*) FROM candidates WHERE channel_id = $1 AND status = 'listed' AND decision IS NULL AND followed_at IS NULL`,
		ids["imported"]); n != 1 {
		t.Error("the imported channel's candidate says it was listed already")
	}
	if n := count(t, pool, `SELECT count(*) FROM candidates WHERE channel_id = $1`, ids["erased"]) +
		count(t, pool, `SELECT count(*) FROM channels WHERE id = $1`, ids["erased"]); n != 0 {
		t.Error("an erased channel leaves the ranking and is never listed")
	}
	run(now.Add(3*time.Second), 48, 0) // the hour's share isn't there yet
	run(now.Add(31*time.Minute), 48, 1)
	isListed("first", "second")
	run(now.Add(5*time.Hour), 48, 2) // a pause is not made up for: an hour's worth at most
	isListed("first", "second", "third", "fourth")
	run(now.Add(6*time.Hour), 48, 1) // 0.60 is exactly the minimum
	run(now.Add(9*time.Hour), 48, 0) // 0.59 is under it
	isListed("first", "second", "third", "fourth", "edge")
	if n := count(t, pool, `SELECT count(*) FROM channels WHERE id = $1 AND status = 'dormant'`, ids["unlisted"]); n != 1 {
		t.Error("a channel somebody unlisted stays unlisted")
	}
	// A mention channel is followed as one, for what matches only.
	const mention = "UCfake00000000000mention"
	waiting(t, pool, mention, 0.7, now)
	do(t, pool, `UPDATE candidates SET follow_kind = 'mention', follow_tier = 'M' WHERE channel_id = $1`, mention)
	run(now.Add(12*time.Hour), 48, 1)
	if n := count(t, pool, `SELECT count(*) FROM channels WHERE id = $1 AND kind = 'mention' AND tier = 'M' AND score IS NULL
		AND relevance_score = 0.5`, mention); n != 1 {
		t.Error("the mention channel is listed as one, in tier M, without a channel score")
	}
}

// Following pauses while the work already taken on is late, whatever
// number is set, and goes on by itself.
func TestFollowPausesWhileWorkIsLate(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	now := time.Now()
	k, _ := privacy.NewKeyer([]byte("test-secret-0123456789abcdef-0123456789"))
	sup := privacy.NewSuppressor(k)
	waiting(t, pool, chCore, 0.9, now)
	jobs := func(kind, prefix string, n, prio int, due time.Time) {
		t.Helper()
		do(t, pool, `INSERT INTO schedule (kind, entity_id, priority, due_at) SELECT $1, $2 || g, $4, $5 FROM generate_series(1, $3::int) g`,
			kind, prefix, n, prio, due)
	}
	// None of these count: a few late ones, ones late for minutes only,
	// older work, images, and running, dead and switched-off jobs.
	jobs("video", "late", 100, 2, now.Add(-time.Hour))
	jobs("video", "soon", 500, 2, now.Add(-20*time.Minute))
	jobs("comments", "older", 500, 3, now.Add(-24*time.Hour))
	jobs("media", "image", 500, 1, now.Add(-24*time.Hour))
	jobs("candidate", "UCfakelate", 500, 1, now.Add(-24*time.Hour))
	jobs("handin", "@fakelate", 500, 1, now.Add(-24*time.Hour))
	jobs("playlists", "off", 500, 2, now.Add(-24*time.Hour))
	jobs("video", "running", 200, 2, now.Add(-time.Hour))
	do(t, pool, `UPDATE schedule SET lease_until = $1 WHERE entity_id LIKE 'running%'`, now.Add(time.Minute))
	jobs("video", "dead", 200, 2, now.Add(-time.Hour))
	do(t, pool, `UPDATE schedule SET dead_at = $1 WHERE entity_id LIKE 'dead%'`, now)
	if err := worker.SetSwitch(ctx, pool, "playlists", true); err != nil {
		t.Fatal(err)
	}
	if f, err := discovery.Follow(ctx, pool, nil, 0, 0.5, now); err != nil || f.Late != 100 || f.Paused {
		t.Fatalf("late %d, paused %v (err %v); want 100 and not paused", f.Late, f.Paused, err)
	}
	jobs("rss", "onemore", 1, 0, now.Add(-31*time.Minute))
	if f, err := discovery.Follow(ctx, pool, sup, 24, 0.5, now); err != nil || f.Late != 101 || !f.Paused || f.Followed != 0 {
		t.Fatalf("late %d, paused %v, followed %d (err %v); over 100 late jobs pause it", f.Late, f.Paused, f.Followed, err)
	}
	do(t, pool, `DELETE FROM schedule WHERE entity_id LIKE 'late%'`)
	if f, err := discovery.Follow(ctx, pool, sup, 24, 0.5, now.Add(time.Second)); err != nil || f.Paused || f.Followed != 1 {
		t.Fatalf("paused %v, followed %d (err %v); on time again, it goes on", f.Paused, f.Followed, err)
	}
}

// PaceChecks brings a set number of checks a day to the front, the most
// promising first, and never piles them up there.
func TestPaceChecks(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	now := time.Now()
	due := now.Add(-time.Hour)
	add := func(id string, hits int, status, band string, prio int, at time.Time) {
		t.Helper()
		do(t, pool, `INSERT INTO candidates (channel_id, sources, hits, status, first_found) VALUES ($1, '{web_search}', $2, $3, $4)`, id, hits, status, due)
		if band != "" {
			do(t, pool, `INSERT INTO candidate_scores (channel_id, band, scored_at) VALUES ($1, $2, $3)`, id, band, due)
		}
		do(t, pool, `INSERT INTO schedule (kind, entity_id, channel_id, priority, due_at) VALUES ('candidate', $1, $1, $2, $3)`, id, prio, at)
	}
	// A handle waits to be resolved: it goes first, once it is due.
	do(t, pool, `INSERT INTO schedule (kind, entity_id, priority, due_at) VALUES ('handin', '@fakepacehandle', 3, $1)`, now.Add(150*time.Minute))
	add("UCfakePaceLow", 90, "new", "low", 3, due)
	add("UCfakePaceOnce", 1, "new", "", 3, due)
	add("UCfakePaceOften", 7, "new", "", 3, due)
	add("UCfakePaceHigh", 1, "new", "high", 3, due)
	add("UCfakePaceAgain", 99, "no_match", "high", 3, due)
	add("UCfakePaceLater", 99, "new", "high", 3, now.Add(48*time.Hour))
	add("UCfakePaceRepeat", 99, "no_match", "", 1, now.Add(80*24*time.Hour)) // checked at P1; its repeat is spare-time work
	front := func(want ...string) {
		t.Helper()
		rows, err := pool.Query(ctx, `SELECT entity_id FROM schedule WHERE kind = 'candidate' AND priority = 1`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		got := map[string]bool{}
		for rows.Next() {
			var id string
			_ = rows.Scan(&id)
			got[id] = true
		}
		ok := len(got) == len(want)
		for _, w := range want {
			ok = ok && got["UCfakePace"+w]
		}
		if !ok {
			t.Errorf("at the front: %v; want %v", got, want)
		}
	}
	run := func(at time.Time, perDay, want int) {
		t.Helper()
		if n, err := discovery.PaceChecks(ctx, pool, perDay, at); err != nil || n != want {
			t.Fatalf("moved %d (err %v); want %d", n, err, want)
		}
	}
	run(now, 0, 0) // off: nothing changes
	front("Repeat")
	run(now, 48, 1) // 2 an hour
	front("High")
	run(now.Add(time.Minute), 48, 0)
	run(now.Add(31*time.Minute), 48, 1)
	front("High", "Often")
	// Both still wait at the front (P0 and P1 are full): no more join them.
	run(now.Add(2*time.Hour), 48, 0)
	front("High", "Often")
	// They ran. An hour's worth goes on, not all that was missed.
	do(t, pool, `DELETE FROM schedule WHERE priority = 1`)
	run(now.Add(3*time.Hour), 48, 2)
	front("Once")
	if n := count(t, pool, `SELECT count(*) FROM schedule WHERE kind = 'handin' AND priority = 1`); n != 1 {
		t.Error("the handle that is due now goes before the checks, within the same number")
	}
	run(now.Add(3*time.Hour+31*time.Minute), 48, 0) // the handle counts among those that wait at the front
	do(t, pool, `DELETE FROM schedule WHERE priority = 1`)
	run(now.Add(3*time.Hour+40*time.Minute), 48, 1)
	front("Low")
	do(t, pool, `DELETE FROM schedule WHERE priority = 1`)
	run(now.Add(5*time.Hour), 48, 1) // then the repeats that are due
	front("Again")
	if n := count(t, pool, `SELECT count(*) FROM schedule WHERE priority = 3`); n != 2 {
		t.Errorf("%d checks at P3; want the two that aren't due", n)
	}
}

// Titles from the official API don't count towards a decision.
func TestCheckLeavesAPITitlesOut(t *testing.T) {
	pool, r := rig(t)
	ctx := context.Background()
	check := func() string {
		t.Helper()
		if _, err := r.Handlers()[queue.KindCandidate](ctx, queue.Job{Kind: queue.KindCandidate, EntityID: chNone}); err != nil {
			t.Fatal(err)
		}
		var s string
		if err := pool.QueryRow(ctx, `SELECT status FROM candidates WHERE channel_id = $1`, chNone).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	do(t, pool, `INSERT INTO candidates (channel_id, sources) VALUES ($1, '{api_search}')`, chNone)
	do(t, pool, `INSERT INTO search_hits (engine, video_id, channel_id, title) VALUES ('api', 'fakeAPIhit1', $1, 'travel to Basra')`, chNone)
	if s := check(); s != "no_match" {
		t.Errorf("status %q; an API title alone must not admit a channel", s)
	}
	do(t, pool, `INSERT INTO search_hits (engine, video_id, channel_id, title) VALUES ('web', 'fakeAPIhit1', $1, 'travel to Basra')`, chNone)
	if s := check(); s != "listed" {
		t.Errorf("status %q; the same title from the website does", s)
	}
}

// The examples given to the owner: an active Iraqi channel of 100,000
// comes before a foreign one of 10 million with 10% about Iraq.
func TestFollowScore(t *testing.T) {
	now := time.Now()
	score := func(subs int64, relevance float64) float64 {
		return discovery.ScoreChannel(discovery.Signals{Subscribers: subs, Relevance: &relevance, Newest: now, Uploads90: 12}, now).FollowScore()
	}
	iraqi, foreign := score(100_000, 0.5), score(10_000_000, 0.25)
	if math.Abs(iraqi-0.83) > 0.01 || math.Abs(foreign-0.45) > 0.01 {
		t.Errorf("Iraqi %.2f, foreign %.2f; want 0.83 and 0.45", iraqi, foreign)
	}
	if foreign >= discovery.DefaultFollowMin || score(1_000, 0.5) < discovery.DefaultFollowMin {
		t.Error("the minimum keeps the foreign one out and a small active Iraqi one in")
	}
}
