package discovery_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db/dbtest"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/discovery"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/policy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/registry"
)

// fakeID is a channel ID for a name.
func fakeID(name string) string {
	return ("UCfake" + name + strings.Repeat("0", 24))[:24]
}

// fromAbroad lists a channel as discovery does and gives it uploads, one
// every four hours from the newest back, the first matching of them about
// Iraq.
func fromAbroad(t *testing.T, pool *pgxpool.Pool, name, kind string, matching, uploads int, now time.Time) string {
	t.Helper()
	id := fakeID(name)
	tier := policy.C
	if kind == registry.Mention {
		tier = policy.M
	}
	if err := registry.List(context.Background(), pool, nil, id, registry.Input{Input: id, Kind: kind, Tier: tier, AddedBy: registry.ByDiscovery}); err != nil {
		t.Fatal(err)
	}
	do(t, pool, `UPDATE channels SET country = 'Egypt', title = 'World' WHERE id = $1`, id)
	do(t, pool, `INSERT INTO videos (id, channel_id, kind, title, published_at, relevant, matched_keywords, first_seen, last_checked)
		SELECT $1 || i, $2, 'video', 'x', $3::timestamptz - i * interval '4 hours', i <= $4, CASE WHEN i <= $4 THEN ARRAY['iraq'] ELSE '{}' END, $3,
			CASE WHEN $5 = 'core' THEN $3::timestamptz END
		FROM generate_series(1, $6) i`, "v"+name, id, now, matching, kind, uploads)
	return id
}

func shares(t *testing.T, pool *pgxpool.Pool, mode discovery.ShareMode, now time.Time) discovery.SharesResult {
	t.Helper()
	r, err := discovery.Shares(context.Background(), pool, mode, now)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func kindOf(t *testing.T, pool *pgxpool.Pool, id string) string {
	t.Helper()
	var kind, tier string
	if err := pool.QueryRow(context.Background(), `SELECT kind, tier FROM channels WHERE id = $1`, id).Scan(&kind, &tier); err != nil {
		t.Fatal(err)
	}
	if (kind == registry.Mention) != (tier == "M") {
		t.Errorf("%s: kind %s in tier %s", id, kind, tier)
	}
	return kind
}

// Over a month of uploads a channel from abroad moves up at 10%, and goes
// back after a week under it.
func TestSharesMoveBothWays(t *testing.T) {
	pool := dbtest.New(t)
	now := time.Now().UTC().Truncate(time.Second)
	const day = 24 * time.Hour
	up := fromAbroad(t, pool, "UP", registry.Mention, 10, 100, now)        // 10%
	below := fromAbroad(t, pool, "BELOW", registry.Mention, 9, 100, now)   // 9%
	few := fromAbroad(t, pool, "FEW", registry.Mention, 20, 29, now)       // too few uploads to go by
	low := fromAbroad(t, pool, "LOW", registry.Core, 9, 100, now)          // 9%
	enough := fromAbroad(t, pool, "ENOUGH", registry.Core, 10, 100, now)   // 10%
	quiet := fromAbroad(t, pool, "QUIET", registry.Core, 0, 29, now)       // too few
	recovers := fromAbroad(t, pool, "RECOVERS", registry.Core, 0, 40, now) // first under, then not
	// Of a channel in full, an upload that wasn't read yet doesn't count: only
	// its title is known.
	do(t, pool, `UPDATE videos SET last_checked = NULL WHERE channel_id = $1 AND NOT relevant AND id > 'vENOUGH5'`, enough)
	do(t, pool, `INSERT INTO videos (id, channel_id, kind, title, published_at, relevant) SELECT 'vENOUGHunread' || i, $1, 'video', 'x', $2, false
		FROM generate_series(1, 50) i`, enough, now.Add(-day))

	// Nor do uploads from before the 28 days, or ones with a date to come.
	do(t, pool, `INSERT INTO videos (id, channel_id, kind, title, published_at, relevant, matched_keywords, last_checked)
		SELECT 'vLOWother' || i, $1, 'video', 'x', CASE WHEN i % 2 = 0 THEN $2::timestamptz - interval '29 days' ELSE $2::timestamptz + interval '9 days' END, true, '{iraq}', $2
		FROM generate_series(1, 50) i`, low, now)

	// Counting moves nothing, but the weeks count from here.
	r := shares(t, pool, discovery.ShareCount, now)
	if want := (discovery.SharesResult{Full: 3, Matching: 2, Low: 2, Ready: 1}); r != want {
		t.Errorf("counted %+v, want %+v", r, want)
	}
	if kindOf(t, pool, up) != registry.Mention || kindOf(t, pool, low) != registry.Core {
		t.Error("counting must not move a channel")
	}
	if n := count(t, pool, `SELECT count(*) FROM channel_shares WHERE channel_id = $1 AND uploads = 100 AND matching = 9 AND other_words = 9 AND low_since = $2`, low, now); n != 1 {
		t.Error("the measure is kept")
	}
	if r := shares(t, pool, discovery.ShareOff, now); r != (discovery.SharesResult{}) {
		t.Errorf("off: %+v", r)
	}

	// On: up at once, back only after a week.
	r = shares(t, pool, discovery.ShareOn, now.Add(6*day))
	if r.Up != 1 || r.Back != 0 || r.Due != 0 {
		t.Errorf("after six days: %+v; want one up, none back", r)
	}
	do(t, pool, `UPDATE videos SET relevant = true, matched_keywords = '{iraq}' WHERE channel_id = $1`, recovers)
	r = shares(t, pool, discovery.ShareOn, now.Add(7*day))
	if r.Up != 0 || r.Back != 1 || r.Due != 1 {
		t.Errorf("after seven days: %+v; want one back", r)
	}
	for id, want := range map[string]string{up: "core", below: "mention", few: "mention", low: "mention", enough: "core", quiet: "core", recovers: "core"} {
		if got := kindOf(t, pool, id); got != want {
			t.Errorf("%s is %s, want %s", id, got, want)
		}
	}
	if n := count(t, pool, `SELECT count(*) FROM channel_shares WHERE channel_id = $1 AND low_since IS NULL AND back_at IS NULL`, recovers); n != 1 {
		t.Error("a channel over the bar again starts its week anew")
	}
	if n := count(t, pool, `SELECT count(*) FROM channel_shares WHERE channel_id = $1 AND up_at = $2`, up, now.Add(6*day)); n != 1 {
		t.Error("when it moved up is kept")
	}

	// It went back: now most of its uploads are about Iraq, by the month's
	// share and by the feed's latest 15, and it stays for 28 days.
	do(t, pool, `UPDATE videos SET relevant = true, matched_keywords = '{iraq}', published_at = published_at + interval '30 days' WHERE channel_id = $1`, low)
	at := now.Add(7*day + 28*day - time.Hour)
	if r := shares(t, pool, discovery.ShareOn, at); r.Up != 0 || r.Ready != 1 {
		t.Errorf("within 28 days after it went back: %+v; want it ready, and not moved", r)
	}
	if moved, err := discovery.MentionToCore(context.Background(), pool, discovery.ShareOn, low, 15, 15, at); err != nil || moved {
		t.Errorf("its feed moved it: %v (err %v)", moved, err)
	}
	if r := shares(t, pool, discovery.ShareOn, at.Add(time.Hour)); r.Up != 1 || kindOf(t, pool, low) != registry.Core {
		t.Errorf("after 28 days: %+v; want it up again", r)
	}
}

// Channels that somebody chose, or whose own page names Iraq, never go back.
// The owner's lists that were imported as discovery's still move up.
func TestSharesLeaveChosenChannels(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	now := time.Now()
	goes := fromAbroad(t, pool, "GOES", registry.Core, 0, 40, now)
	kept := map[string]string{}
	keep := func(name, sql string, args ...any) {
		t.Helper()
		id := fromAbroad(t, pool, name, registry.Core, 0, 40, now)
		kept[name] = id
		if sql != "" {
			do(t, pool, sql, append([]any{id}, args...)...)
		}
	}
	keep("ADMIN", `UPDATE channels SET added_by = 'admin' WHERE id = $1`)
	keep("SEED", `UPDATE channels SET added_by = 'seed' WHERE id = $1`)
	keep("HAND", `UPDATE channels SET tier_manual = true WHERE id = $1`)
	keep("RANKED", `INSERT INTO candidates (channel_id, sources, status, list_kind) VALUES ($1, '{import}', 'listed', 'mention')`)
	keep("IMPORTED", `INSERT INTO channel_inputs (input, channel_id, kind, tier, added_by) VALUES ($1, $1, 'mention', 'M', 'discovery')`)
	keep("IRAQ", `UPDATE channels SET country = 'Iraq' WHERE id = $1`)
	keep("PAGE", `UPDATE channels SET description = 'news from Baghdad' WHERE id = $1`)
	keep("CHECKED", `INSERT INTO candidates (channel_id, sources, status, relevance_rules) VALUES ($1, '{web_search}', 'listed', '{region-IQ}')`)
	keep("THEIRSIRAQ", `UPDATE channels SET added_by = 'admin', country = 'Iraq' WHERE id = $1`)
	keep("DORMANT", `UPDATE channels SET status = 'dormant' WHERE id = $1`)
	keep("CLIENT", "")
	if res, err := registry.Hot(ctx, pool, kept["CLIENT"], 10); err != nil || res != registry.HotSet {
		t.Fatalf("hot: %v %v", res, err)
	}
	listUp := fromAbroad(t, pool, "LISTUP", registry.Mention, 20, 40, now)
	do(t, pool, `INSERT INTO channel_inputs (input, channel_id, kind, tier, added_by) VALUES ($1, $1, 'mention', 'M', 'discovery')`, listUp)

	byHand := fromAbroad(t, pool, "MENTIONHAND", registry.Mention, 20, 40, now)
	do(t, pool, `UPDATE channels SET tier_manual = true WHERE id = $1`, byHand)

	if r := shares(t, pool, discovery.ShareOn, now); r.Matching != 1 || r.Ready != 1 || r.Up != 1 || kindOf(t, pool, byHand) != registry.Mention {
		t.Errorf("%+v; want the list's channel up, and the one set by hand not measured", r)
	}
	r := shares(t, pool, discovery.ShareOn, now.Add(8*24*time.Hour))
	// Of the others the ones from abroad that count: the client's, the
	// dormant one and the four whose page names Iraq are left out.
	if r.Chosen != 5 || r.ChosenLow != 5 || r.ChosenOwnWords != 0 {
		t.Errorf("%+v, want the five chosen ones counted", r)
	}
	if n := count(t, pool, `SELECT count(*) FROM channel_shares WHERE channel_id <> ALL($1)`, []string{goes, listUp}); n != 0 {
		t.Errorf("%d measures kept of channels that never move", n)
	}
	if r.Full != 1 || r.Back != 1 || kindOf(t, pool, goes) != registry.Mention {
		t.Errorf("%+v, want the one channel nobody chose measured, and back", r)
	}
	for name, id := range kept {
		if kindOf(t, pool, id) != registry.Core {
			t.Errorf("%s went back", name)
		}
	}
	if kindOf(t, pool, listUp) != registry.Core {
		t.Error("a channel of the owner's list, imported as discovery's, moves up at 10%")
	}
}

// What a channel that goes back keeps: everything stored, and the checks of
// what matches.
func TestSharesGoBack(t *testing.T) {
	pool := dbtest.New(t)
	now := time.Now()
	id := fromAbroad(t, pool, "BACK", registry.Core, 2, 40, now)
	do(t, pool, `UPDATE channels SET backfill_done_at = now(), backfill_until = now(), score = 0.5 WHERE id = $1`, id)
	do(t, pool, `UPDATE videos SET live_status = 'live' WHERE id = 'vBACK40'`)
	do(t, pool, `INSERT INTO posts (id, channel_id, text, relevant) VALUES ('fakepost1', $1, 'x', true), ('fakepost2', $1, 'x', false)`, id)
	for _, kind := range []string{"video", "comments", "sweep"} {
		do(t, pool, `INSERT INTO schedule (kind, entity_id, channel_id, priority, due_at) SELECT $1, id, channel_id, 2, now() FROM videos`, kind)
	}
	do(t, pool, `INSERT INTO schedule (kind, entity_id, channel_id, priority, due_at) SELECT 'post_comments', id, channel_id, 2, now() FROM posts`)
	other := fromAbroad(t, pool, "OTHER", registry.Core, 40, 40, now)
	do(t, pool, `INSERT INTO videos (id, channel_id, kind, title) VALUES ('vOTHERx', $1, 'video', 'x')`, other)
	do(t, pool, `INSERT INTO schedule (kind, entity_id, channel_id, priority, due_at) VALUES ('video', 'vOTHERx', $1, 2, now())`, other)
	shares(t, pool, discovery.ShareOn, now)
	if r := shares(t, pool, discovery.ShareOn, now.Add(8*24*time.Hour)); r.Back != 1 {
		t.Fatalf("%+v", r)
	}
	for what, want := range map[string]int{
		`SELECT count(*) FROM videos WHERE channel_id = $1`:                                                                                                        40,
		`SELECT count(*) FROM schedule WHERE channel_id = $1 AND kind IN ('tabs', 'backfill')`:                                                                     0,
		`SELECT count(*) FROM schedule WHERE channel_id = $1 AND kind IN ('rss', 'channel', 'posts', 'playlists')`:                                                 4,
		`SELECT count(*) FROM schedule WHERE channel_id = $1 AND kind IN ('video', 'comments', 'sweep')`:                                                           9, // the two that match, and the stream
		`SELECT count(*) FROM schedule WHERE channel_id = $1 AND kind = 'post_comments' AND entity_id = 'fakepost1'`:                                               1,
		`SELECT count(*) FROM schedule WHERE channel_id = $1 AND kind = 'post_comments'`:                                                                           1,
		`SELECT count(*) FROM channels WHERE id = $1 AND backfill_done_at IS NULL AND backfill_until IS NULL AND score IS NULL AND tier = 'M' AND NOT tier_manual`: 1,
	} {
		if n := count(t, pool, what, id); n != want {
			t.Errorf("%s: %d, want %d", what, n, want)
		}
	}
	if n := count(t, pool, `SELECT count(*) FROM schedule WHERE entity_id = 'vOTHERx'`); n != 1 {
		t.Error("another channel's checks stay")
	}
	// Up again: its past uploads are read again.
	do(t, pool, `UPDATE videos SET relevant = true, matched_keywords = '{iraq}', published_at = published_at + interval '30 days' WHERE channel_id = $1`, id)
	if r := shares(t, pool, discovery.ShareOn, now.Add(36*24*time.Hour)); r.Up != 1 {
		t.Errorf("%+v, want it up again", r)
	}
	if n := count(t, pool, `SELECT count(*) FROM schedule WHERE channel_id = $1 AND kind = 'backfill'`, id); n != 1 {
		t.Error("its past uploads must be read again")
	}
}

// None goes back when more than half would: then the keywords are broken.
// Otherwise at most 20 a day, the lowest share first.
func TestSharesBackSlowly(t *testing.T) {
	pool := dbtest.New(t)
	now := time.Now()
	for i := range 41 {
		n := 0
		if i < 20 {
			n = 30
		}
		fromAbroad(t, pool, fmt.Sprintf("CH%02d", i), registry.Core, n, 30, now)
	}
	at := now.Add(7 * 24 * time.Hour)
	shares(t, pool, discovery.ShareCount, now)
	r, err := discovery.Shares(context.Background(), pool, discovery.ShareOn, at)
	if !errors.Is(err, discovery.ErrSharesImplausible) || r.Due != 21 || r.Back != 0 {
		t.Errorf("21 of 41 under the bar: %+v, err %v; want an error and none moved", r, err)
	}
	if n := count(t, pool, `SELECT count(*) FROM channels WHERE kind = 'mention'`); n != 0 {
		t.Errorf("%d went back", n)
	}
	// 21 of 42: at most 20 go, the lowest share first, and the last one the next day.
	fromAbroad(t, pool, "ONEMORE", registry.Core, 30, 30, now)
	do(t, pool, `UPDATE videos SET relevant = true, matched_keywords = '{iraq}' WHERE channel_id = $1 AND id LIKE '%1'`, fakeID("CH30")) // 3 of 30
	do(t, pool, `UPDATE videos SET relevant = false, matched_keywords = '{}' WHERE id = 'vCH301'`)                                       // 2 of 30
	if r := shares(t, pool, discovery.ShareOn, at); r.Back != 20 || kindOf(t, pool, fakeID("CH30")) != registry.Core {
		t.Errorf("%+v; want 20 back, and the one with the highest share waiting", r)
	}
	if r := shares(t, pool, discovery.ShareOn, at.Add(24*time.Hour)); r.Back != 1 || kindOf(t, pool, fakeID("CH30")) != registry.Mention {
		t.Errorf("the next day: %+v", r)
	}
}

// How many stay over the bar only through words yts suggested to itself.
func TestSharesByOwnWords(t *testing.T) {
	pool := dbtest.New(t)
	now := time.Now()
	id := fromAbroad(t, pool, "OWNWORDS", registry.Core, 10, 40, now)
	both := fromAbroad(t, pool, "BOTHWORDS", registry.Core, 10, 40, now)
	do(t, pool, `INSERT INTO keywords (id, label, kind, source) VALUES (901, 'suggested', 'term', 'suggestion'), (902, 'yours', 'term', 'admin')`)
	do(t, pool, `UPDATE videos SET matched_keywords = '{kw-901}' WHERE relevant AND channel_id = $1`, id)
	do(t, pool, `UPDATE videos SET matched_keywords = '{kw-901,kw-902}' WHERE relevant AND channel_id = $1`, both)
	// The same two on the owner's list, and a mention channel of theirs.
	for name, words := range map[string]string{"THEIRS": "{kw-901}", "THEIRSBOTH": "{kw-901,kw-902}"} {
		c := fromAbroad(t, pool, name, registry.Core, 10, 40, now)
		do(t, pool, `UPDATE channels SET added_by = 'admin' WHERE id = $1`, c)
		do(t, pool, `UPDATE videos SET matched_keywords = $2::text[] WHERE relevant AND channel_id = $1`, c, words)
	}
	do(t, pool, `UPDATE channels SET added_by = 'admin' WHERE id = $1`, fromAbroad(t, pool, "THEIRSMENTION", registry.Mention, 10, 40, now))
	want := discovery.SharesResult{Full: 2, OwnWords: 1, Chosen: 2, ChosenOwnWords: 1}
	if r := shares(t, pool, discovery.ShareCount, now); r != want {
		t.Errorf("%+v; want one of the two on each side over the bar by yts's own words only: %+v", r, want)
	}
}

// With the measure on, the feed's latest 15 uploads decide only about a
// channel with few uploads; off or counting, they decide as before.
func TestMentionToCoreLeavesItToTheMonth(t *testing.T) {
	pool := dbtest.New(t)
	now := time.Now()
	for i, tc := range []struct {
		mode    discovery.ShareMode
		uploads int
		moves   bool
	}{
		{discovery.ShareOff, 100, true}, {discovery.ShareCount, 100, true}, {discovery.ShareOn, 100, false},
		{discovery.ShareOn, 30, false}, {discovery.ShareOn, 29, true},
	} {
		id := fromAbroad(t, pool, fmt.Sprintf("FEED%d", i), registry.Mention, 2, tc.uploads, now)
		if moved, err := discovery.MentionToCore(context.Background(), pool, tc.mode, id, 2, 15, now); err != nil || moved != tc.moves {
			t.Errorf("%s, %d uploads in 28 days: moved %v (err %v), want %v", tc.mode, tc.uploads, moved, err, tc.moves)
		}
	}
	// Few uploads, but it went back: the feed doesn't bring it up again for 28 days.
	id := fromAbroad(t, pool, "FEEDBACK", registry.Mention, 2, 20, now)
	do(t, pool, `INSERT INTO channel_shares (channel_id, measured_at, uploads, matching, other_words, back_at) VALUES ($1, $2, 40, 1, 1, $2)`, id, now)
	for _, c := range []struct {
		days  int
		moves bool
	}{{27, false}, {28, true}} {
		if moved, err := discovery.MentionToCore(context.Background(), pool, discovery.ShareOn, id, 2, 15, now.Add(time.Duration(c.days)*24*time.Hour)); err != nil || moved != c.moves {
			t.Errorf("%d days after it went back: moved %v (err %v), want %v", c.days, moved, err, c.moves)
		}
	}
}

// With KeywordsLast, new finds that only keywords tie to Iraq come last,
// whatever their score; the owner's lists keep their own order.
func TestFollowKeywordsLast(t *testing.T) {
	for _, last := range []bool{false, true} {
		pool := dbtest.New(t)
		now := time.Now()
		for name, c := range map[string]struct {
			score float64
			rules []string
			list  bool
		}{
			"KEYWORDS": {0.99, []string{"recent-matching"}, false}, "NORULES": {0.98, nil, false},
			"COUNTRY": {0.7, []string{"region-IQ"}, false}, "PHONE": {0.69, []string{"phone-964", "recent-matching"}, false},
			"DIALECT": {0.68, []string{"dialect-iq"}, false}, "KURDISH": {0.67, []string{"lang-ckb"}, false},
			"LISTHIGH": {0.5, nil, true}, "LISTLOW": {0.4, []string{"region-IQ"}, true},
		} {
			waiting(t, pool, fakeID(name), c.score, now)
			do(t, pool, `UPDATE candidates SET relevance_rules = $2, list_kind = CASE WHEN $3 THEN 'core' END WHERE channel_id = $1`, fakeID(name), c.rules, c.list)
		}
		for i := range 8 {
			if _, err := discovery.Follow(context.Background(), pool, nil, discovery.Plan{PerDay: 24, Least: 0.5, KeywordsLast: last}, now.Add(time.Duration(i)*time.Hour)); err != nil {
				t.Fatal(err)
			}
		}
		var got string
		if err := pool.QueryRow(context.Background(), `SELECT string_agg(rtrim(substr(channel_id, 7), '0'), ' ' ORDER BY followed_at) FROM candidates`).Scan(&got); err != nil {
			t.Fatal(err)
		}
		want := "KEYWORDS NORULES COUNTRY PHONE DIALECT KURDISH LISTHIGH LISTLOW"
		if last {
			want = "COUNTRY PHONE DIALECT KURDISH KEYWORDS NORULES LISTHIGH LISTLOW"
		}
		if got != want {
			t.Errorf("keywords last %v: followed %s\nwant %s", last, got, want)
		}
	}
}
